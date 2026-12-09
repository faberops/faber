package action

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
)

// ActionKindNoop is the explicit no-op action kind name.
const ActionKindNoop faberv1beta1.ActionKind = "noop"

// NotifyActionRequest carries structured payload data for a Notify action.
type NotifyActionRequest struct {
	ActionName string
	Target     string
	Summary    string
	Details    map[string]any
}

// RevertPRFunc opens a revert PR or rolls back an auto-merged PR when postCheck fails.
type RevertPRFunc func(ctx context.Context, prNumber int, reason string) error

// RouterConfig configures a pluggable Router.
type RouterConfig struct {
	Forge           forge.Client
	K8sExecutor     *K8sActionExecutor
	WebhookExecutor *WebhookExecutor
	PostCheck       *PostCheckRunner
	ReviewAnswers   *ReviewAnswerTracker
	Notifier        func(ctx context.Context, req NotifyActionRequest) error
	RevertPR        RevertPRFunc
	OnDemote        func(ctx context.Context, outcome *PostCheckOutcome) error
	Now             func() time.Time
}

// Router dispatches Playbook actions through the canonical trust formula,
// mandatory Evidence Verdict Gate, server-side dryRun=All verification,
// concrete action executors, and post-action verification with automatic
// rollback and earned trust demotion.
type Router struct {
	forge         forge.Client
	k8sExec       *K8sActionExecutor
	webhook       *WebhookExecutor
	postCheck     *PostCheckRunner
	reviewAnswers *ReviewAnswerTracker
	notifier      func(ctx context.Context, req NotifyActionRequest) error
	revertPR      RevertPRFunc
	onDemote      func(ctx context.Context, outcome *PostCheckOutcome) error
	now           func() time.Time
}

// NewRouter constructs a Router from cfg.
func NewRouter(cfg RouterConfig) *Router {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	reviewAnswers := cfg.ReviewAnswers
	if reviewAnswers == nil {
		reviewAnswers = NewReviewAnswerTracker()
	}
	return &Router{
		forge:         cfg.Forge,
		k8sExec:       cfg.K8sExecutor,
		webhook:       cfg.WebhookExecutor,
		postCheck:     cfg.PostCheck,
		reviewAnswers: reviewAnswers,
		notifier:      cfg.Notifier,
		revertPR:      cfg.RevertPR,
		onDemote:      cfg.OnDemote,
		now:           nowFn,
	}
}

// DispatchRequest bundles all v1beta1 inputs for routing a single post-run action.
type DispatchRequest struct {
	ActionName string
	Action     *faberv1beta1.PlaybookAction
	ActionKind faberv1beta1.ActionKind
	Target     string
	Summary    string

	// Trust formula inputs.
	RequestedTrust    faberv1beta1.TrustLevel
	PlaybookVerified  bool
	TrustPolicy       *faberv1beta1.TrustPolicy
	EarnedTrust       faberv1beta1.TrustLevel
	GlobalKillSwitch  bool
	ActionsInLastHour int32
	ActionsInLastDay  int32
	CostUSDLastDay    float64
	DryRun            bool
	Workload          string
	WorkloadNamespace string

	// Human approval state when resuming a WaitingApproval run.
	HumanApproved bool
	HumanRejected bool

	// Independent verifier and deterministic blast-radius gate inputs.
	VerifierRan       bool
	VerifierApproved  bool
	VerifierReason    string
	BlastRadiusPassed *bool
	BlastRadiusReason string

	// Hard pre-mutation Evidence Verdict Gate inputs.
	// Callers pass Evidence (sealed AutomationRun.status.evidence) and optionally
	// EvidenceInput so k8s_action server-side dryRun=All updates the digest before execution.
	Evidence      *faberv1beta1.EvidenceStatus
	EvidenceInput *effective.EvidenceInput

	// Optional action driver configs derived from PlaybookAction and Connectors.
	K8sPolicy     *K8sActionPolicy
	WebhookConfig *WebhookActionConfig
	PostCheck     *PostCheckConfig

	// Action-specific payloads (populate the struct matching ActionKind).
	Notify      *NotifyActionRequest
	OpenPR      *forge.SyncPRRequest
	AutoMerge   *forge.AutoMergeRequest
	CommentOnPR *forge.CommentOnPRRequest
	PushToPR    *forge.PushToPRRequest
	ReviewPR    *ReviewPRActionRequest
	CreateIssue *forge.CreateIssueRequest
	Webhook     *WebhookActionRequest
	K8sAction   *K8sActionRequest

	// Optional post-check probe auth tokens.
	PostCheckHTTPAuthToken       string
	PostCheckPrometheusAuthToken string
}

// DispatchResult captures the complete outcome of routing one action, including
// trust decision, sealed evidence status, action result, concrete outputs, and
// post-action verification result.
type DispatchResult struct {
	Status          faberv1beta1.ActionResultStatus
	TrustDecision   TrustDecision
	NeedsApproval   bool
	ObservePlan     *ObservePlan
	Evidence        *faberv1beta1.EvidenceStatus
	PRResult        *forge.SyncPRResult
	AutoMergeResult *forge.AutoMergeResult
	IssueResult     *forge.IssueResult
	CommentResult   *forge.CommentResult
	PushResult      *forge.PRResult
	ReviewResult    *ReviewPRActionResult
	WebhookResult   *WebhookActionResult
	K8sResult       *K8sActionResult
	PostCheck       *PostCheckOutcome
	Verification    *faberv1beta1.VerificationStatus
}

// Dispatch enforces the canonical trust formula, runs server-side dryRun=All
// for k8s_action, enforces the hard pre-mutation Evidence Verdict Gate before
// ANY write, executes authorized actions, and runs post-action verification
// with automatic rollback and earned trust demotion on failure.
func (r *Router) Dispatch(ctx context.Context, req DispatchRequest) (*DispatchResult, error) {
	now := r.now().UTC()
	actionKind := req.ActionKind
	if actionKind == "" && req.Action != nil {
		actionKind = req.Action.Kind
	}
	actionKind = normalizeActionKind(actionKind)

	actionName := strings.TrimSpace(req.ActionName)
	if actionName == "" && req.Action != nil {
		actionName = strings.TrimSpace(req.Action.Name)
	}
	if actionName == "" {
		actionName = string(actionKind)
	}

	if actionKind == ActionKindNoop {
		ts := metav1.NewTime(now)
		return &DispatchResult{
			Status: faberv1beta1.ActionResultStatus{
				ActionName: actionName,
				Kind:       faberv1beta1.ActionKindNotify,
				Status:     "skipped",
				Message:    "noop route executed with zero side effects",
				ExecutedAt: &ts,
			},
		}, nil
	}

	if actionKind == faberv1beta1.ActionKindNotify {
		return r.dispatchNotify(ctx, actionName, req, now)
	}

	k8sPolicy := req.K8sPolicy
	if k8sPolicy == nil && req.Action != nil && actionKind == faberv1beta1.ActionKindK8sAction {
		k8sPolicy = K8sActionPolicyFromPlaybookAction(req.Action)
	}

	blastPassed, blastReason := r.evaluateBlastRadius(actionKind, req.Action, k8sPolicy, req)

	var (
		playbookCeiling faberv1beta1.TrustLevel
		k8sOps          []faberv1beta1.K8sActionOperation
		targetKinds     []string
	)
	if req.Action != nil {
		playbookCeiling = req.Action.Ceiling
		k8sOps = append(k8sOps, req.Action.K8sOperations...)
		if req.Action.BlastRadius != nil {
			targetKinds = append(targetKinds, req.Action.BlastRadius.Kinds...)
		}
	}
	if req.K8sAction != nil {
		if req.K8sAction.Operation != "" {
			k8sOps = append(k8sOps, req.K8sAction.Operation)
		}
		for _, t := range req.K8sAction.Targets {
			if strings.TrimSpace(t.Kind) != "" {
				targetKinds = append(targetKinds, strings.TrimSpace(t.Kind))
			}
		}
	}

	decision := EvaluateTrustDecision(TrustInput{
		Now:               now,
		Requested:         req.RequestedTrust,
		PlaybookCeiling:   playbookCeiling,
		PlaybookVerified:  req.PlaybookVerified,
		TrustPolicy:       req.TrustPolicy,
		EarnedLevel:       req.EarnedTrust,
		GlobalKillSwitch:  req.GlobalKillSwitch,
		ActionsInLastHour: req.ActionsInLastHour,
		ActionsInLastDay:  req.ActionsInLastDay,
		CostUSDLastDay:    req.CostUSDLastDay,
		DryRun:            req.DryRun,
		ActionKind:        actionKind,
		K8sOperations:     k8sOps,
		TargetKinds:       targetKinds,
		Workload:          req.Workload,
		WorkloadNamespace: req.WorkloadNamespace,
		Targets:           collectPlannedTargets(actionKind, req.WebhookConfig, req),
		ProposedSummary:   req.Summary,
		HumanApproved:     req.HumanApproved,
		HumanRejected:     req.HumanRejected,
		VerifierRan:       req.VerifierRan,
		VerifierApproved:  req.VerifierApproved,
		VerifierReason:    req.VerifierReason,
		BlastRadiusPassed: blastPassed,
		BlastRadiusReason: blastReason,
	})

	ts := metav1.NewTime(now)
	var evCopy *faberv1beta1.EvidenceStatus
	if req.Evidence != nil {
		evCopy = req.Evidence.DeepCopy()
	}

	res := &DispatchResult{
		TrustDecision: decision,
		ObservePlan:   decision.ObservePlan,
		Evidence:      evCopy,
		Status: faberv1beta1.ActionResultStatus{
			ActionName: actionName,
			Kind:       actionKind,
			Target:     strings.TrimSpace(req.Target),
			ExecutedAt: &ts,
		},
	}

	if actionKind == faberv1beta1.ActionKindReviewPR {
		return r.dispatchReviewPR(ctx, req, decision, res)
	}

	switch decision.Outcome {
	case TrustOutcomeObserve:
		res.Status.Status = "observe"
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
		// Proceed to pre-mutation dry-run and Evidence Verdict Gate below.
	default:
		res.Status.Status = "blocked"
		res.Status.Message = fmt.Sprintf("unknown trust outcome %q", decision.Outcome)
		return res, nil
	}

	// For k8s_action, enforce server-side dryRun=All before the Evidence Verdict Gate
	// and record dryRunPassed on the sealed evidence status.
	if actionKind == faberv1beta1.ActionKindK8sAction {
		if r.k8sExec == nil {
			err := errors.New("action: K8sActionExecutor is required for k8s_action")
			res.Status.Status = "blocked"
			res.Status.Message = truncateActionMessage(err.Error())
			return res, err
		}
		if req.K8sAction == nil {
			err := errors.New("action: k8s_action request payload is required")
			res.Status.Status = "blocked"
			res.Status.Message = truncateActionMessage(err.Error())
			return res, err
		}
		dryRunErr := r.k8sExec.DryRun(ctx, k8sPolicy, *req.K8sAction)
		dryRunPassed := dryRunErr == nil
		actor := r.k8sExec.ActorForRequest(*req.K8sAction)
		res.Evidence = stampDryRunEvidence(res.Evidence, req.EvidenceInput, dryRunPassed, actor, r.now().UTC())
		if dryRunErr != nil {
			res.Status.Status = "blocked"
			res.Status.Message = truncateActionMessage(dryRunErr.Error())
			return res, dryRunErr
		}
	}

	// Hard pre-mutation Evidence Verdict Gate: no mutating action may run without
	// a valid verdictDigest, zero validator exit code, passing secret scan, and
	// passing server-side dryRun=All (for k8s_action).
	if err := validateEvidenceStatusForMutation(actionKind, res.Evidence); err != nil {
		res.Status.Status = "blocked"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	rollbackFn, err := r.executeAuthorizedAction(ctx, actionKind, req.Action, k8sPolicy, decision.Formula.Effective, req, res)
	if err != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	res.Status.Status = "succeeded"
	doneTS := metav1.NewTime(r.now().UTC())
	res.Status.ExecutedAt = &doneTS

	runSyncPostCheck := req.PostCheck != nil && req.PostCheck.Enabled && r.postCheck != nil
	if runSyncPostCheck && actionKind == faberv1beta1.ActionKindOpenPR && (res.AutoMergeResult == nil || !res.AutoMergeResult.Enabled) {
		// Unmerged PRs have not changed cluster state yet; PostMergeVerifier
		// runs post-merge verification asynchronously once the PR is merged.
		runSyncPostCheck = false
	}
	if runSyncPostCheck {
		pcOutcome, pcErr := r.postCheck.Run(ctx, req.PostCheck, PostCheckRunOptions{
			HTTPAuthToken:       req.PostCheckHTTPAuthToken,
			PrometheusAuthToken: req.PostCheckPrometheusAuthToken,
			Rollback:            rollbackFn,
			OnDemote:            r.onDemote,
		})
		if pcOutcome != nil {
			res.PostCheck = pcOutcome
			res.Verification = pcOutcome.ToVerificationStatus()
		}
		if pcErr != nil {
			return res, pcErr
		}
	}

	return res, nil
}

func stampDryRunEvidence(
	ev *faberv1beta1.EvidenceStatus,
	evIn *effective.EvidenceInput,
	passed bool,
	impersonatedActor string,
	now time.Time,
) *faberv1beta1.EvidenceStatus {
	if ev == nil {
		ev = &faberv1beta1.EvidenceStatus{}
	}
	p := passed
	ev.DryRunPassed = &p
	ts := metav1.NewTime(now.UTC())
	ev.RecordedAt = &ts
	actor := strings.TrimSpace(impersonatedActor)
	if actor != "" && !strings.Contains(ev.ValidatorCommand, actor) {
		if strings.TrimSpace(ev.ValidatorCommand) == "" {
			ev.ValidatorCommand = "k8s_action dryRun=All impersonate=" + actor
		} else {
			ev.ValidatorCommand = strings.TrimSpace(ev.ValidatorCommand) + " impersonate=" + actor
		}
	}
	if evIn != nil {
		cp := *evIn
		cp.DryRunRequired = true
		cp.DryRunPassed = passed
		if actor != "" {
			cp.ImpersonatedActor = actor
		}
		ev.VerdictDigest = effective.ComputeVerdictDigest(cp)
	}
	return ev
}

func validateEvidenceStatusForMutation(kind faberv1beta1.ActionKind, ev *faberv1beta1.EvidenceStatus) error {
	rec := effective.EvidenceRecord{
		ActionKind:     string(kind),
		DryRunRequired: kind == faberv1beta1.ActionKindK8sAction,
	}
	if ev != nil {
		rec.VerdictDigest = ev.VerdictDigest
		rec.SandboxClaimName = ev.SandboxClaimName
		rec.SandboxClass = ev.SandboxClass
		rec.EgressHosts = ev.EgressHosts
		rec.ValidatorCommand = ev.ValidatorCommand
		rec.ValidatorExitCode = ev.ValidatorExitCode
		rec.DryRunPassed = ev.DryRunPassed
		rec.DiffFiles = ev.DiffFiles
		rec.DiffLines = ev.DiffLines
		rec.SecretScanPassed = ev.SecretScanPassed
		if ev.RecordedAt != nil {
			rec.RecordedAt = ev.RecordedAt.Time
		}
	}
	return effective.ValidateEvidenceForMutation(rec)
}

func (r *Router) dispatchNotify(
	ctx context.Context,
	actionName string,
	req DispatchRequest,
	now time.Time,
) (*DispatchResult, error) {
	ts := metav1.NewTime(now)
	res := &DispatchResult{
		Status: faberv1beta1.ActionResultStatus{
			ActionName: actionName,
			Kind:       faberv1beta1.ActionKindNotify,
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
		ActionName: actionName,
		Target:     strings.TrimSpace(req.Target),
		Summary:    strings.TrimSpace(req.Summary),
	}
	if req.Notify != nil {
		notifyReq = *req.Notify
		if notifyReq.ActionName == "" {
			notifyReq.ActionName = actionName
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
	actionKind faberv1beta1.ActionKind,
	act *faberv1beta1.PlaybookAction,
	k8sPolicy *K8sActionPolicy,
	req DispatchRequest,
) (bool, string) {
	if req.BlastRadiusPassed != nil && !*req.BlastRadiusPassed {
		return false, req.BlastRadiusReason
	}

	switch actionKind {
	case faberv1beta1.ActionKindK8sAction:
		if req.K8sAction == nil {
			return false, "k8s_action payload is missing"
		}
		if err := ValidateK8sActionRequest(k8sPolicy, *req.K8sAction); err != nil {
			return false, err.Error()
		}
		return true, ""

	case faberv1beta1.ActionKindPushToPR:
		if act == nil || len(act.AllowedAuthors) == 0 {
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
	actionKind faberv1beta1.ActionKind,
	act *faberv1beta1.PlaybookAction,
	k8sPolicy *K8sActionPolicy,
	effectiveLevel faberv1beta1.TrustLevel,
	req DispatchRequest,
	res *DispatchResult,
) (RollbackFunc, error) {
	switch actionKind {
	case faberv1beta1.ActionKindOpenPR:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for open_pr")
		}
		if req.OpenPR == nil {
			return nil, errors.New("action: open_pr request payload is required")
		}
		syncReq := *req.OpenPR
		if act != nil && act.Draft {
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
		if act != nil && act.AutoMerge &&
			(effectiveLevel == faberv1beta1.TrustLevelAuto || effectiveLevel == faberv1beta1.TrustLevelAITL) &&
			prRes.Status != nil && prRes.Status.Number > 0 && prRes.Status.State == faberv1beta1.PullRequestStateOpen {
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

	case faberv1beta1.ActionKindCommentOnPR:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for comment_on_pr")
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

	case faberv1beta1.ActionKindPushToPR:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for push_to_pr")
		}
		if act == nil || len(act.AllowedAuthors) == 0 {
			return nil, errors.New("action: push_to_pr requires allowedAuthors on Playbook action")
		}
		if req.PushToPR == nil {
			return nil, errors.New("action: push_to_pr request payload is required")
		}
		pushReq := *req.PushToPR
		pushReq.AllowedAuthors = append([]string(nil), act.AllowedAuthors...)
		pushRes, err := r.forge.PushToPR(ctx, pushReq)
		if err != nil {
			return nil, err
		}
		res.PushResult = pushRes
		res.Status.Target = pushRes.URL
		res.Status.Message = fmt.Sprintf("pushed commit %s to PR #%d (%s)", pushRes.CommitSHA, pushRes.Number, pushRes.Branch)
		return nil, nil

	case faberv1beta1.ActionKindCreateIssue:
		if r.forge == nil {
			return nil, errors.New("action: forge client is required for create_issue")
		}
		if req.CreateIssue == nil {
			return nil, errors.New("action: create_issue request payload is required")
		}
		issueReq := *req.CreateIssue
		if act != nil {
			if len(issueReq.Labels) == 0 && len(act.Labels) > 0 {
				issueReq.Labels = append([]string(nil), act.Labels...)
			}
			if act.DedupeByTitle {
				issueReq.DedupeByTitle = true
			}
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

	case faberv1beta1.ActionKindWebhook:
		if r.webhook == nil {
			return nil, errors.New("action: webhook executor is required for webhook action")
		}
		if req.WebhookConfig == nil || !req.WebhookConfig.Enabled {
			return nil, errors.New("action: webhook connector config is required")
		}
		whReq := WebhookActionRequest{}
		if req.Webhook != nil {
			whReq = *req.Webhook
		}
		whRes, err := r.webhook.Execute(ctx, req.WebhookConfig, whReq)
		if err != nil {
			return nil, err
		}
		res.WebhookResult = whRes
		res.Status.Target = whRes.RedactedTarget
		res.Status.Message = fmt.Sprintf("webhook delivered (HTTP %d)", whRes.StatusCode)
		return nil, nil

	case faberv1beta1.ActionKindK8sAction:
		if r.k8sExec == nil {
			return nil, errors.New("action: K8sActionExecutor is required for k8s_action")
		}
		if req.K8sAction == nil {
			return nil, errors.New("action: k8s_action request payload is required")
		}
		k8sRes, err := r.k8sExec.Execute(ctx, k8sPolicy, *req.K8sAction)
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
		return nil, fmt.Errorf("action: unsupported action kind %q", actionKind)
	}
}

func normalizeActionKind(raw faberv1beta1.ActionKind) faberv1beta1.ActionKind {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case "noop":
		return ActionKindNoop
	case "notify":
		return faberv1beta1.ActionKindNotify
	case "openpr", "open_pr":
		return faberv1beta1.ActionKindOpenPR
	case "comment_on_pr", "commentonpr":
		return faberv1beta1.ActionKindCommentOnPR
	case "push_to_pr", "pushtopr":
		return faberv1beta1.ActionKindPushToPR
	case "review_pr", "reviewpr":
		return faberv1beta1.ActionKindReviewPR
	case "create_issue", "createissue":
		return faberv1beta1.ActionKindCreateIssue
	case "webhook":
		return faberv1beta1.ActionKindWebhook
	case "k8s_action", "k8saction":
		return faberv1beta1.ActionKindK8sAction
	default:
		return raw
	}
}

func collectPlannedTargets(
	actionKind faberv1beta1.ActionKind,
	whCfg *WebhookActionConfig,
	req DispatchRequest,
) []string {
	var targets []string
	switch actionKind {
	case faberv1beta1.ActionKindK8sAction:
		if req.K8sAction != nil {
			for _, t := range req.K8sAction.Targets {
				targets = append(targets, fmt.Sprintf("%s:%s", req.K8sAction.Operation, t.String()))
			}
		}
	case faberv1beta1.ActionKindOpenPR:
		if req.OpenPR != nil && req.OpenPR.Diff != nil {
			for _, a := range req.OpenPR.Diff.Additions {
				targets = append(targets, a.Path)
			}
			for _, d := range req.OpenPR.Diff.Deletions {
				targets = append(targets, d.Path)
			}
		}
	case faberv1beta1.ActionKindPushToPR:
		if req.PushToPR != nil {
			targets = append(targets, fmt.Sprintf("pr#%d", req.PushToPR.PRNumber))
		}
	case faberv1beta1.ActionKindReviewPR:
		if req.ReviewPR != nil && req.ReviewPR.PRNumber > 0 {
			targets = append(targets, fmt.Sprintf("pr#%d", req.ReviewPR.PRNumber))
		}
	case faberv1beta1.ActionKindCommentOnPR:
		if req.CommentOnPR != nil {
			targets = append(targets, fmt.Sprintf("pr#%d", req.CommentOnPR.PRNumber))
		}
	case faberv1beta1.ActionKindCreateIssue:
		if req.CreateIssue != nil && strings.TrimSpace(req.CreateIssue.Title) != "" {
			targets = append(targets, strings.TrimSpace(req.CreateIssue.Title))
		}
	case faberv1beta1.ActionKindWebhook:
		if whCfg != nil && strings.TrimSpace(whCfg.URL) != "" {
			targets = append(targets, redactWebhookURL(whCfg.URL))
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
