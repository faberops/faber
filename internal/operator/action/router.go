package action

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/forge"
)

// RouteActionNoop is the explicit no-op route action name.
const RouteActionNoop faberv1alpha1.RouteActionType = "noop"

// NotifyActionRequest carries structured payload data for a Notify route action.
type NotifyActionRequest struct {
	RouteName string
	Target    string
	Summary   string
	Details   map[string]any
}

// RevertPRFunc opens a revert PR or rolls back an auto-merged PR when postCheck fails.
type RevertPRFunc func(ctx context.Context, prNumber int, reason string) error

// RouterConfig configures a pluggable Router.
type RouterConfig struct {
	Forge           forge.Client
	K8sExecutor     *K8sActionExecutor
	WebhookExecutor *WebhookExecutor
	PostCheck       *PostCheckRunner
	Notifier        func(ctx context.Context, req NotifyActionRequest) error
	RevertPR        RevertPRFunc
	OnDemote        func(ctx context.Context, outcome *PostCheckOutcome) error
	Now             func() time.Time
}

// Router dispatches MaintenancePolicy route actions through the
// Progressive Autonomy Trust Gradient, Change Freezes, concrete action
// executors and optional PostCheck verification with auto-rollback and demotion.
type Router struct {
	forge     forge.Client
	k8sExec   *K8sActionExecutor
	webhook   *WebhookExecutor
	postCheck *PostCheckRunner
	notifier  func(ctx context.Context, req NotifyActionRequest) error
	revertPR  RevertPRFunc
	onDemote  func(ctx context.Context, outcome *PostCheckOutcome) error
	now       func() time.Time
}

// NewRouter constructs a Router from cfg.
func NewRouter(cfg RouterConfig) *Router {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Router{
		forge:     cfg.Forge,
		k8sExec:   cfg.K8sExecutor,
		webhook:   cfg.WebhookExecutor,
		postCheck: cfg.PostCheck,
		notifier:  cfg.Notifier,
		revertPR:  cfg.RevertPR,
		onDemote:  cfg.OnDemote,
		now:       nowFn,
	}
}

// DispatchRequest bundles all inputs for routing a single post-run action.
type DispatchRequest struct {
	RouteName       string
	Action          faberv1alpha1.RouteActionType
	Target          string
	Summary         string
	PolicyTrust     faberv1alpha1.TrustMode
	RouteTrust      faberv1alpha1.TrustMode
	Profile         *faberv1alpha1.ResolvedActionProfile
	ShadowMode      bool
	RequireApproval bool
	ProfileDemoted  bool

	// Human approval state when resuming a WaitingApproval run.
	HumanApproved bool
	HumanRejected bool

	// Independent verifier and blast-radius inputs.
	VerifierRan       bool
	VerifierApproved  bool
	VerifierReason    string
	BlastRadiusPassed *bool
	BlastRadiusReason string

	// Trust streak inputs.
	CurrentTrustStreak     int32
	GraduationStreakTarget int32

	// Action-specific payloads (populate the struct matching Action).
	Notify      *NotifyActionRequest
	OpenPR      *forge.SyncPRRequest
	AutoMerge   *forge.AutoMergeRequest
	CommentOnPR *forge.CommentOnPRRequest
	PushToPR    *forge.PushToPRRequest
	CreateIssue *forge.CreateIssueRequest
	Webhook     *WebhookActionRequest
	K8sAction   *K8sActionRequest

	// Optional post-check probe auth tokens.
	PostCheckHTTPAuthToken       string
	PostCheckPrometheusAuthToken string
}

// DispatchResult captures the complete outcome of routing one action, including
// trust verdict, shadow plan, action status, concrete outputs and post-check result.
type DispatchResult struct {
	Status          faberv1alpha1.ActionResultStatus
	TrustDecision   TrustDecision
	NeedsApproval   bool
	ShadowPlan      *faberv1alpha1.ShadowPlanStatus
	PRResult        *forge.SyncPRResult
	AutoMergeResult *forge.AutoMergeResult
	IssueResult     *forge.IssueResult
	CommentResult   *forge.CommentResult
	PushResult      *forge.PRResult
	WebhookResult   *WebhookActionResult
	K8sResult       *K8sActionResult
	PostCheck       *PostCheckOutcome
	PostCheckStatus *faberv1alpha1.PostCheckResultStatus
}

// Dispatch normalizes req.Action, enforces Trust Gradient and Change Freeze
// rules, executes the action when authorized and runs optional post-action
// verification with automatic rollback and demotion.
func (r *Router) Dispatch(ctx context.Context, req DispatchRequest) (*DispatchResult, error) {
	now := r.now().UTC()
	actionType := normalizeRouteAction(req.Action)
	routeName := strings.TrimSpace(req.RouteName)
	if routeName == "" {
		routeName = string(actionType)
	}

	if actionType == RouteActionNoop {
		ts := metav1.NewTime(now)
		return &DispatchResult{
			Status: faberv1alpha1.ActionResultStatus{
				RouteName:  routeName,
				Action:     actionType,
				Status:     "skipped",
				Message:    "noop route executed with zero side effects",
				ExecutedAt: &ts,
			},
		}, nil
	}

	if actionType == faberv1alpha1.RouteActionNotify {
		return r.dispatchNotify(ctx, routeName, req, now)
	}

	profile := req.Profile
	if profile == nil {
		profile = &faberv1alpha1.ResolvedActionProfile{}
	}

	shadowMode := req.ShadowMode || profile.ShadowMode
	blastPassed, blastReason := r.evaluateBlastRadius(actionType, profile, req)

	var k8sOp faberv1alpha1.K8sActionOperation
	if req.K8sAction != nil {
		k8sOp = req.K8sAction.Operation
	}

	decision := EvaluateTrustDecision(TrustInput{
		Now:                    now,
		PolicyTrust:            req.PolicyTrust,
		RouteTrust:             req.RouteTrust,
		ProfileTrust:           profile.TrustMode,
		ShadowMode:             shadowMode,
		RequireApproval:        req.RequireApproval,
		ProfileDemoted:         req.ProfileDemoted,
		ChangeFreeze:           profile.ChangeFreeze,
		Action:                 actionType,
		K8sOperation:           k8sOp,
		Targets:                collectPlannedTargets(actionType, profile, req),
		ProposedSummary:        req.Summary,
		HumanApproved:          req.HumanApproved,
		HumanRejected:          req.HumanRejected,
		VerifierRan:            req.VerifierRan,
		VerifierApproved:       req.VerifierApproved,
		VerifierReason:         req.VerifierReason,
		BlastRadiusPassed:      blastPassed,
		BlastRadiusReason:      blastReason,
		CurrentTrustStreak:     req.CurrentTrustStreak,
		GraduationStreakTarget: req.GraduationStreakTarget,
	})

	ts := metav1.NewTime(now)
	res := &DispatchResult{
		TrustDecision: decision,
		ShadowPlan:    decision.ShadowPlan,
		Status: faberv1alpha1.ActionResultStatus{
			RouteName:  routeName,
			Action:     actionType,
			Target:     strings.TrimSpace(req.Target),
			ExecutedAt: &ts,
		},
	}

	switch decision.Outcome {
	case TrustOutcomeShadow:
		res.Status.Status = "shadow"
		res.Status.Message = decision.Reason
		return res, nil

	case TrustOutcomeWaitApproval:
		res.NeedsApproval = true
		res.Status.Status = "pending_approval"
		res.Status.Message = decision.Reason
		return res, nil

	case TrustOutcomeBlocked:
		res.Status.Status = "blocked"
		res.Status.Message = decision.Reason
		return res, nil

	case TrustOutcomeExecute:
		// Proceed to concrete execution below.
	default:
		res.Status.Status = "blocked"
		res.Status.Message = fmt.Sprintf("unknown trust outcome %q", decision.Outcome)
		return res, nil
	}

	rollbackFn, err := r.executeAuthorizedAction(ctx, actionType, profile, decision.EffectiveMode, req, res)
	if err != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	res.Status.Status = "succeeded"
	doneTS := metav1.NewTime(r.now().UTC())
	res.Status.ExecutedAt = &doneTS

	if profile.PostCheck != nil && profile.PostCheck.Enabled && r.postCheck != nil {
		pcOutcome, pcErr := r.postCheck.Run(ctx, profile.PostCheck, PostCheckRunOptions{
			HTTPAuthToken:       req.PostCheckHTTPAuthToken,
			PrometheusAuthToken: req.PostCheckPrometheusAuthToken,
			Rollback:            rollbackFn,
			OnDemote:            r.onDemote,
		})
		if pcOutcome != nil {
			res.PostCheck = pcOutcome
			res.PostCheckStatus = pcOutcome.ToStatus()
		}
		if pcErr != nil {
			return res, pcErr
		}
	}

	return res, nil
}

func (r *Router) dispatchNotify(
	ctx context.Context,
	routeName string,
	req DispatchRequest,
	now time.Time,
) (*DispatchResult, error) {
	ts := metav1.NewTime(now)
	res := &DispatchResult{
		Status: faberv1alpha1.ActionResultStatus{
			RouteName:  routeName,
			Action:     faberv1alpha1.RouteActionNotify,
			Target:     strings.TrimSpace(req.Target),
			ExecutedAt: &ts,
		},
	}
	if r.notifier == nil {
		res.Status.Status = "skipped"
		res.Status.Message = "notifier not configured"
		return res, nil
	}
	notifyReq := NotifyActionRequest{
		RouteName: routeName,
		Target:    strings.TrimSpace(req.Target),
		Summary:   strings.TrimSpace(req.Summary),
	}
	if req.Notify != nil {
		notifyReq = *req.Notify
		if notifyReq.RouteName == "" {
			notifyReq.RouteName = routeName
		}
	}
	if err := r.notifier(ctx, notifyReq); err != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}
	res.Status.Status = "succeeded"
	res.Status.Message = "notification dispatched"
	return res, nil
}

func (r *Router) evaluateBlastRadius(
	actionType faberv1alpha1.RouteActionType,
	profile *faberv1alpha1.ResolvedActionProfile,
	req DispatchRequest,
) (bool, string) {
	if req.BlastRadiusPassed != nil && !*req.BlastRadiusPassed {
		return false, req.BlastRadiusReason
	}

	switch actionType {
	case faberv1alpha1.RouteActionK8sAction:
		if req.K8sAction == nil {
			return false, "k8s_action payload is missing"
		}
		if err := ValidateK8sActionRequest(profile.K8sAction, *req.K8sAction); err != nil {
			return false, err.Error()
		}
		return true, ""

	case faberv1alpha1.RouteActionPushToPR:
		if profile.OpenPR == nil || profile.OpenPR.PushToPR == nil || !profile.OpenPR.PushToPR.Enabled {
			return false, "push_to_pr is disabled in ActionProfile"
		}
		if len(profile.OpenPR.PushToPR.AllowedAuthors) == 0 {
			return false, "push_to_pr requires non-empty allowedAuthors"
		}
		return true, ""

	default:
		if req.BlastRadiusPassed != nil {
			return *req.BlastRadiusPassed, req.BlastRadiusReason
		}
		return true, ""
	}
}

func (r *Router) executeAuthorizedAction(
	ctx context.Context,
	actionType faberv1alpha1.RouteActionType,
	profile *faberv1alpha1.ResolvedActionProfile,
	effectiveMode faberv1alpha1.TrustMode,
	req DispatchRequest,
	res *DispatchResult,
) (RollbackFunc, error) {
	switch actionType {
	case faberv1alpha1.RouteActionOpenPR:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for OpenPR")
		}
		if req.OpenPR == nil {
			return nil, errors.New("action: OpenPR request payload is required")
		}
		syncReq := *req.OpenPR
		if profile.OpenPR != nil && profile.OpenPR.Draft {
			syncReq.Draft = true
		}
		prRes, err := r.forge.SyncPullRequest(ctx, syncReq)
		if err != nil {
			return nil, err
		}
		res.PRResult = prRes
		if prRes.Status != nil {
			res.Status.Target = prRes.Status.URL
			res.Status.Message = fmt.Sprintf("pull request #%d %s", prRes.Status.Number, prRes.Action)
		}

		var rollbackFn RollbackFunc
		if profile.OpenPR != nil && profile.OpenPR.AutoMerge &&
			(effectiveMode == faberv1alpha1.TrustModeAuto || effectiveMode == faberv1alpha1.TrustModeAITL) &&
			prRes.Status != nil && prRes.Status.Number > 0 && prRes.Status.State == faberv1alpha1.PullRequestStateOpen {
			amReq := forge.AutoMergeRequest{
				PRNumber:     int(prRes.Status.Number),
				MergeMethod:  forge.MergeMethodSquash,
				ExpectedHead: prRes.Status.CommitSHA,
			}
			if req.AutoMerge != nil {
				amReq = *req.AutoMerge
				if amReq.PRNumber <= 0 {
					amReq.PRNumber = int(prRes.Status.Number)
				}
			}
			amRes, amErr := r.forge.EnableAutoMerge(ctx, amReq)
			if amErr != nil {
				return nil, fmt.Errorf("action: enable auto-merge for PR #%d: %w", prRes.Status.Number, amErr)
			}
			res.AutoMergeResult = amRes
			if r.revertPR != nil {
				prNum := int(prRes.Status.Number)
				rollbackFn = func(rbCtx context.Context) error {
					return r.revertPR(rbCtx, prNum, "post-action verification regression")
				}
			}
		}
		return rollbackFn, nil

	case faberv1alpha1.RouteActionCommentOnPR:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for comment_on_pr")
		}
		if profile.OpenPR == nil || !profile.OpenPR.CommentOnPR {
			return nil, errors.New("action: comment_on_pr is disabled in ActionProfile")
		}
		if req.CommentOnPR == nil {
			return nil, errors.New("action: comment_on_pr request payload is required")
		}
		commentRes, err := r.forge.CommentOnPR(ctx, *req.CommentOnPR)
		if err != nil {
			return nil, err
		}
		res.CommentResult = commentRes
		res.Status.Target = commentRes.URL
		if res.Status.Target == "" {
			res.Status.Target = fmt.Sprintf("pr#%d", req.CommentOnPR.PRNumber)
		}
		res.Status.Message = fmt.Sprintf("posted comment %d on PR #%d", commentRes.ID, req.CommentOnPR.PRNumber)
		return nil, nil

	case faberv1alpha1.RouteActionPushToPR:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for push_to_pr")
		}
		if profile.OpenPR == nil || profile.OpenPR.PushToPR == nil || !profile.OpenPR.PushToPR.Enabled {
			return nil, errors.New("action: push_to_pr is disabled in ActionProfile")
		}
		if req.PushToPR == nil {
			return nil, errors.New("action: push_to_pr request payload is required")
		}
		pushReq := *req.PushToPR
		// ActionProfile allowedAuthors always governs authorization.
		pushReq.AllowedAuthors = append([]string(nil), profile.OpenPR.PushToPR.AllowedAuthors...)
		pushRes, err := r.forge.PushToPR(ctx, pushReq)
		if err != nil {
			return nil, err
		}
		res.PushResult = pushRes
		res.Status.Target = pushRes.URL
		res.Status.Message = fmt.Sprintf("pushed commit %s to PR #%d (%s)", pushRes.CommitSHA, pushRes.Number, pushRes.Branch)
		return nil, nil

	case faberv1alpha1.RouteActionCreateIssue:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for create_issue")
		}
		if profile.CreateIssue == nil || !profile.CreateIssue.Enabled {
			return nil, errors.New("action: create_issue is disabled in ActionProfile")
		}
		if req.CreateIssue == nil {
			return nil, errors.New("action: create_issue request payload is required")
		}
		issueReq := *req.CreateIssue
		if len(issueReq.Labels) == 0 && len(profile.CreateIssue.Labels) > 0 {
			issueReq.Labels = append([]string(nil), profile.CreateIssue.Labels...)
		}
		if len(issueReq.Assignees) == 0 && len(profile.CreateIssue.Assignees) > 0 {
			issueReq.Assignees = append([]string(nil), profile.CreateIssue.Assignees...)
		}
		if profile.CreateIssue.DedupeByTitle {
			issueReq.DedupeByTitle = true
		}
		issueRes, err := r.forge.CreateIssue(ctx, issueReq)
		if err != nil {
			return nil, err
		}
		res.IssueResult = issueRes
		res.Status.Target = issueRes.URL
		if issueRes.Deduplicated {
			res.Status.Message = fmt.Sprintf("reused existing issue #%d", issueRes.Number)
		} else {
			res.Status.Message = fmt.Sprintf("created issue #%d", issueRes.Number)
		}
		return nil, nil

	case faberv1alpha1.RouteActionWebhook:
		if r.webhook == nil {
			return nil, errors.New("action: webhook executor is required for webhook action")
		}
		if profile.Webhook == nil || !profile.Webhook.Enabled {
			return nil, errors.New("action: webhook action is disabled in ActionProfile")
		}
		whReq := WebhookActionRequest{}
		if req.Webhook != nil {
			whReq = *req.Webhook
		}
		whRes, err := r.webhook.Execute(ctx, profile.Webhook, whReq)
		if err != nil {
			return nil, err
		}
		res.WebhookResult = whRes
		res.Status.Target = whRes.RedactedTarget
		res.Status.Message = fmt.Sprintf("webhook delivered (HTTP %d)", whRes.StatusCode)
		return nil, nil

	case faberv1alpha1.RouteActionK8sAction:
		if r.k8sExec == nil {
			return nil, errors.New("action: K8sActionExecutor is required for k8s_action")
		}
		if req.K8sAction == nil {
			return nil, errors.New("action: k8s_action request payload is required")
		}
		k8sRes, err := r.k8sExec.Execute(ctx, profile.K8sAction, *req.K8sAction)
		if err != nil {
			return nil, err
		}
		res.K8sResult = k8sRes
		res.Status.Target = strings.Join(k8sRes.Targets, ", ")
		res.Status.Message = k8sRes.Message
		snap := k8sRes.Snapshot
		rollbackFn := func(rbCtx context.Context) error {
			return r.k8sExec.Rollback(rbCtx, snap)
		}
		return rollbackFn, nil

	default:
		return nil, fmt.Errorf("action: unsupported route action %q", actionType)
	}
}

func normalizeRouteAction(raw faberv1alpha1.RouteActionType) faberv1alpha1.RouteActionType {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case "noop":
		return RouteActionNoop
	case "notify":
		return faberv1alpha1.RouteActionNotify
	case "openpr", "open_pr":
		return faberv1alpha1.RouteActionOpenPR
	case "comment_on_pr", "commentonpr":
		return faberv1alpha1.RouteActionCommentOnPR
	case "push_to_pr", "pushtopr":
		return faberv1alpha1.RouteActionPushToPR
	case "create_issue", "createissue":
		return faberv1alpha1.RouteActionCreateIssue
	case "webhook":
		return faberv1alpha1.RouteActionWebhook
	case "k8s_action", "k8saction":
		return faberv1alpha1.RouteActionK8sAction
	default:
		return raw
	}
}

func collectPlannedTargets(
	actionType faberv1alpha1.RouteActionType,
	profile *faberv1alpha1.ResolvedActionProfile,
	req DispatchRequest,
) []string {
	var targets []string
	switch actionType {
	case faberv1alpha1.RouteActionK8sAction:
		if req.K8sAction != nil {
			for _, t := range req.K8sAction.Targets {
				targets = append(targets, fmt.Sprintf("%s:%s", req.K8sAction.Operation, t.String()))
			}
		}
	case faberv1alpha1.RouteActionOpenPR:
		if req.OpenPR != nil && req.OpenPR.Diff != nil {
			for _, a := range req.OpenPR.Diff.Additions {
				targets = append(targets, a.Path)
			}
			for _, d := range req.OpenPR.Diff.Deletions {
				targets = append(targets, d.Path)
			}
		}
	case faberv1alpha1.RouteActionPushToPR:
		if req.PushToPR != nil {
			targets = append(targets, fmt.Sprintf("pr#%d", req.PushToPR.PRNumber))
		}
	case faberv1alpha1.RouteActionCommentOnPR:
		if req.CommentOnPR != nil {
			targets = append(targets, fmt.Sprintf("pr#%d", req.CommentOnPR.PRNumber))
		}
	case faberv1alpha1.RouteActionCreateIssue:
		if req.CreateIssue != nil && strings.TrimSpace(req.CreateIssue.Title) != "" {
			targets = append(targets, strings.TrimSpace(req.CreateIssue.Title))
		}
	case faberv1alpha1.RouteActionWebhook:
		if profile != nil && profile.Webhook != nil && strings.TrimSpace(profile.Webhook.URL) != "" {
			targets = append(targets, redactWebhookURL(profile.Webhook.URL))
		}
	}
	if len(targets) == 0 && strings.TrimSpace(req.Target) != "" {
		targets = append(targets, strings.TrimSpace(req.Target))
	}
	return targets
}

func truncateActionMessage(msg string) string {
	trimmed := strings.TrimSpace(msg)
	if len(trimmed) > 1024 {
		return trimmed[:1024]
	}
	return trimmed
}
