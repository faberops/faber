package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	gitopspolicy "github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/operator/trust"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultApprovalTimeout is the default window before a WaitingApproval run expires.
	DefaultApprovalTimeout = 24 * time.Hour

	// DefaultApprovalSweepInterval is the default period between background
	// approval expiry sweeps.
	DefaultApprovalSweepInterval = time.Minute

	approvalFinalizationBatchSize = 100

	annotationApprovedByLegacy = "faberops.dev/approved-by"
)

// CheckpointUsage preserves exact token and USD cost accounting across a
// WaitingApproval pause/resume boundary.
type CheckpointUsage struct {
	InputTokens     int64   `json:"inputTokens"`
	CachedTokens    int64   `json:"cachedTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	ReasoningTokens int64   `json:"reasoningTokens"`
	CostUSD         float64 `json:"costUsd"`
}

// RunCheckpoint is the zstd-compressed JSON payload persisted in
// store.Checkpoint.CheckpointBlob when a run pauses for human approval after
// sandbox teardown.
type RunCheckpoint struct {
	Output               json.RawMessage                   `json:"output,omitempty"`
	Diff                 *sandbox.DiffResult               `json:"diff,omitempty"`
	Validation           *sandbox.ValidationResult         `json:"validation,omitempty"`
	DiffArtifactID       string                            `json:"diffArtifactId,omitempty"`
	ValidationArtifactID string                            `json:"validationArtifactId,omitempty"`
	VerifierSummary      string                            `json:"verifierSummary,omitempty"`
	VerifierModel        string                            `json:"verifierModel,omitempty"`
	SandboxClass         string                            `json:"sandboxClass,omitempty"`
	ValidatorCommand     string                            `json:"validatorCommand,omitempty"`
	RenderedDiffSummary  string                            `json:"renderedDiffSummary,omitempty"`
	UpstreamSummary      string                            `json:"upstreamSummary,omitempty"`
	UpstreamDiffSummary  string                            `json:"upstreamDiffSummary,omitempty"`
	FanOutImpactMatrix   string                            `json:"fanOutImpactMatrix,omitempty"`
	Evidence             *faberv1beta1.EvidenceStatus      `json:"evidence,omitempty"`
	EvidenceInput        *effective.EvidenceInput          `json:"evidenceInput,omitempty"`
	MatchedRouteNames    []string                          `json:"matchedRouteNames,omitempty"`
	SuggestedRule        string                            `json:"suggestedRule,omitempty"`
	Lesson               string                            `json:"lesson,omitempty"`
	RootCause            string                            `json:"rootCause,omitempty"`
	TargetPath           string                            `json:"targetPath,omitempty"`
	Tier                 int                               `json:"tier"`
	Steps                int                               `json:"steps"`
	Usage                CheckpointUsage                   `json:"usage"`
	StartedAt            time.Time                         `json:"startedAt"`
	ModelPrimary         string                            `json:"modelPrimary,omitempty"`
	TriggeredBy          string                            `json:"triggeredBy,omitempty"`
	PR                   *faberv1beta1.PullRequestStatus   `json:"pr,omitempty"`
	Verification         *faberv1beta1.VerificationStatus  `json:"verification,omitempty"`
	TrustDecision        *faberv1beta1.TrustDecisionStatus `json:"trustDecision,omitempty"`
}

type resolvedApproverACL struct {
	AllowedActors           []string
	AllowedGroups           []string
	RequireDistinctApprover bool
	MinApprovals            int32
}

func (a resolvedApproverACL) hasSubjects() bool {
	return len(a.AllowedActors) > 0 || len(a.AllowedGroups) > 0
}

func (a resolvedApproverACL) allows(actor string, groups []string) bool {
	if !a.hasSubjects() {
		return true
	}
	trimmed := strings.TrimSpace(actor)
	if trimmed != "" {
		for _, allowed := range a.AllowedActors {
			if strings.EqualFold(strings.TrimSpace(allowed), trimmed) {
				return true
			}
		}
	}
	for _, g := range groups {
		tg := strings.TrimSpace(g)
		if tg == "" {
			continue
		}
		for _, allowed := range a.AllowedGroups {
			if strings.EqualFold(strings.TrimSpace(allowed), tg) {
				return true
			}
		}
	}
	return false
}

func (r *AutomationRunReconciler) resolveAutomationApproverACL(
	ctx context.Context,
	namespace, automationName string,
) resolvedApproverACL {
	acl := resolvedApproverACL{MinApprovals: 1}
	if r.Client == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(automationName) == "" {
		return acl
	}
	var auto faberv1beta1.Automation
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: automationName}, &auto); err != nil {
		return acl
	}
	tp, err := trust.SelectMatchingPolicyForAutomation(ctx, r.Client, &auto)
	if err != nil || tp == nil || tp.Spec.Approvers == nil {
		return acl
	}
	ap := tp.Spec.Approvers
	acl.AllowedActors = append([]string(nil), ap.AllowedActors...)
	acl.AllowedGroups = append([]string(nil), ap.AllowedGroups...)
	acl.RequireDistinctApprover = ap.RequireDistinctApprover
	acl.MinApprovals = ap.EffectiveMinVotes()
	return acl
}

func (r *AutomationRunReconciler) resolveCheckpointRunID(ctx context.Context, run *faberv1beta1.AutomationRun, preRunID string) (string, bool) {
	if r.Store == nil || run == nil {
		return "", false
	}
	if preRunID != "" {
		if _, err := r.Store.GetCheckpoint(ctx, preRunID); err == nil {
			return preRunID, true
		}
	}
	existing, err := r.Store.GetRunByNamespacedName(ctx, run.Namespace, run.Name)
	if err != nil {
		return "", false
	}
	if !run.CreationTimestamp.IsZero() && existing.StartedAt.Before(run.CreationTimestamp.Add(-5*time.Second)) {
		return "", false
	}
	if _, err := r.Store.GetCheckpoint(ctx, existing.ID); err == nil {
		return existing.ID, true
	}
	return "", false
}

func (r *AutomationRunReconciler) pauseForApproval(
	ctx context.Context,
	resolved *ResolvedAutomation,
	run *faberv1beta1.AutomationRun,
	storeRun *store.Run,
	runID string,
	output []byte,
	tier1Res *Tier1ExecutionResult,
	evInput *effective.EvidenceInput,
	matchedRoutes []MatchedPlaybookRoute,
	startedAt time.Time,
	nextSeq func() int,
) (ctrl.Result, error) {
	auto := resolved.Automation
	repo := resolved.PrimaryRepo
	if r.Store == nil {
		return ctrl.Result{}, r.failRun(ctx, run, auto, resolved.Connectors, runID, startedAt, errors.New("store is required for HITL approval checkpoints"))
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	approvalTimeout := DefaultApprovalTimeout
	if auto.Spec.Parameters != nil {
		if raw := strings.TrimSpace(auto.Spec.Parameters["approvalTimeout"]); raw != "" {
			if d, err := time.ParseDuration(raw); err == nil && d > 0 {
				approvalTimeout = d
			}
		}
	}
	expiresAt := now.Add(approvalTimeout)

	matchedNames := make([]string, 0, len(matchedRoutes))
	for _, m := range matchedRoutes {
		matchedNames = append(matchedNames, m.Route.Name)
	}

	var evCopy *faberv1beta1.EvidenceStatus
	if run.Status.Evidence != nil {
		evCopy = run.Status.Evidence.DeepCopy()
	}
	var prCopy *faberv1beta1.PullRequestStatus
	if run.Status.PR != nil {
		prCopy = run.Status.PR.DeepCopy()
	}
	var verCopy *faberv1beta1.VerificationStatus
	if run.Status.Verification != nil {
		verCopy = run.Status.Verification.DeepCopy()
	}
	var tdCopy *faberv1beta1.TrustDecisionStatus
	if run.Status.TrustDecision != nil {
		tdCopy = run.Status.TrustDecision.DeepCopy()
	}

	payload := RunCheckpoint{
		Output:            append([]byte(nil), output...),
		Evidence:          evCopy,
		EvidenceInput:     evInput,
		MatchedRouteNames: matchedNames,
		SuggestedRule:     storeRun.SuggestedRule,
		Lesson:            storeRun.Lesson,
		RootCause:         storeRun.RootCause,
		TargetPath:        storeRun.TargetPath,
		Tier:              storeRun.Tier,
		Steps:             storeRun.Steps,
		Usage: CheckpointUsage{
			InputTokens:     storeRun.InputTokens,
			CachedTokens:    storeRun.CachedTokens,
			OutputTokens:    storeRun.OutputTokens,
			ReasoningTokens: storeRun.ReasoningTokens,
			CostUSD:         storeRun.CostUSD,
		},
		StartedAt:     startedAt,
		ModelPrimary:  storeRun.ModelPrimary,
		TriggeredBy:   strings.TrimSpace(run.Spec.Actor),
		PR:            prCopy,
		Verification:  verCopy,
		TrustDecision: tdCopy,
	}
	if tier1Res != nil {
		payload.Diff = tier1Res.Diff
		payload.Validation = tier1Res.Validation
		payload.DiffArtifactID = tier1Res.DiffArtifactID
		payload.ValidationArtifactID = tier1Res.ValidationArtifactID
		payload.VerifierSummary = tier1Res.VerifierSummary
		payload.VerifierModel = tier1Res.VerifierModel
		payload.SandboxClass = tier1Res.SandboxClass
		payload.ValidatorCommand = tier1Res.ValidatorCommand
		payload.RenderedDiffSummary = tier1Res.RenderedDiffSummary
		payload.UpstreamSummary = tier1Res.UpstreamSummary
		payload.UpstreamDiffSummary = tier1Res.UpstreamDiffSummary
		payload.FanOutImpactMatrix = tier1Res.FanOutImpactMatrix
	}

	blob, err := json.Marshal(payload)
	if err != nil {
		return ctrl.Result{}, r.failRun(ctx, run, auto, resolved.Connectors, runID, startedAt, fmt.Errorf("marshal approval checkpoint: %w", err))
	}

	repoName := ""
	if repo != nil {
		repoName = repo.Name
	}
	acl := r.resolveAutomationApproverACL(ctx, auto.Namespace, auto.Name)
	requiredApprovals := int(acl.MinApprovals)
	if requiredApprovals <= 0 {
		requiredApprovals = 1
	}
	cp := &store.Checkpoint{
		RunID:             runID,
		PolicyNamespace:   auto.Namespace,
		PolicyName:        auto.Name,
		RepoName:          repoName,
		CheckpointBlob:    blob,
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: requiredApprovals,
		ExpiresAt:         expiresAt,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := r.Store.SaveCheckpoint(ctx, cp); err != nil {
		return ctrl.Result{}, r.failRun(ctx, run, auto, resolved.Connectors, runID, startedAt, fmt.Errorf("save approval checkpoint: %w", err))
	}

	seq := 0
	if nextSeq != nil {
		seq = nextSeq()
	}
	appendStepAndPublish(ctx, r.Store, r.logger(), auto.Name, &store.RunStep{
		RunID: runID,
		Seq:   seq,
		Kind:  store.StepKindApproval,
		Name:  "approval_requested",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"state":         faberv1beta1.ApprovalStatePending,
			"expiresAt":     expiresAt.Format(time.RFC3339),
			"matchedRoutes": matchedNames,
		}),
	})

	expiresMeta := metav1.NewTime(expiresAt)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseWaitingApproval
	run.Status.FinishedAt = nil
	run.Status.Approval = &faberv1beta1.ApprovalStatus{
		Required:          true,
		State:             faberv1beta1.ApprovalStatePending,
		ExpiresAt:         &expiresMeta,
		RequiredApprovals: int32(requiredApprovals), // #nosec G115 -- bounded to [1,5]
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "WaitingApproval",
		Message:            fmt.Sprintf("paused awaiting human approval until %s", expiresAt.Format(time.RFC3339)),
	})
	storeRun.Phase = string(faberv1beta1.RunPhaseWaitingApproval)
	storeRun.FinishedAt = nil
	if run.Status.PR != nil {
		storeRun.PRURL = run.Status.PR.URL
		storeRun.PRNumber = int(run.Status.PR.Number)
		storeRun.PRBranch = run.Status.PR.Branch
		storeRun.PRCommitSHA = run.Status.PR.CommitSHA
		storeRun.PRVerified = run.Status.PR.Verified
		storeRun.PRState = string(run.Status.PR.State)
	}
	r.persistStoreRun(ctx, storeRun)

	if err := r.updateRunStatus(ctx, run); err != nil {
		return ctrl.Result{}, err
	}

	if r.Metrics != nil {
		r.Metrics.IncWaitingApprovals(auto.Name)
	}
	r.publishLifecycleEvent(ctx, runID, auto.Name, store.EventRunWaitingApproval, map[string]any{
		"phase":         string(faberv1beta1.RunPhaseWaitingApproval),
		"expiresAt":     expiresAt.Format(time.RFC3339),
		"matchedRoutes": matchedNames,
	})
	r.Audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventApprovalRequested,
		Namespace: auto.Namespace,
		Policy:    auto.Name,
		RunID:     runID,
		Outcome:   "pending",
		Details: map[string]any{
			"expiresAt":         expiresAt.Format(time.RFC3339),
			"matchedRoutes":     matchedNames,
			"requiredApprovals": requiredApprovals,
		},
	})
	r.notifyWaitingApproval(ctx, auto, resolved.Connectors, run, runID, tier1Res, matchedNames, storeRun, expiresAt)

	return ctrl.Result{RequeueAfter: requeueDelayUntil(expiresAt, now)}, nil
}

func (r *AutomationRunReconciler) reconcileWaitingApproval(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	runID, execKey string,
	now time.Time,
) (ctrl.Result, error) {
	if !r.tryClaimExecution(execKey) {
		// The sweeper can persist a terminal run without successfully updating the CR.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	defer r.releaseExecution(execKey)

	if termRun, ok := r.findTerminalStoreRun(ctx, run, runID); ok {
		if err := r.syncCRStatusFromStoreRun(ctx, run, termRun, nil); err != nil {
			return ctrl.Result{}, err
		}
		r.markCompletedKey(execKey)
		return ctrl.Result{}, nil
	}

	if r.Store == nil || runID == "" {
		return ctrl.Result{}, r.failRun(ctx, run, nil, nil, runID, now, errors.New("approval checkpoint unavailable: store or run id missing"))
	}

	cp, err := r.Store.GetCheckpoint(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		return ctrl.Result{}, r.failRun(ctx, run, nil, nil, runID, now, errors.New("approval checkpoint not found"))
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("controller: load approval checkpoint %q: %w", runID, err)
	}

	cancelRequested := r.isCancellationRequested(run, runID)
	if cancelRequested && cp.Decision == store.ApprovalDecisionApproved && run.Status.PRMergeRetry != nil {
		startedAt := now
		if run.Status.StartedAt != nil {
			startedAt = run.Status.StartedAt.UTC()
		}
		return ctrl.Result{}, r.cancelRun(ctx, run, cp.PolicyName, runID, startedAt, now, int(run.Status.Steps), 0, nil)
	}
	if cancelRequested && cp.Decision == store.ApprovalDecisionPending {
		decided, decErr := r.Store.DecideCheckpoint(ctx, runID, store.ApprovalDecisionRejected, "cancel", "automation run cancelled", now)
		if decErr == nil {
			cp = decided
			r.Audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventApprovalDecided,
				Namespace: cp.PolicyNamespace,
				Policy:    cp.PolicyName,
				RunID:     cp.RunID,
				Actor:     cp.DecidedBy,
				Outcome:   string(cp.Decision),
				Reason:    cp.Comment,
			})
			if r.Metrics != nil {
				r.Metrics.DecWaitingApprovals(cp.PolicyName)
			}
			run.Status.Approval = buildApprovalStatus(cp)
			startedAt := now
			if run.Status.StartedAt != nil {
				startedAt = run.Status.StartedAt.UTC()
			}
			return ctrl.Result{}, r.cancelRun(ctx, run, cp.PolicyName, runID, startedAt, now, int(run.Status.Steps), 0, nil)
		}
		if !errors.Is(decErr, store.ErrConflict) {
			return ctrl.Result{}, decErr
		}
		cp, err = r.Store.GetCheckpoint(ctx, runID)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("controller: reload conflicted checkpoint %q: %w", runID, err)
		}
	}

	if cp.Decision == store.ApprovalDecisionPending {
		if annDec, ok := parseApprovalDecisionAnnotation(run); ok {
			rawActor := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationApprovalActor])
			if rawActor == "" {
				rawActor = strings.TrimSpace(run.Annotations[annotationApprovedByLegacy])
			}
			actor := rawActor
			if actor == "" {
				actor = "annotation"
			}
			comment := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationApprovalComment])

			acl := r.resolveAutomationApproverACL(ctx, cp.PolicyNamespace, cp.PolicyName)
			actionName := "approve"
			if annDec == store.ApprovalDecisionRejected {
				actionName = "reject"
			}
			if acl.hasSubjects() && (rawActor == "" || !acl.allows(rawActor, nil)) {
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventAuthzDenied,
					Namespace: cp.PolicyNamespace,
					Policy:    cp.PolicyName,
					RunID:     cp.RunID,
					Actor:     actor,
					Outcome:   "denied",
					Reason:    "not_owner",
					Details:   map[string]any{"action": actionName, "source": "annotation"},
				})
				if r.Metrics != nil {
					r.Metrics.IncAuthzDenied(actionName, "not_owner")
				}
				return ctrl.Result{RequeueAfter: requeueDelayUntil(cp.ExpiresAt, now)}, nil
			}
			if annDec == store.ApprovalDecisionApproved && acl.RequireDistinctApprover {
				triggeredBy := strings.TrimSpace(run.Spec.Actor)
				if triggeredBy != "" && rawActor != "" && strings.EqualFold(triggeredBy, rawActor) {
					r.Audit.Record(observability.AuditEvent{
						EventType: observability.AuditEventAuthzDenied,
						Namespace: cp.PolicyNamespace,
						Policy:    cp.PolicyName,
						RunID:     cp.RunID,
						Actor:     actor,
						Outcome:   "denied",
						Reason:    "distinct_approver_required",
						Details:   map[string]any{"action": actionName, "source": "annotation"},
					})
					if r.Metrics != nil {
						r.Metrics.IncAuthzDenied("approve", "distinct_approver_required")
					}
					return ctrl.Result{RequeueAfter: requeueDelayUntil(cp.ExpiresAt, now)}, nil
				}
			}

			required := int(acl.MinApprovals)
			if cp.RequiredApprovals > required {
				required = cp.RequiredApprovals
			}
			if required <= 0 {
				required = 1
			}

			if annDec == store.ApprovalDecisionApproved && required > 1 {
				voted, completed, voteErr := r.Store.RecordApprovalVote(ctx, runID, store.ApprovalVote{
					Actor:     actor,
					DecidedAt: now,
					Comment:   comment,
				}, required)
				switch {
				case errors.Is(voteErr, store.ErrAlreadyVoted):
					r.syncPendingApprovalStatus(ctx, run, cp)
					return ctrl.Result{RequeueAfter: requeueDelayUntil(cp.ExpiresAt, now)}, nil
				case errors.Is(voteErr, store.ErrConflict):
					cp, err = r.Store.GetCheckpoint(ctx, runID)
					if err != nil {
						return ctrl.Result{}, fmt.Errorf("controller: reload conflicted checkpoint %q: %w", runID, err)
					}
				case voteErr != nil:
					return ctrl.Result{}, voteErr
				case !completed:
					r.syncPendingApprovalStatus(ctx, run, voted)
					return ctrl.Result{RequeueAfter: requeueDelayUntil(voted.ExpiresAt, now)}, nil
				default:
					cp = voted
					r.Audit.Record(observability.AuditEvent{
						EventType: observability.AuditEventApprovalDecided,
						Namespace: cp.PolicyNamespace,
						Policy:    cp.PolicyName,
						RunID:     cp.RunID,
						Actor:     cp.DecidedBy,
						Outcome:   string(cp.Decision),
						Reason:    cp.Comment,
					})
				}
			} else {
				decided, decErr := r.Store.DecideCheckpoint(ctx, runID, annDec, actor, comment, now)
				switch {
				case errors.Is(decErr, store.ErrConflict):
					cp, err = r.Store.GetCheckpoint(ctx, runID)
					if err != nil {
						return ctrl.Result{}, fmt.Errorf("controller: reload conflicted checkpoint %q: %w", runID, err)
					}
				case decErr != nil:
					return ctrl.Result{}, decErr
				default:
					cp = decided
					r.Audit.Record(observability.AuditEvent{
						EventType: observability.AuditEventApprovalDecided,
						Namespace: cp.PolicyNamespace,
						Policy:    cp.PolicyName,
						RunID:     cp.RunID,
						Actor:     cp.DecidedBy,
						Outcome:   string(cp.Decision),
						Reason:    cp.Comment,
					})
				}
			}
		} else if !now.Before(cp.ExpiresAt) {
			decided, decErr := r.Store.DecideCheckpoint(
				ctx,
				runID,
				store.ApprovalDecisionExpired,
				"system",
				"approval timed out without human decision",
				now,
			)
			switch {
			case errors.Is(decErr, store.ErrConflict):
				cp, err = r.Store.GetCheckpoint(ctx, runID)
				if err != nil {
					return ctrl.Result{}, fmt.Errorf("controller: reload conflicted checkpoint %q: %w", runID, err)
				}
			case decErr != nil:
				return ctrl.Result{}, decErr
			default:
				cp = decided
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventApprovalDecided,
					Namespace: cp.PolicyNamespace,
					Policy:    cp.PolicyName,
					RunID:     cp.RunID,
					Actor:     cp.DecidedBy,
					Outcome:   string(cp.Decision),
					Reason:    cp.Comment,
				})
			}
		} else {
			r.syncPendingApprovalStatus(ctx, run, cp)
			return ctrl.Result{RequeueAfter: requeueDelayUntil(cp.ExpiresAt, now)}, nil
		}
	}

	if err := r.finalizeDecidedCheckpoint(ctx, run, cp, now); err != nil {
		if errors.Is(err, errPRMergeDeferred) {
			delay := prMergeRetryInterval
			if retry := run.Status.PRMergeRetry; retry != nil {
				delay = requeueDelayUntil(retry.NextAttemptAt.Time, now)
			}
			return ctrl.Result{RequeueAfter: delay}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// FinalizeExpiredCheckpoint finalizes a checkpoint that has already been
// transitioned to ApprovalDecisionExpired by ApprovalExpirySweeper.
func (r *AutomationRunReconciler) FinalizeExpiredCheckpoint(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	cp *store.Checkpoint,
	now time.Time,
) error {
	if cp == nil {
		return nil
	}
	return r.finalizeDecidedCheckpoint(ctx, run, cp, now)
}

func (r *AutomationRunReconciler) finalizeDecidedCheckpoint(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	cp *store.Checkpoint,
	now time.Time,
) error {
	if cp == nil {
		return errors.New("controller: nil checkpoint")
	}
	var stRun *store.Run
	if r.Store != nil {
		fetched, err := r.Store.GetRun(ctx, cp.RunID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("controller: load approval run %q: %w", cp.RunID, err)
		}
		stRun = fetched
		if stRun != nil && faberv1beta1.RunPhase(stRun.Phase).IsTerminal() {
			if run != nil && !run.Status.Phase.IsTerminal() {
				return r.syncCRStatusFromStoreRun(ctx, run, stRun, cp)
			}
			return nil
		}
	}

	var payload RunCheckpoint
	if len(cp.CheckpointBlob) > 0 {
		if err := json.Unmarshal(cp.CheckpointBlob, &payload); err != nil {
			return fmt.Errorf("controller: decode approval checkpoint %q: %w", cp.RunID, err)
		}
	}

	switch cp.Decision {
	case store.ApprovalDecisionApproved:
		if r.Metrics != nil && (run == nil || run.Status.PRMergeRetry == nil) {
			r.Metrics.DecWaitingApprovals(cp.PolicyName)
			r.Metrics.IncApproval(cp.PolicyName, string(cp.Decision))
		}
		return r.resumeApprovedCheckpoint(ctx, run, stRun, cp, &payload, now)
	case store.ApprovalDecisionRejected, store.ApprovalDecisionExpired:
		return r.finalizeRejectedOrExpiredCheckpoint(ctx, run, stRun, cp, &payload, now)
	default:
		return nil
	}
}

func (r *AutomationRunReconciler) resumeApprovedCheckpoint(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	stRun *store.Run,
	cp *store.Checkpoint,
	payload *RunCheckpoint,
	now time.Time,
) error {
	logger := r.logger()
	startedAt := payload.StartedAt
	if startedAt.IsZero() {
		startedAt = cp.CreatedAt
	}
	if startedAt.IsZero() {
		startedAt = now
	}
	if stRun == nil {
		stRun = &store.Run{
			ID:              cp.RunID,
			PolicyName:      cp.PolicyName,
			RepoName:        cp.RepoName,
			Phase:           string(faberv1beta1.RunPhaseWaitingApproval),
			Tier:            payload.Tier,
			Steps:           payload.Steps,
			InputTokens:     payload.Usage.InputTokens,
			CachedTokens:    payload.Usage.CachedTokens,
			OutputTokens:    payload.Usage.OutputTokens,
			ReasoningTokens: payload.Usage.ReasoningTokens,
			CostUSD:         payload.Usage.CostUSD,
			OutputJSON:      string(payload.Output),
			SuggestedRule:   payload.SuggestedRule,
			Lesson:          payload.Lesson,
			RootCause:       payload.RootCause,
			TargetPath:      payload.TargetPath,
			ModelPrimary:    payload.ModelPrimary,
			StartedAt:       startedAt,
		}
		if run != nil {
			stRun.Namespace = run.Namespace
			stRun.Name = run.Name
			stRun.DedupeKey = run.Spec.DedupeKey
			stRun.TriggerSource = run.Spec.TriggerSource
			stRun.DryRun = run.Spec.DryRun
		}
	}

	if run != nil {
		hydrateStatusFromCheckpoint(run, payload, cp)
		if retry := run.Status.PRMergeRetry; retry != nil && run.Status.PR != nil &&
			run.Status.PR.State == faberv1beta1.PullRequestStateOpen && now.Before(retry.NextAttemptAt.Time) {
			return errPRMergeDeferred
		}
	}

	var auto faberv1beta1.Automation
	if err := r.Get(ctx, types.NamespacedName{Namespace: cp.PolicyNamespace, Name: cp.PolicyName}, &auto); err != nil {
		return r.failApprovedResume(ctx, run, nil, nil, stRun, cp, startedAt, now, fmt.Errorf("load Automation %s/%s: %w", cp.PolicyNamespace, cp.PolicyName, err))
	}

	resolved, err := ResolveAutomation(ctx, r.Client, &auto, ResolveOptions{Now: now})
	if err != nil {
		return r.failApprovedResume(ctx, run, &auto, nil, stRun, cp, startedAt, now, fmt.Errorf("resolve Automation %s/%s: %w", auto.Namespace, auto.Name, err))
	}
	pb := resolved.Playbook
	repo := resolved.PrimaryRepo
	if repo == nil && stRun != nil && strings.TrimSpace(stRun.RepoName) != "" {
		var ownedRepo faberv1beta1.Repository
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: strings.TrimSpace(stRun.RepoName)}, &ownedRepo); getErr == nil {
			repo = &ownedRepo
			resolved.PrimaryRepo = repo
		}
	}

	var tier1Res *Tier1ExecutionResult
	if payload.Diff != nil || payload.Validation != nil || payload.VerifierSummary != "" {
		tier1Res = &Tier1ExecutionResult{
			Diff:                 payload.Diff,
			Validation:           payload.Validation,
			DiffArtifactID:       payload.DiffArtifactID,
			ValidationArtifactID: payload.ValidationArtifactID,
			VerifierSummary:      payload.VerifierSummary,
			VerifierModel:        payload.VerifierModel,
			SandboxClass:         payload.SandboxClass,
			ValidatorCommand:     payload.ValidatorCommand,
			RenderedDiffSummary:  payload.RenderedDiffSummary,
			UpstreamSummary:      payload.UpstreamSummary,
			UpstreamDiffSummary:  payload.UpstreamDiffSummary,
			FanOutImpactMatrix:   payload.FanOutImpactMatrix,
		}
	}

	// Re-enforce hard diff policy gates before any post-approval mutation.
	if tier1Res.HasChanges() {
		diffEval := r.DiffEvaluator
		if diffEval == nil {
			diffEval = gitopspolicy.NewEvaluator(r.Metrics)
		}
		var protectedWorkloads []faberv1beta1.ProtectedWorkloadSelector
		if resolved.TrustPolicy != nil {
			protectedWorkloads = append(protectedWorkloads, resolved.TrustPolicy.Spec.ProtectedWorkloads...)
		}
		if repo != nil {
			protectedWorkloads = append(protectedWorkloads, repo.Spec.Guardrails.ProtectedWorkloads...)
		}
		evalRes := diffEval.Evaluate(gitopspolicy.EvalRequest{
			PolicyName:         auto.Name,
			Repository:         repo,
			Automation:         &auto,
			ProtectedWorkloads: protectedWorkloads,
			Diff:               tier1Res.Diff,
			Validation:         tier1Res.Validation,
		})
		if !evalRes.Allowed {
			return r.failApprovedResume(ctx, run, &auto, resolved.Connectors, stRun, cp, startedAt, now, evalRes.Err())
		}
	}

	nextSeq := func() int {
		if r.Store == nil {
			return payload.Steps + 1
		}
		steps, err := r.Store.ListSteps(ctx, cp.RunID)
		if err != nil || len(steps) == 0 {
			return payload.Steps + 1
		}
		return steps[len(steps)-1].Seq + 1
	}

	if run == nil || run.Status.PRMergeRetry == nil {
		appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
			RunID: cp.RunID,
			Seq:   nextSeq(),
			Kind:  store.StepKindApproval,
			Name:  "approval_approved",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"state":     faberv1beta1.ApprovalStateApproved,
				"decidedBy": cp.DecidedBy,
				"comment":   cp.Comment,
			}),
		})
	}

	tier1Cfg := resolveTier1Config(repo, &auto, pb)
	routeExec := r.resolveRouteExecutor(tier1Cfg.enabled, logger)
	allMatched, err := EvaluateMatchingRoutes(routeExec.CEL, pb, payload.Output)
	if err != nil {
		return r.failApprovedResume(ctx, run, &auto, resolved.Connectors, stRun, cp, startedAt, now, err)
	}
	pendingRoutes := selectPendingRoutes(allMatched, payload.MatchedRouteNames)

	remainingRoutes, handledOpenPR, mergeErr := r.maybeMergeAlreadyOpenPR(ctx, resolved, run, pendingRoutes, cp, now, logger)
	if mergeErr != nil {
		if isDependencyUpgradeRun(run) && run.Status.PR != nil && run.Status.PR.State == faberv1beta1.PullRequestStateOpen {
			retry := run.Status.PRMergeRetry
			if (retry == nil && errors.Is(mergeErr, forge.ErrMergeNotReady) && !errors.Is(mergeErr, errPRMergeDeferred)) ||
				(retry != nil && now.Before(retry.StartedAt.Add(upgradeMergeRetryWindow))) {
				return r.deferUpgradeMerge(ctx, resolved, run, cp, now, mergeErr)
			}
		}
		if errors.Is(mergeErr, errPRMergeDeferred) {
			if logger != nil {
				logger.Info("deferring approved PR merge until checks/mergeability settle",
					slog.String("run", run.Name),
					slog.String("reason", mergeErr.Error()),
					slog.Duration("requeue_after", prMergeRetryInterval),
				)
			}
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               conditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: run.Generation,
				Reason:             "WaitingMerge",
				Message:            truncateStatusText(mergeErr.Error()),
			})
			if uerr := r.updateRunStatus(ctx, run); uerr != nil && logger != nil {
				logger.Warn("update run status while waiting for PR merge", slog.Any("error", uerr))
			}
			return mergeErr
		}
		return r.failApprovedResume(ctx, run, &auto, resolved.Connectors, stRun, cp, startedAt, now, mergeErr)
	}
	var routeOutcome routeExecutionOutcome
	if handledOpenPR {
		routeOutcome.ExecutedAction = true
	}
	if len(remainingRoutes) > 0 || !handledOpenPR {
		var execErr error
		routeOutcome, execErr = r.executeMatchedRoutes(ctx, routeDispatchOptions{
			Resolved:         resolved,
			Run:              run,
			RunID:            cp.RunID,
			Output:           payload.Output,
			Tier1:            tier1Res,
			EvidenceInput:    payload.EvidenceInput,
			MatchedRoutes:    remainingRoutes,
			RouteExec:        routeExec,
			HumanApproved:    true,
			VerifierRan:      tier1Res != nil && strings.TrimSpace(tier1Res.VerifierModel) != "",
			VerifierApproved: tier1Res != nil && strings.TrimSpace(tier1Res.VerifierModel) != "",
			VerifierReason:   payload.VerifierSummary,
			NextSeq:          nextSeq,
			Logger:           logger,
		})
		if execErr != nil {
			return r.failApprovedResume(ctx, run, &auto, resolved.Connectors, stRun, cp, startedAt, now, execErr)
		}
		if handledOpenPR {
			routeOutcome.ExecutedAction = true
		}
	}

	finishedAt := now
	if r.Now != nil {
		finishedAt = r.Now().UTC()
	}
	finishedMeta := metav1.NewTime(finishedAt)

	if run != nil {
		run.Status.ObservedGeneration = run.Generation
		run.Status.Phase = faberv1beta1.RunPhaseSucceeded
		run.Status.PRMergeRetry = nil
		run.Status.FinishedAt = &finishedMeta
		run.Status.Error = ""
		run.Status.Approval = buildApprovalStatus(cp)
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: run.Generation,
			Reason:             "Succeeded",
			Message:            fmt.Sprintf("approved by %s and completed successfully", cp.DecidedBy),
		})
		if run.Status.PR != nil {
			stRun.PRURL = run.Status.PR.URL
			stRun.PRNumber = int(run.Status.PR.Number)
			stRun.PRBranch = run.Status.PR.Branch
			stRun.PRCommitSHA = run.Status.PR.CommitSHA
			stRun.PRVerified = run.Status.PR.Verified
			stRun.PRState = string(run.Status.PR.State)
		}
	}

	// Persist terminal store state before updating the CR status so a transient
	// status conflict never causes the reconciler to re-execute side effects.
	stRun.Phase = string(faberv1beta1.RunPhaseSucceeded)
	stRun.Error = ""
	stRun.FinishedAt = &finishedAt
	r.persistStoreRun(ctx, stRun)

	if run != nil {
		if err := r.updateRunStatus(ctx, run); err != nil {
			return err
		}
	}

	r.publishLifecycleEvent(ctx, cp.RunID, auto.Name, store.EventRunApproved, map[string]any{
		"phase":     stRun.Phase,
		"decidedBy": cp.DecidedBy,
		"prUrl":     stRun.PRURL,
	})
	if r.Metrics != nil {
		triggerSrc := stRun.TriggerSource
		if run != nil {
			triggerSrc = run.Spec.TriggerSource
		}
		r.Metrics.RecordRunCompleted(auto.Name, string(faberv1beta1.RunPhaseSucceeded), stRun.Tier, triggerSrc, finishedAt.Sub(startedAt), stRun.Steps)
	}
	if run != nil {
		r.notifyPROpened(ctx, &auto, resolved.Connectors, run, cp.RunID)
		r.reactRunSucceeded(ctx, resolved, run, classifySuccessOutcome(routeOutcome, tier1Res, payload.Output))
		if run.Status.Verification != nil && run.Status.Verification.State == faberv1beta1.VerificationStateVerified {
			r.refreshAutomationTrustStatus(ctx, &auto, pb, resolved.TrustPolicy, finishedAt)
		}
	}
	r.closeAutomationCircuitIfOpen(ctx, &auto, cp.RunID)
	r.markCompletedKey(runExecutionKey(run, cp.RunID))
	return nil
}

func (r *AutomationRunReconciler) failApprovedResume(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	stRun *store.Run,
	cp *store.Checkpoint,
	startedAt, now time.Time,
	err error,
) error {
	finishedAt := now
	if r.Now != nil {
		finishedAt = r.Now().UTC()
	}
	finishedMeta := metav1.NewTime(finishedAt)
	wasMergeBlocked := run != nil && run.Status.PRMergeRetry != nil
	if stRun != nil {
		stRun.Phase = string(faberv1beta1.RunPhaseFailed)
		stRun.Error = err.Error()
		stRun.FinishedAt = &finishedAt
		r.persistStoreRun(ctx, stRun)
	}
	if run != nil {
		run.Status.ObservedGeneration = run.Generation
		run.Status.Phase = faberv1beta1.RunPhaseFailed
		run.Status.PRMergeRetry = nil
		run.Status.FinishedAt = &finishedMeta
		run.Status.Error = truncateStatusText(err.Error())
		run.Status.Approval = buildApprovalStatus(cp)
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             "ResumeFailed",
			Message:            run.Status.Error,
		})
		if uerr := r.updateRunStatus(ctx, run); uerr != nil {
			return uerr
		}
	}
	r.publishLifecycleEvent(ctx, cp.RunID, cp.PolicyName, "run.updated", map[string]any{
		"phase": string(faberv1beta1.RunPhaseFailed),
		"error": err.Error(),
	})
	if r.Metrics != nil {
		tier := 0
		steps := 0
		triggerSrc := ""
		if stRun != nil {
			tier = stRun.Tier
			steps = stRun.Steps
			triggerSrc = stRun.TriggerSource
		}
		if run != nil {
			triggerSrc = run.Spec.TriggerSource
		}
		r.Metrics.RecordRunCompleted(cp.PolicyName, string(faberv1beta1.RunPhaseFailed), tier, triggerSrc, finishedAt.Sub(startedAt), steps)
	}
	r.reopenHalfOpenCircuit(ctx, auto, connectors, run, cp.RunID, finishedAt)
	if !wasMergeBlocked {
		r.notifyRunFailed(ctx, auto, connectors, run, cp.RunID, err.Error())
	}
	r.reactRunFailed(ctx, auto, nil, connectors, run)
	r.markCompletedKey(runExecutionKey(run, cp.RunID))
	return nil
}

func (r *AutomationRunReconciler) finalizeRejectedOrExpiredCheckpoint(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	stRun *store.Run,
	cp *store.Checkpoint,
	payload *RunCheckpoint,
	now time.Time,
) error {
	startedAt := payload.StartedAt
	if startedAt.IsZero() {
		startedAt = cp.CreatedAt
	}
	if startedAt.IsZero() {
		startedAt = now
	}
	finishedAt := now
	if cp.DecidedAt != nil && !cp.DecidedAt.IsZero() {
		finishedAt = cp.DecidedAt.UTC()
	}
	finishedMeta := metav1.NewTime(finishedAt)

	reason := "ApprovalRejected"
	eventType := store.EventRunRejected
	msg := fmt.Sprintf("approval rejected by %s", cp.DecidedBy)
	if strings.TrimSpace(cp.Comment) != "" {
		msg = fmt.Sprintf("%s: %s", msg, strings.TrimSpace(cp.Comment))
	}
	if cp.Decision == store.ApprovalDecisionExpired {
		reason = "ApprovalExpired"
		eventType = store.EventRunApprovalExpired
		msg = "approval expired without human decision"
		if strings.HasPrefix(cp.Comment, "superseded by ") {
			msg = cp.Comment
		}
	}

	if stRun == nil {
		stRun = &store.Run{
			ID:         cp.RunID,
			PolicyName: cp.PolicyName,
			RepoName:   cp.RepoName,
			StartedAt:  startedAt,
		}
		if run != nil {
			stRun.Namespace = run.Namespace
			stRun.Name = run.Name
			stRun.DedupeKey = run.Spec.DedupeKey
			stRun.TriggerSource = run.Spec.TriggerSource
		}
	}
	stRun.Phase = string(faberv1beta1.RunPhaseCancelled)
	stRun.Error = msg
	stRun.FinishedAt = &finishedAt
	hasRejectionFeedback := cp.Decision == store.ApprovalDecisionRejected && strings.TrimSpace(cp.Comment) != ""
	if hasRejectionFeedback {
		stRun.Lesson = fmt.Sprintf("Human reviewer (%s) rejected proposed changes: %s", cp.DecidedBy, strings.TrimSpace(cp.Comment))
	}
	approvalStepPayload := marshalJSONOrEmpty(map[string]any{
		"state":     approvalStateFromDecision(cp.Decision),
		"decidedBy": cp.DecidedBy,
		"comment":   cp.Comment,
	})
	approvalStep := &store.RunStep{
		RunID:       cp.RunID,
		Kind:        store.StepKindApproval,
		Name:        "approval_" + string(cp.Decision),
		PayloadJSON: approvalStepPayload,
	}
	stepEvent := store.RunEvent{
		RunID:       cp.RunID,
		PolicyName:  cp.PolicyName,
		Type:        "run.step",
		PayloadJSON: approvalStepPayload,
	}
	lifecycleEvent := store.RunEvent{
		RunID:      cp.RunID,
		PolicyName: cp.PolicyName,
		Type:       eventType,
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"phase":     stRun.Phase,
			"decision":  string(cp.Decision),
			"decidedBy": cp.DecidedBy,
			"comment":   cp.Comment,
		}),
	}
	transitioned := true
	if r.Store != nil {
		var err error
		transitioned, err = r.Store.FinalizeRun(ctx, stRun, approvalStep, stepEvent, lifecycleEvent)
		if err != nil {
			return fmt.Errorf("controller: persist final approval run %q: %w", cp.RunID, err)
		}
	}

	if transitioned {
		if hasRejectionFeedback {
			if cp.RepoName != "" && r.Client != nil {
				var repo faberv1beta1.Repository
				if err := r.Get(ctx, types.NamespacedName{Namespace: cp.PolicyNamespace, Name: cp.RepoName}, &repo); err == nil {
					r.recordHITLRejectionSignal(ctx, &repo, cp.PolicyName, cp.RunID, cp.DecidedBy, cp.Comment, r.logger())
				}
			}
			r.recordHITLRejectionMemory(ctx, cp.PolicyNamespace, cp.PolicyName, cp.RunID, cp.DecidedBy, cp.Comment, r.logger())
		}

		if r.Metrics != nil {
			r.Metrics.DecWaitingApprovals(cp.PolicyName)
			r.Metrics.IncApproval(cp.PolicyName, string(cp.Decision))
			r.Metrics.RecordRunCompleted(cp.PolicyName, string(faberv1beta1.RunPhaseCancelled), stRun.Tier, stRun.TriggerSource, finishedAt.Sub(startedAt), stRun.Steps)
		}
	}

	if run != nil {
		if !transitioned && r.Store != nil {
			latest, err := r.Store.GetRun(ctx, cp.RunID)
			if err != nil {
				return fmt.Errorf("controller: reload finalized approval run %q: %w", cp.RunID, err)
			}
			if !faberv1beta1.RunPhase(latest.Phase).IsTerminal() {
				return fmt.Errorf("controller: finalized approval run %q has non-terminal phase %q", cp.RunID, latest.Phase)
			}
			if !run.Status.Phase.IsTerminal() {
				if err := r.syncCRStatusFromStoreRun(ctx, run, latest, cp); err != nil {
					return err
				}
			}
			r.markCompletedKey(runExecutionKey(run, cp.RunID))
			return nil
		}
		hydrateStatusFromCheckpoint(run, payload, cp)
		if cp.Decision == store.ApprovalDecisionExpired && !strings.HasPrefix(cp.Comment, "superseded by ") {
			r.closeAbandonedUpgradePR(ctx, run, cp.RepoName, msg)
			if r.Store != nil && run.Status.PR != nil && stRun.PRState != string(run.Status.PR.State) {
				stRun.PRState = string(run.Status.PR.State)
				r.persistStoreRun(ctx, stRun)
			}
		}
		run.Status.ObservedGeneration = run.Generation
		run.Status.Phase = faberv1beta1.RunPhaseCancelled
		run.Status.FinishedAt = &finishedMeta
		run.Status.Error = truncateStatusText(msg)
		run.Status.Approval = buildApprovalStatus(cp)
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             reason,
			Message:            run.Status.Error,
		})
		if err := r.updateRunStatus(ctx, run); err != nil {
			return err
		}
	}
	r.markCompletedKey(runExecutionKey(run, cp.RunID))
	return nil
}

func (r *AutomationRunReconciler) resolveRouteExecutor(enableGitHubSink bool, logger *slog.Logger) *RouteExecutor {
	if r.RouteExecutor != nil {
		cp := *r.RouteExecutor
		if cp.CEL == nil {
			cp.CEL = r.CEL
		}
		if cp.K8sClient == nil {
			cp.K8sClient = r.Client
		}
		if cp.Store == nil {
			cp.Store = r.Store
		}
		if cp.Metrics == nil {
			cp.Metrics = r.Metrics
		}
		if cp.Audit == nil {
			cp.Audit = r.Audit
		}
		if cp.Notifier == nil && r.Notifier != nil {
			cp.Notifier = NewNotifyAdapter(r.Notifier)
		}
		if cp.PRSink == nil && enableGitHubSink {
			cp.PRSink = &ForgePRSink{
				K8sReader:    r.Client,
				ForgeFactory: r.ForgeFactory,
				Metrics:      r.Metrics,
				HTTPClient:   r.HTTPClient,
				Now:          r.Now,
				Attribution:  r.Attribution,
			}
		}
		if cp.Logger == nil {
			cp.Logger = logger
		}
		return &cp
	}

	var prSink PRSink
	if enableGitHubSink {
		prSink = &ForgePRSink{
			K8sReader:    r.Client,
			ForgeFactory: r.ForgeFactory,
			Metrics:      r.Metrics,
			HTTPClient:   r.HTTPClient,
			Now:          r.Now,
			Attribution:  r.Attribution,
		}
	}
	celEval := r.CEL
	if celEval == nil {
		if created, cerr := trigger.NewCELEvaluator(); cerr == nil {
			celEval = created
		}
	}
	return &RouteExecutor{
		K8sClient:  r.Client,
		CEL:        celEval,
		Store:      r.Store,
		Metrics:    r.Metrics,
		Audit:      r.Audit,
		Notifier:   NewNotifyAdapter(r.Notifier),
		PRSink:     prSink,
		HTTPClient: r.HTTPClient,
		Logger:     logger,
	}
}

func selectPendingRoutes(all []MatchedPlaybookRoute, recordedNames []string) []MatchedPlaybookRoute {
	if len(recordedNames) == 0 {
		return all
	}
	var out []MatchedPlaybookRoute
	for _, m := range all {
		if slices.Contains(recordedNames, m.Route.Name) {
			out = append(out, m)
		}
	}
	return out
}

func hydrateStatusFromCheckpoint(run *faberv1beta1.AutomationRun, payload *RunCheckpoint, cp *store.Checkpoint) {
	if run == nil || payload == nil {
		return
	}
	run.Status.Steps = int32(payload.Steps) // #nosec G115 -- bounded by governor maxSteps
	if !payload.StartedAt.IsZero() && run.Status.StartedAt == nil {
		t := metav1.NewTime(payload.StartedAt.UTC())
		run.Status.StartedAt = &t
	}
	if cp != nil && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = cp.RunID
	}
	if len(payload.Output) > 0 && run.Status.Output == nil {
		run.Status.Output = &apiextensionsv1.JSON{Raw: append([]byte(nil), payload.Output...)}
	}
	if payload.Evidence != nil {
		run.Status.Evidence = payload.Evidence.DeepCopy()
	}
	if payload.PR != nil && run.Status.PR == nil {
		run.Status.PR = payload.PR.DeepCopy()
	}
	if run.Status.Usage == nil && (payload.Usage.InputTokens > 0 || payload.Usage.OutputTokens > 0 || payload.Usage.CostUSD > 0) {
		run.Status.Usage = &faberv1beta1.TokenUsage{
			InputTokens:     payload.Usage.InputTokens,
			CachedTokens:    payload.Usage.CachedTokens,
			OutputTokens:    payload.Usage.OutputTokens,
			ReasoningTokens: payload.Usage.ReasoningTokens,
			CostUSD:         formatUSD(payload.Usage.CostUSD),
		}
	}
}

func (r *AutomationRunReconciler) syncPendingApprovalStatus(ctx context.Context, run *faberv1beta1.AutomationRun, cp *store.Checkpoint) {
	if run == nil || cp == nil || r.Client == nil {
		return
	}
	desiredApproval := buildApprovalStatus(cp)
	hydrated := false
	if len(cp.CheckpointBlob) > 0 {
		var payload RunCheckpoint
		if err := json.Unmarshal(cp.CheckpointBlob, &payload); err == nil {
			if run.Status.Steps == 0 && payload.Steps > 0 {
				run.Status.Steps = int32(payload.Steps) // #nosec G115 -- bounded by maxSteps
				hydrated = true
			}
			if run.Status.Usage == nil && (payload.Usage.InputTokens > 0 || payload.Usage.OutputTokens > 0 || payload.Usage.CostUSD > 0) {
				run.Status.Usage = &faberv1beta1.TokenUsage{
					InputTokens:     payload.Usage.InputTokens,
					CachedTokens:    payload.Usage.CachedTokens,
					OutputTokens:    payload.Usage.OutputTokens,
					ReasoningTokens: payload.Usage.ReasoningTokens,
					CostUSD:         formatUSD(payload.Usage.CostUSD),
				}
				hydrated = true
			}
			if run.Status.Output == nil && len(payload.Output) > 0 {
				run.Status.Output = &apiextensionsv1.JSON{Raw: append([]byte(nil), payload.Output...)}
				hydrated = true
			}
			if run.Status.Evidence == nil && payload.Evidence != nil {
				run.Status.Evidence = payload.Evidence.DeepCopy()
				hydrated = true
			}
			if run.Status.PR == nil && payload.PR != nil {
				run.Status.PR = payload.PR.DeepCopy()
				hydrated = true
			}
			if run.Status.Verification == nil && payload.Verification != nil {
				run.Status.Verification = payload.Verification.DeepCopy()
				hydrated = true
			}
			if run.Status.TrustDecision == nil && payload.TrustDecision != nil {
				run.Status.TrustDecision = payload.TrustDecision.DeepCopy()
				hydrated = true
			}
		}
	}
	if !hydrated && run.Status.Phase == faberv1beta1.RunPhaseWaitingApproval && reflect.DeepEqual(run.Status.Approval, desiredApproval) {
		return
	}
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseWaitingApproval
	run.Status.FinishedAt = nil
	run.Status.Approval = desiredApproval
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "WaitingApproval",
		Message:            fmt.Sprintf("paused awaiting human approval until %s", cp.ExpiresAt.UTC().Format(time.RFC3339)),
	})
	if err := r.updateRunStatus(ctx, run); err != nil && !apierrors.IsNotFound(err) {
		r.logger().Warn("sync pending multi-approval CR status failed",
			slog.String("run_id", cp.RunID),
			slog.Any("error", err),
		)
	}
}

func truncateApprovalField(s string, maxLen int) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[:maxLen]
}

func buildApprovalStatus(cp *store.Checkpoint) *faberv1beta1.ApprovalStatus {
	if cp == nil {
		return nil
	}
	reqApprovals := cp.RequiredApprovals
	if reqApprovals <= 0 {
		reqApprovals = 1
	}
	if reqApprovals > 5 {
		reqApprovals = 5
	}
	st := &faberv1beta1.ApprovalStatus{
		Required:          true,
		State:             approvalStateFromDecision(cp.Decision),
		DecidedBy:         cp.DecidedBy,
		Comment:           truncateStatusText(cp.Comment),
		RequiredApprovals: int32(reqApprovals), // #nosec G115 -- clamped to [1,5]
	}
	if cp.DecidedAt != nil && !cp.DecidedAt.IsZero() {
		t := metav1.NewTime(cp.DecidedAt.UTC())
		st.DecidedAt = &t
	}
	if !cp.ExpiresAt.IsZero() {
		t := metav1.NewTime(cp.ExpiresAt.UTC())
		st.ExpiresAt = &t
	}
	if len(cp.Approvals) > 0 {
		limit := min(len(cp.Approvals), 10)
		records := make([]faberv1beta1.ApprovalRecord, 0, limit)
		for _, v := range cp.Approvals[:limit] {
			actor := truncateApprovalField(v.Actor, 256)
			if actor == "" {
				continue
			}
			rec := faberv1beta1.ApprovalRecord{
				Actor:   actor,
				Comment: truncateApprovalField(v.Comment, 512),
			}
			if !v.DecidedAt.IsZero() {
				t := metav1.NewTime(v.DecidedAt.UTC())
				rec.DecidedAt = &t
			}
			records = append(records, rec)
		}
		if len(records) > 0 {
			st.Approvals = records
		}
	}
	return st
}

func approvalStateFromDecision(dec store.ApprovalDecision) faberv1beta1.ApprovalState {
	switch dec {
	case store.ApprovalDecisionApproved:
		return faberv1beta1.ApprovalStateApproved
	case store.ApprovalDecisionRejected:
		return faberv1beta1.ApprovalStateRejected
	case store.ApprovalDecisionExpired:
		return faberv1beta1.ApprovalStateExpired
	default:
		return faberv1beta1.ApprovalStatePending
	}
}

func parseApprovalDecisionAnnotation(run *faberv1beta1.AutomationRun) (store.ApprovalDecision, bool) {
	if run == nil || run.Annotations == nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationApprovalDecision])) {
	case string(store.ApprovalDecisionApproved):
		return store.ApprovalDecisionApproved, true
	case string(store.ApprovalDecisionRejected):
		return store.ApprovalDecisionRejected, true
	default:
		return "", false
	}
}

func requeueDelayUntil(target, now time.Time) time.Duration {
	delay := target.Sub(now)
	if delay <= 0 {
		return time.Millisecond
	}
	return delay
}

// ApprovalExpirySweeperConfig configures ApprovalExpirySweeper.
type ApprovalExpirySweeperConfig struct {
	Store      store.Store
	K8sClient  client.Client
	Reconciler *AutomationRunReconciler
	Metrics    *observability.Metrics
	Audit      *observability.AuditLogger
	Interval   time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// ApprovalExpirySweeper periodically expires overdue WaitingApproval checkpoints
// and finalizes their AutomationRun CR, store record, Layer 3 lesson and metrics.
type ApprovalExpirySweeper struct {
	store                 store.Store
	k8sClient             client.Client
	reconciler            *AutomationRunReconciler
	metrics               *observability.Metrics
	audit                 *observability.AuditLogger
	interval              time.Duration
	finalizationBatchSize int
	now                   func() time.Time
	logger                *slog.Logger

	sweepMu sync.Mutex
}

// NewApprovalExpirySweeper constructs a manager.Runnable expiry sweeper.
func NewApprovalExpirySweeper(cfg ApprovalExpirySweeperConfig) (*ApprovalExpirySweeper, error) {
	if cfg.Store == nil {
		return nil, errors.New("controller: store is required for ApprovalExpirySweeper")
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultApprovalSweepInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &ApprovalExpirySweeper{
		store:      cfg.Store,
		k8sClient:  cfg.K8sClient,
		reconciler: cfg.Reconciler,
		metrics:    cfg.Metrics,
		audit:      cfg.Audit,
		interval:   interval,
		now:        nowFn,
		logger:     logger,
	}, nil
}

// Start syncs the waiting approvals gauge on startup and sweeps expired
// checkpoints on a periodic tick until ctx is cancelled.
func (s *ApprovalExpirySweeper) Start(ctx context.Context) error {
	s.syncWaitingGauge(ctx)
	if _, err := s.SweepOnce(ctx); err != nil && ctx.Err() == nil {
		s.logger.Warn("initial approval expiry sweep failed", slog.Any("error", err))
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := s.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				s.logger.Warn("approval expiry sweep failed", slog.Any("error", err))
			}
		}
	}
}

// SweepOnce finalizes overdue approvals and returns the number of newly expired checkpoints.
func (s *ApprovalExpirySweeper) SweepOnce(ctx context.Context) (int, error) {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()

	now := s.now().UTC()
	expired, err := s.store.ExpirePendingCheckpoints(ctx, now)
	if err != nil {
		return 0, err
	}
	rec := s.reconciler
	if rec == nil {
		rec = &AutomationRunReconciler{
			Client:  s.k8sClient,
			Store:   s.store,
			Metrics: s.metrics,
			Logger:  s.logger,
			Now:     s.now,
		}
	}

	auditLog := s.audit
	if auditLog == nil {
		auditLog = rec.Audit
	}
	// Only the pending-to-expired transition emits a decision audit event.
	for i := range expired {
		cp := &expired[i]
		auditLog.Record(observability.AuditEvent{
			EventType: observability.AuditEventApprovalDecided,
			Namespace: cp.PolicyNamespace,
			Policy:    cp.PolicyName,
			RunID:     cp.RunID,
			Actor:     cp.DecidedBy,
			Outcome:   string(cp.Decision),
			Reason:    cp.Comment,
		})
	}

	batchSize := s.finalizationBatchSize
	if batchSize <= 0 {
		batchSize = approvalFinalizationBatchSize
	}
	var cursor *store.ExpiredCheckpointCursor
	for {
		if ctx.Err() != nil {
			return len(expired), ctx.Err()
		}
		toFinalize, err := s.store.ListExpiredCheckpointsForFinalization(ctx, cursor, batchSize)
		if err != nil {
			return len(expired), err
		}
		if len(toFinalize) == 0 {
			break
		}
		for i := range toFinalize {
			cp := &toFinalize[i]
			var cr *faberv1beta1.AutomationRun
			if s.k8sClient != nil {
				stRun, getErr := s.store.GetRun(ctx, cp.RunID)
				if getErr != nil {
					s.logger.Warn("fetch store run during expiry sweep failed", slog.String("run_id", cp.RunID), slog.Any("error", getErr))
					continue
				}
				if stRun.Namespace != "" && stRun.Name != "" {
					var fetched faberv1beta1.AutomationRun
					if k8sErr := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: stRun.Namespace, Name: stRun.Name}, &fetched); k8sErr == nil {
						cr = &fetched
					} else if !apierrors.IsNotFound(k8sErr) {
						s.logger.Warn("fetch AutomationRun CR during expiry sweep failed",
							slog.String("run_id", cp.RunID),
							slog.Any("error", k8sErr),
						)
						continue
					}
				}
			}
			if finErr := rec.FinalizeExpiredCheckpoint(ctx, cr, cp, now); finErr != nil {
				s.logger.Warn("finalize expired approval checkpoint failed",
					slog.String("run_id", cp.RunID),
					slog.Any("error", finErr),
				)
			}
		}
		if len(toFinalize) < batchSize {
			break
		}
		last := toFinalize[len(toFinalize)-1]
		cursor = &store.ExpiredCheckpointCursor{
			ExpiresAt: last.ExpiresAt,
			RunID:     last.RunID,
		}
	}
	return len(expired), nil
}

func (s *ApprovalExpirySweeper) syncWaitingGauge(ctx context.Context) {
	if s.metrics == nil {
		return
	}
	pending, err := s.store.ListPendingApprovals(ctx, "")
	if err != nil {
		s.logger.Warn("sync waiting approvals gauge failed", slog.Any("error", err))
		return
	}
	counts := make(map[string]int)
	for _, cp := range pending {
		counts[cp.PolicyName]++
	}
	for pol, count := range counts {
		s.metrics.SetWaitingApprovals(pol, float64(count))
	}
}
