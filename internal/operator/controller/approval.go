package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	gitopspolicy "github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

// DefaultApprovalSweepInterval is the default period between background
// approval expiry sweeps.
const DefaultApprovalSweepInterval = time.Minute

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
	Output               json.RawMessage           `json:"output,omitempty"`
	Diff                 *sandbox.DiffResult       `json:"diff,omitempty"`
	Validation           *sandbox.ValidationResult `json:"validation,omitempty"`
	DiffArtifactID       string                    `json:"diffArtifactId,omitempty"`
	ValidationArtifactID string                    `json:"validationArtifactId,omitempty"`
	VerifierSummary      string                    `json:"verifierSummary,omitempty"`
	VerifierModel        string                    `json:"verifierModel,omitempty"`
	MatchedRouteNames    []string                  `json:"matchedRouteNames,omitempty"`
	SuggestedRule        string                    `json:"suggestedRule,omitempty"`
	Lesson               string                    `json:"lesson,omitempty"`
	RootCause            string                    `json:"rootCause,omitempty"`
	TargetPath           string                    `json:"targetPath,omitempty"`
	Tier                 int                       `json:"tier"`
	Steps                int                       `json:"steps"`
	Usage                CheckpointUsage           `json:"usage"`
	StartedAt            time.Time                 `json:"startedAt"`
	SandboxClaimName     string                    `json:"sandboxClaimName,omitempty"`
	ModelPrimary         string                    `json:"modelPrimary,omitempty"`
	TriggeredBy          string                    `json:"triggeredBy,omitempty"`
}

const annotationApprovedByLegacy = "faberops.dev/approved-by"

func (r *RemediationRunReconciler) resolvePolicyOwnerACL(
	ctx context.Context,
	namespace, policyName string,
	matchedRoutes []faberv1alpha1.RouteRule,
) faberv1alpha1.ResolvedOwnerACL {
	if r.Client == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(policyName) == "" {
		return faberv1alpha1.ResolvedOwnerACL{MinApprovals: 1}
	}
	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: policyName}, &rawPolicy); err != nil {
		return faberv1alpha1.ResolvedOwnerACL{MinApprovals: 1}
	}
	expanded, tmpl, err := presets.ResolvePolicy(ctx, r.Client, &rawPolicy)
	if err != nil {
		return faberv1alpha1.ResolveOwnerACL(&rawPolicy, nil, nil)
	}
	actionProfiles, _, apErr := resolvePolicyActionProfiles(ctx, r.Client, tmpl, expanded, nil)
	if apErr != nil {
		actionProfiles = nil
	}
	for i := range matchedRoutes {
		if matchedRoutes[i].ActionProfileRef != nil {
			if routeProfiles, _, rErr := resolvePolicyActionProfiles(ctx, r.Client, tmpl, expanded, &matchedRoutes[i]); rErr == nil {
				actionProfiles = append(actionProfiles, routeProfiles...)
			}
		}
	}
	return ResolveEffectiveOwnerACL(expanded, tmpl, actionProfiles)
}

func (r *RemediationRunReconciler) resolveCheckpointRunID(ctx context.Context, run *faberv1alpha1.RemediationRun, preRunID string) (string, bool) {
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

func (r *RemediationRunReconciler) pauseForApproval(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	storeRun *store.Run,
	runID string,
	output []byte,
	tier1Res *Tier1ExecutionResult,
	matchedRoutes []faberv1alpha1.RouteRule,
	startedAt time.Time,
	nextSeq func() int,
) (ctrl.Result, error) {
	if r.Store == nil {
		return ctrl.Result{}, r.failRun(ctx, run, policy, runID, startedAt, errors.New("store is required for routes with requireApproval"))
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	approvalTimeout := faberv1alpha1.DefaultApprovalTimeout
	if policy.Spec.Policy.ApprovalTimeout != nil && policy.Spec.Policy.ApprovalTimeout.Duration > 0 {
		approvalTimeout = policy.Spec.Policy.ApprovalTimeout.Duration
	}
	expiresAt := now.Add(approvalTimeout)

	matchedNames := make([]string, 0, len(matchedRoutes))
	for _, route := range matchedRoutes {
		matchedNames = append(matchedNames, route.Name)
	}

	payload := RunCheckpoint{
		Output:            append([]byte(nil), output...),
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
		StartedAt:        startedAt,
		SandboxClaimName: run.Status.SandboxClaimName,
		ModelPrimary:     storeRun.ModelPrimary,
		TriggeredBy:      strings.TrimSpace(run.Spec.Actor),
	}
	if tier1Res != nil {
		payload.Diff = tier1Res.Diff
		payload.Validation = tier1Res.Validation
		payload.DiffArtifactID = tier1Res.DiffArtifactID
		payload.ValidationArtifactID = tier1Res.ValidationArtifactID
		payload.VerifierSummary = tier1Res.VerifierSummary
		payload.VerifierModel = tier1Res.VerifierModel
	}

	blob, err := json.Marshal(payload)
	if err != nil {
		return ctrl.Result{}, r.failRun(ctx, run, policy, runID, startedAt, fmt.Errorf("marshal approval checkpoint: %w", err))
	}

	repoName := ""
	if repo != nil {
		repoName = repo.Name
	}
	acl := r.resolvePolicyOwnerACL(ctx, policy.Namespace, policy.Name, matchedRoutes)
	requiredApprovals := int(acl.MinApprovals)
	if requiredApprovals <= 0 {
		requiredApprovals = 1
	}
	cp := &store.Checkpoint{
		RunID:             runID,
		PolicyNamespace:   policy.Namespace,
		PolicyName:        policy.Name,
		RepoName:          repoName,
		CheckpointBlob:    blob,
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: requiredApprovals,
		ExpiresAt:         expiresAt,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := r.Store.SaveCheckpoint(ctx, cp); err != nil {
		return ctrl.Result{}, r.failRun(ctx, run, policy, runID, startedAt, fmt.Errorf("save approval checkpoint: %w", err))
	}

	seq := 0
	if nextSeq != nil {
		seq = nextSeq()
	}
	appendStepAndPublish(ctx, r.Store, r.logger(), policy.Name, &store.RunStep{
		RunID: runID,
		Seq:   seq,
		Kind:  store.StepKindApproval,
		Name:  "approval_requested",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"state":         faberv1alpha1.ApprovalStatePending,
			"expiresAt":     expiresAt.Format(time.RFC3339),
			"matchedRoutes": matchedNames,
		}),
	})

	expiresMeta := metav1.NewTime(expiresAt)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseWaitingApproval
	run.Status.FinishedAt = nil
	run.Status.Approval = &faberv1alpha1.ApprovalStatus{
		Required:          true,
		State:             faberv1alpha1.ApprovalStatePending,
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
	if err := r.updateRunStatus(ctx, run); err != nil {
		return ctrl.Result{}, err
	}

	storeRun.Phase = string(faberv1alpha1.RunPhaseWaitingApproval)
	storeRun.FinishedAt = nil
	r.persistStoreRun(ctx, storeRun)

	r.publishLifecycleEvent(ctx, runID, policy.Name, store.EventRunWaitingApproval, map[string]any{
		"phase":         storeRun.Phase,
		"expiresAt":     expiresAt.Format(time.RFC3339),
		"matchedRoutes": matchedNames,
	})
	if r.Metrics != nil {
		r.Metrics.IncWaitingApprovals(policy.Name)
	}
	r.logger().Info("remediation run paused for approval",
		slog.String("run_id", runID),
		slog.String("policy", policy.Name),
		slog.String("run", run.Name),
		slog.Time("expires_at", expiresAt),
		slog.Any("matched_routes", matchedNames),
	)
	r.notifyWaitingApproval(ctx, policy, run, runID, tier1Res, matchedNames, storeRun, expiresAt)
	r.Audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventApprovalRequested,
		Namespace: run.Namespace,
		Policy:    policy.Name,
		RunID:     runID,
		Outcome:   "pending",
		CostUSD:   storeRun.CostUSD,
		Details: map[string]any{
			"expiresAt":     expiresAt.Format(time.RFC3339),
			"matchedRoutes": matchedNames,
		},
	})

	return ctrl.Result{RequeueAfter: requeueDelayUntil(expiresAt, now)}, nil
}

func (r *RemediationRunReconciler) reconcileWaitingApproval(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	runID, execKey string,
	now time.Time,
) (ctrl.Result, error) {
	if !r.tryClaimExecution(execKey) {
		return ctrl.Result{}, nil
	}
	defer r.releaseExecution(execKey)

	if r.isAlreadyTerminalInStore(ctx, run, runID) {
		r.markCompletedKey(execKey)
		return ctrl.Result{}, nil
	}

	if r.Store == nil || runID == "" {
		return ctrl.Result{}, r.failRun(ctx, run, nil, runID, now, errors.New("approval checkpoint unavailable: store or run id missing"))
	}

	cp, err := r.Store.GetCheckpoint(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		return ctrl.Result{}, r.failRun(ctx, run, nil, runID, now, errors.New("approval checkpoint not found"))
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("controller: load approval checkpoint %q: %w", runID, err)
	}

	if r.isCancellationRequested(run, runID) && cp.Decision == store.ApprovalDecisionPending {
		decided, decErr := r.Store.DecideCheckpoint(ctx, runID, store.ApprovalDecisionRejected, "cancel", "remediation run cancelled", now)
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
			return ctrl.Result{}, r.cancelRun(ctx, run, cp.PolicyName, runID, startedAt, now, int(run.Status.Steps), int(run.Status.Tier), nil)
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
			rawActor := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationApprovalActor])
			if rawActor == "" {
				rawActor = strings.TrimSpace(run.Annotations[annotationApprovedByLegacy])
			}
			actor := rawActor
			if actor == "" {
				actor = "annotation"
			}
			comment := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationApprovalComment])

			acl := r.resolvePolicyOwnerACL(ctx, cp.PolicyNamespace, cp.PolicyName, nil)
			actionName := "approve"
			if annDec == store.ApprovalDecisionRejected {
				actionName = "reject"
			}
			if acl.HasSubjects() && (rawActor == "" || !acl.Allows(rawActor, nil)) {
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
				r.logger().Warn("CRD annotation approval denied by OwnerACL",
					slog.String("run_id", runID),
					slog.String("actor", actor),
					slog.String("action", actionName),
				)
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
					r.logger().Warn("CRD annotation approval denied: distinct approver required",
						slog.String("run_id", runID),
						slog.String("actor", actor),
					)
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
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// FinalizeExpiredCheckpoint finalizes a checkpoint that has already been
// transitioned to ApprovalDecisionExpired by ApprovalExpirySweeper.
func (r *RemediationRunReconciler) FinalizeExpiredCheckpoint(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	cp *store.Checkpoint,
	now time.Time,
) error {
	if cp == nil {
		return nil
	}
	execKey := runExecutionKey(run, cp.RunID)
	if !r.tryClaimExecution(execKey) {
		return nil
	}
	defer r.releaseExecution(execKey)

	if run != nil && r.isAlreadyTerminalInStore(ctx, run, cp.RunID) {
		r.markCompletedKey(execKey)
		return nil
	}
	return r.finalizeDecidedCheckpoint(ctx, run, cp, now)
}

func (r *RemediationRunReconciler) finalizeDecidedCheckpoint(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	cp *store.Checkpoint,
	now time.Time,
) error {
	logger := r.logger()

	var payload RunCheckpoint
	if len(cp.CheckpointBlob) > 0 {
		if err := json.Unmarshal(cp.CheckpointBlob, &payload); err != nil {
			if run != nil {
				return r.failRun(ctx, run, nil, cp.RunID, now, fmt.Errorf("decode approval checkpoint: %w", err))
			}
			return fmt.Errorf("controller: decode approval checkpoint %q: %w", cp.RunID, err)
		}
	}

	storeRun, err := r.Store.GetRun(ctx, cp.RunID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("controller: load store run %q for approval finalization: %w", cp.RunID, err)
		}
		storeRun = &store.Run{
			ID:              cp.RunID,
			Namespace:       cp.PolicyNamespace,
			PolicyName:      cp.PolicyName,
			RepoName:        cp.RepoName,
			Phase:           string(faberv1alpha1.RunPhaseWaitingApproval),
			Tier:            payload.Tier,
			Steps:           payload.Steps,
			OutputJSON:      string(payload.Output),
			ModelPrimary:    payload.ModelPrimary,
			ModelVerifier:   payload.VerifierModel,
			InputTokens:     payload.Usage.InputTokens,
			CachedTokens:    payload.Usage.CachedTokens,
			OutputTokens:    payload.Usage.OutputTokens,
			ReasoningTokens: payload.Usage.ReasoningTokens,
			CostUSD:         payload.Usage.CostUSD,
			SuggestedRule:   payload.SuggestedRule,
			Lesson:          payload.Lesson,
			RootCause:       payload.RootCause,
			TargetPath:      payload.TargetPath,
			StartedAt:       payload.StartedAt,
		}
		if run != nil {
			storeRun.Namespace = run.Namespace
			storeRun.Name = run.Name
			storeRun.DedupeKey = run.Spec.DedupeKey
			storeRun.TriggerSource = run.Spec.TriggerSource
			storeRun.DryRun = run.Spec.DryRun
		}
	}

	if faberv1alpha1.RunPhase(storeRun.Phase).IsTerminal() {
		if run != nil && !run.Status.Phase.IsTerminal() {
			if err := r.syncCRStatusFromStoreRun(ctx, run, storeRun, cp); err != nil {
				return err
			}
		}
		return nil
	}

	startedAt := payload.StartedAt
	if startedAt.IsZero() {
		startedAt = storeRun.StartedAt
	}
	if startedAt.IsZero() {
		startedAt = now
	}

	if run != nil {
		hydrateStatusFromCheckpoint(run, &payload, cp)
	}

	switch cp.Decision {
	case store.ApprovalDecisionApproved:
		return r.resumeApprovedCheckpoint(ctx, run, storeRun, cp, &payload, startedAt, now, logger)
	case store.ApprovalDecisionRejected, store.ApprovalDecisionExpired:
		return r.finalizeRejectedOrExpiredCheckpoint(ctx, run, storeRun, cp, &payload, startedAt, now, logger)
	default:
		return nil
	}
}

func (r *RemediationRunReconciler) resumeApprovedCheckpoint(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	storeRun *store.Run,
	cp *store.Checkpoint,
	payload *RunCheckpoint,
	startedAt, now time.Time,
	logger *slog.Logger,
) error {
	if run == nil {
		return fmt.Errorf("controller: RemediationRun CR is required to resume approved checkpoint %q", cp.RunID)
	}

	logger.Info("resuming approved remediation run",
		slog.String("run_id", cp.RunID),
		slog.String("policy", cp.PolicyName),
		slog.String("run", run.Name),
		slog.String("decided_by", cp.DecidedBy),
	)

	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.PolicyRef.Name}, &rawPolicy); err != nil {
		return r.failApprovedResume(ctx, run, storeRun, cp, startedAt, now, fmt.Errorf("load MaintenancePolicy %q on resume: %w", run.Spec.PolicyRef.Name, err))
	}
	expandedPolicy, expandedTmpl, err := presets.ResolvePolicy(ctx, r.Client, &rawPolicy)
	if err != nil {
		return r.failApprovedResume(ctx, run, storeRun, cp, startedAt, now, fmt.Errorf("resolve MaintenancePolicy %q on resume: %w", rawPolicy.Name, err))
	}
	policy := *expandedPolicy

	var repo *faberv1alpha1.GitOpsRepository
	if repoName := strings.TrimSpace(policy.Spec.RepositoryRef.Name); repoName != "" {
		var loaded faberv1alpha1.GitOpsRepository
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: repoName}, &loaded); err != nil {
			return r.failApprovedResume(ctx, run, storeRun, cp, startedAt, now, fmt.Errorf("load GitOpsRepository %q on resume: %w", repoName, err))
		}
		repo = &loaded
	}
	if resolvedNotifs, nerr := resolvePolicyNotifications(ctx, r.Client, repo, expandedTmpl, &rawPolicy); nerr == nil {
		policy.Spec.Notifications = resolvedNotifs.Targets
	}

	// Re-check Global Kill Switch before executing any approved mutating action.
	if paused, pauseMsg, pauseErr := r.checkSystemPaused(ctx); pauseErr != nil {
		return r.failApprovedResume(ctx, run, storeRun, cp, startedAt, now, pauseErr)
	} else if paused {
		if r.Metrics != nil {
			r.Metrics.DecWaitingApprovals(policy.Name)
		}
		run.Status.Approval = buildApprovalStatus(cp)
		return r.skipRun(ctx, run, &policy, cp.RunID, now, reasonSystemPaused, pauseMsg)
	}

	appendStepAndPublish(ctx, r.Store, logger, policy.Name, &store.RunStep{
		RunID: cp.RunID,
		Kind:  store.StepKindApproval,
		Name:  "approval_approved",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"decision":  string(cp.Decision),
			"state":     faberv1alpha1.ApprovalStateApproved,
			"decidedBy": cp.DecidedBy,
			"comment":   cp.Comment,
		}),
	})

	tier1Res := &Tier1ExecutionResult{
		Diff:                 payload.Diff,
		Validation:           payload.Validation,
		DiffArtifactID:       payload.DiffArtifactID,
		ValidationArtifactID: payload.ValidationArtifactID,
		VerifierSummary:      payload.VerifierSummary,
		VerifierModel:        payload.VerifierModel,
	}

	// Defense-in-depth: re-evaluate hard diff policy gates on the stored diff
	// before performing any GitHub write.
	if tier1Res.HasChanges() {
		diffEval := r.DiffEvaluator
		if diffEval == nil {
			diffEval = gitopspolicy.NewEvaluator(r.Metrics)
		}
		gateStart := time.Now()
		evalRes := diffEval.Evaluate(gitopspolicy.EvalRequest{
			PolicyName: policy.Name,
			Repository: repo,
			Policy:     &policy,
			Diff:       tier1Res.Diff,
			Validation: tier1Res.Validation,
		})
		appendStepAndPublish(ctx, r.Store, logger, policy.Name, &store.RunStep{
			RunID: cp.RunID,
			Kind:  store.StepKindDiffGate,
			Name:  "diff_policy_gate_resume",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"allowed":              evalRes.Allowed,
				"changedFiles":         evalRes.ChangedFiles,
				"changedLines":         evalRes.ChangedLines,
				"violations":           evalRes.Violations,
				"diffArtifactId":       tier1Res.DiffArtifactID,
				"validationArtifactId": tier1Res.ValidationArtifactID,
				"reEvaluatedOnResume":  true,
			}),
			RawBlobID:  tier1Res.DiffArtifactID,
			DurationMs: time.Since(gateStart).Milliseconds(),
		})
		gateOutcome := "allowed"
		gateReason := ""
		if !evalRes.Allowed {
			gateOutcome = "denied"
			if len(evalRes.Violations) > 0 {
				gateReason = string(evalRes.Violations[0].Reason)
			}
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventDiffGateEvaluated,
			Namespace: run.Namespace,
			Policy:    policy.Name,
			RunID:     cp.RunID,
			Actor:     cp.DecidedBy,
			Outcome:   gateOutcome,
			Reason:    gateReason,
			CostUSD:   storeRun.CostUSD,
			Details: map[string]any{
				"changedFiles":        evalRes.ChangedFiles,
				"changedLines":        evalRes.ChangedLines,
				"violations":          len(evalRes.Violations),
				"reEvaluatedOnResume": true,
			},
		})
		if !evalRes.Allowed {
			return r.failApprovedResume(ctx, run, storeRun, cp, startedAt, now, evalRes.Err())
		}
	}

	tier1Cfg := resolveTier1Config(repo, &policy)
	routeExec := r.resolveRouteExecutor(tier1Cfg.enabled || payload.Tier == 1, logger)
	pendingRules, err := selectPendingRoutes(r.CEL, &policy, payload.Output, payload.MatchedRouteNames)
	if err != nil {
		return r.failApprovedResume(ctx, run, storeRun, cp, startedAt, now, err)
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	effectiveCfg := &EffectivePolicyConfig{
		Policy:   &policy,
		Template: expandedTmpl,
	}
	if actionProfiles, resolvedAction, apErr := resolvePolicyActionProfiles(ctx, r.Client, expandedTmpl, &policy, nil); apErr == nil {
		effectiveCfg.ActionProfiles = actionProfiles
		effectiveCfg.ActionProfile = resolvedAction
	}
	effectiveCfg.Routes = pendingRules
	effectiveCfg.Automation = AdaptV1Alpha1ToEffectiveAutomation(effectiveCfg, repo)

	routeErr := r.executeMatchedRoutes(ctx, routeDispatchOptions{
		Effective:        effectiveCfg,
		Repo:             repo,
		Policy:           &policy,
		Run:              run,
		RunID:            cp.RunID,
		Output:           payload.Output,
		Tier1:            tier1Res,
		MatchedRoutes:    pendingRules,
		RouteExec:        routeExec,
		HumanApproved:    true,
		VerifierRan:      strings.TrimSpace(payload.VerifierModel) != "",
		VerifierApproved: strings.TrimSpace(payload.VerifierModel) != "",
		VerifierReason:   payload.VerifierSummary,
		Logger:           logger,
	})
	finishedAt := nowFn().UTC()
	finishedMeta := metav1.NewTime(finishedAt)
	run.Status.FinishedAt = &finishedMeta
	run.Status.Approval = buildApprovalStatus(cp)

	if routeErr != nil {
		run.Status.Phase = faberv1alpha1.RunPhaseFailed
		run.Status.Error = truncateStatusText(routeErr.Error())
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             "RouteFailed",
			Message:            run.Status.Error,
		})
		storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
		storeRun.Error = routeErr.Error()
	} else {
		run.Status.Phase = faberv1alpha1.RunPhaseSucceeded
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: run.Generation,
			Reason:             "Succeeded",
			Message:            "remediation run approved and completed",
		})
		storeRun.Phase = string(faberv1alpha1.RunPhaseSucceeded)
		storeRun.Error = ""
	}

	if run.Status.PR != nil {
		storeRun.PRURL = run.Status.PR.URL
		storeRun.PRNumber = int(run.Status.PR.Number)
		storeRun.PRBranch = run.Status.PR.Branch
		storeRun.PRCommitSHA = run.Status.PR.CommitSHA
		storeRun.PRVerified = run.Status.PR.Verified
		storeRun.PRState = string(run.Status.PR.State)
	}
	storeRun.FinishedAt = &finishedAt

	// Persist terminal store state BEFORE updating Kubernetes CR status so a
	// transient API status update error never re-executes external routes on retry.
	r.persistStoreRun(ctx, storeRun)
	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}

	r.publishLifecycleEvent(ctx, cp.RunID, policy.Name, store.EventRunApproved, map[string]any{
		"phase":     storeRun.Phase,
		"decidedBy": cp.DecidedBy,
		"comment":   cp.Comment,
	})
	if routeErr != nil {
		r.publishLifecycleEvent(ctx, cp.RunID, policy.Name, "run.failed", map[string]any{
			"phase": storeRun.Phase,
			"error": storeRun.Error,
		})
	} else {
		r.publishLifecycleEvent(ctx, cp.RunID, policy.Name, "run.completed", map[string]any{
			"phase":   storeRun.Phase,
			"steps":   storeRun.Steps,
			"costUsd": storeRun.CostUSD,
		})
	}

	if r.Metrics != nil {
		r.Metrics.IncApproval(policy.Name, string(store.ApprovalDecisionApproved))
		r.Metrics.DecWaitingApprovals(policy.Name)
		dur := finishedAt.Sub(startedAt)
		if dur < 0 {
			dur = 0
		}
		r.Metrics.RecordRunCompleted(policy.Name, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, dur, int(run.Status.Steps))
	}
	switch run.Status.Phase {
	case faberv1alpha1.RunPhaseSucceeded:
		r.closePolicyCircuitIfOpen(ctx, &policy, cp.RunID)
		r.notifyPROpened(ctx, &policy, run, cp.RunID)
	case faberv1alpha1.RunPhaseFailed:
		r.notifyRunFailed(ctx, &policy, run, cp.RunID, storeRun.Error)
	}
	logger.Info("approved remediation run finalized",
		slog.String("run_id", cp.RunID),
		slog.String("policy", policy.Name),
		slog.String("run", run.Name),
		slog.String("phase", string(run.Status.Phase)),
		slog.String("decided_by", cp.DecidedBy),
	)
	return nil
}

func (r *RemediationRunReconciler) failApprovedResume(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	storeRun *store.Run,
	cp *store.Checkpoint,
	startedAt, now time.Time,
	cause error,
) error {
	finishedMeta := metav1.NewTime(now)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseFailed
	run.Status.Approval = buildApprovalStatus(cp)
	run.Status.Error = truncateStatusText(cause.Error())
	run.Status.FinishedAt = &finishedMeta
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "PolicyDenied",
		Message:            run.Status.Error,
	})
	storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
	storeRun.Error = cause.Error()
	storeRun.FinishedAt = &now
	r.persistStoreRun(ctx, storeRun)

	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}

	r.publishLifecycleEvent(ctx, cp.RunID, cp.PolicyName, store.EventRunApproved, map[string]any{
		"phase":     storeRun.Phase,
		"decidedBy": cp.DecidedBy,
		"comment":   cp.Comment,
	})
	r.publishLifecycleEvent(ctx, cp.RunID, cp.PolicyName, "run.failed", map[string]any{
		"phase": storeRun.Phase,
		"error": storeRun.Error,
	})
	if r.Metrics != nil {
		r.Metrics.IncApproval(cp.PolicyName, string(store.ApprovalDecisionApproved))
		r.Metrics.DecWaitingApprovals(cp.PolicyName)
		dur := now.Sub(startedAt)
		if dur < 0 {
			dur = 0
		}
		r.Metrics.RecordRunCompleted(cp.PolicyName, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, dur, int(run.Status.Steps))
	}
	r.logger().Info("approved remediation run failed",
		slog.String("run_id", cp.RunID),
		slog.String("policy", cp.PolicyName),
		slog.String("decided_by", cp.DecidedBy),
		slog.Any("error", cause),
	)
	return nil
}

func (r *RemediationRunReconciler) finalizeRejectedOrExpiredCheckpoint(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	storeRun *store.Run,
	cp *store.Checkpoint,
	payload *RunCheckpoint,
	startedAt, now time.Time,
	logger *slog.Logger,
) error {
	var (
		stepName  string
		eventType string
		reason    string
		lesson    string
		state     faberv1alpha1.ApprovalState
	)
	if cp.Decision == store.ApprovalDecisionRejected {
		stepName = "approval_rejected"
		eventType = store.EventRunRejected
		reason = "ApprovalRejected"
		state = faberv1alpha1.ApprovalStateRejected
		if trimmed := strings.TrimSpace(cp.Comment); trimmed != "" {
			lesson = fmt.Sprintf("Human rejected proposed change: %s", trimmed)
		} else {
			lesson = "Human rejected proposed change"
		}
	} else {
		stepName = "approval_expired"
		eventType = store.EventRunApprovalExpired
		reason = "ApprovalExpired"
		state = faberv1alpha1.ApprovalStateExpired
		lesson = "Approval timed out without human decision"
	}

	appendStepAndPublish(ctx, r.Store, logger, cp.PolicyName, &store.RunStep{
		RunID: cp.RunID,
		Kind:  store.StepKindApproval,
		Name:  stepName,
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"decision":  string(cp.Decision),
			"state":     state,
			"decidedBy": cp.DecidedBy,
			"comment":   cp.Comment,
			"lesson":    lesson,
		}),
	})

	finishedAt := now
	finishedMeta := metav1.NewTime(finishedAt)
	storeRun.Phase = string(faberv1alpha1.RunPhaseCancelled)
	storeRun.Error = lesson
	storeRun.Lesson = lesson
	storeRun.FinishedAt = &finishedAt
	r.persistStoreRun(ctx, storeRun)

	if run != nil {
		run.Status.ObservedGeneration = run.Generation
		run.Status.Phase = faberv1alpha1.RunPhaseCancelled
		run.Status.Approval = buildApprovalStatus(cp)
		run.Status.Error = truncateStatusText(lesson)
		run.Status.FinishedAt = &finishedMeta
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             reason,
			Message:            run.Status.Error,
		})
		if err := r.updateRunStatus(ctx, run); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	storeRun.Phase = string(faberv1alpha1.RunPhaseCancelled)
	storeRun.Lesson = lesson
	storeRun.Error = lesson
	storeRun.FinishedAt = &finishedAt
	r.persistStoreRun(ctx, storeRun)

	r.publishLifecycleEvent(ctx, cp.RunID, cp.PolicyName, eventType, map[string]any{
		"phase":     storeRun.Phase,
		"state":     state,
		"decidedBy": cp.DecidedBy,
		"comment":   cp.Comment,
		"lesson":    lesson,
	})
	r.publishLifecycleEvent(ctx, cp.RunID, cp.PolicyName, "run.cancelled", map[string]any{
		"phase":  storeRun.Phase,
		"reason": lesson,
	})

	if r.Metrics != nil {
		r.Metrics.IncApproval(cp.PolicyName, string(cp.Decision))
		r.Metrics.DecWaitingApprovals(cp.PolicyName)
		dur := finishedAt.Sub(startedAt)
		if dur < 0 {
			dur = 0
		}
		tier := payload.Tier
		steps := payload.Steps
		triggerSource := storeRun.TriggerSource
		if run != nil {
			tier = int(run.Status.Tier)
			steps = int(run.Status.Steps)
			if run.Spec.TriggerSource != "" {
				triggerSource = run.Spec.TriggerSource
			}
		}
		r.Metrics.RecordRunCompleted(cp.PolicyName, string(faberv1alpha1.RunPhaseCancelled), tier, triggerSource, dur, steps)
	}
	if cp.Decision == store.ApprovalDecisionRejected {
		r.recordHITLRejectionSignal(ctx, storeRun, cp, logger)
		logger.Info("remediation run approval rejected",
			slog.String("run_id", cp.RunID),
			slog.String("policy", cp.PolicyName),
			slog.String("decided_by", cp.DecidedBy),
			slog.String("comment", cp.Comment),
		)
	} else {
		logger.Info("remediation run approval expired",
			slog.String("run_id", cp.RunID),
			slog.String("policy", cp.PolicyName),
			slog.Time("expires_at", cp.ExpiresAt),
		)
	}
	return nil
}

func (r *RemediationRunReconciler) resolveRouteExecutor(enableGitHubSink bool, logger *slog.Logger) *RouteExecutor {
	routeExec := r.RouteExecutor
	if routeExec == nil {
		routeExec = &RouteExecutor{
			K8sClient:  r.Client,
			CEL:        r.CEL,
			Store:      r.Store,
			Metrics:    r.Metrics,
			Audit:      r.Audit,
			Notifier:   NewNotifyAdapter(r.Notifier),
			HTTPClient: r.HTTPClient,
			Logger:     logger,
		}
		if enableGitHubSink {
			routeExec.PRSink = &ForgePRSink{
				K8sReader:     r.Client,
				ForgeFactory:  r.ForgeFactory,
				ClientFactory: r.GitHubClientFactory,
				Metrics:       r.Metrics,
				HTTPClient:    r.HTTPClient,
				Now:           r.Now,
				Attribution:   r.Attribution,
			}
		}
		return routeExec
	}
	needsCopy := (routeExec.PRSink == nil && enableGitHubSink) || (routeExec.Notifier == nil && r.Notifier != nil) || (routeExec.Audit == nil && r.Audit != nil)
	if needsCopy {
		cp := *routeExec
		if cp.Audit == nil && r.Audit != nil {
			cp.Audit = r.Audit
		}
		if cp.Notifier == nil && r.Notifier != nil {
			cp.Notifier = NewNotifyAdapter(r.Notifier)
		}
		if cp.PRSink == nil && enableGitHubSink {
			cp.PRSink = &ForgePRSink{
				K8sReader:     r.Client,
				ForgeFactory:  r.ForgeFactory,
				ClientFactory: r.GitHubClientFactory,
				Metrics:       r.Metrics,
				HTTPClient:    r.HTTPClient,
				Now:           r.Now,
				Attribution:   r.Attribution,
			}
		}
		return &cp
	}
	return routeExec
}

func selectPendingRoutes(
	celEval *trigger.CELEvaluator,
	policy *faberv1alpha1.MaintenancePolicy,
	output []byte,
	matchedNames []string,
) ([]faberv1alpha1.RouteRule, error) {
	_, effectiveRoutes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(policy)
	if policy == nil || len(effectiveRoutes) == 0 {
		return nil, nil
	}
	if len(matchedNames) > 0 {
		want := make(map[string]struct{}, len(matchedNames))
		for _, n := range matchedNames {
			want[n] = struct{}{}
		}
		selected := make([]faberv1alpha1.RouteRule, 0, len(matchedNames))
		for _, rule := range effectiveRoutes {
			if _, ok := want[rule.Name]; ok {
				selected = append(selected, rule)
			}
		}
		return selected, nil
	}
	return EvaluateMatchingRoutes(celEval, policy, output)
}

func hydrateStatusFromCheckpoint(run *faberv1alpha1.RemediationRun, payload *RunCheckpoint, cp *store.Checkpoint) {
	if run == nil || payload == nil {
		return
	}
	if run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = cp.RunID
	}
	if run.Status.StartedAt == nil && !payload.StartedAt.IsZero() {
		startedMeta := metav1.NewTime(payload.StartedAt)
		run.Status.StartedAt = &startedMeta
	}
	if run.Status.Tier == 0 && payload.Tier > 0 {
		run.Status.Tier = int32(payload.Tier) // #nosec G115 -- tier is 0 or 1
	}
	if run.Status.Steps == 0 && payload.Steps > 0 {
		run.Status.Steps = int32(payload.Steps) // #nosec G115 -- step counts are bounded by governor maxSteps
	}
	if run.Status.SandboxClaimName == "" {
		run.Status.SandboxClaimName = payload.SandboxClaimName
	}
	if run.Status.Usage == nil {
		run.Status.Usage = &faberv1alpha1.TokenUsage{
			InputTokens:     payload.Usage.InputTokens,
			CachedTokens:    payload.Usage.CachedTokens,
			OutputTokens:    payload.Usage.OutputTokens,
			ReasoningTokens: payload.Usage.ReasoningTokens,
			CostUSD:         formatUSD(payload.Usage.CostUSD),
		}
	}
	if run.Status.Output == nil && len(payload.Output) > 0 {
		run.Status.Output = &apiextensionsv1.JSON{Raw: append([]byte(nil), payload.Output...)}
	}
	if run.Status.SuggestedRule == "" && payload.SuggestedRule != "" {
		run.Status.SuggestedRule = truncateStatusText(payload.SuggestedRule)
	}
}

func (r *RemediationRunReconciler) syncPendingApprovalStatus(ctx context.Context, run *faberv1alpha1.RemediationRun, cp *store.Checkpoint) {
	if run == nil || cp == nil {
		return
	}
	desired := buildApprovalStatus(cp)
	if run.Status.Approval != nil &&
		run.Status.Approval.State == desired.State &&
		run.Status.Approval.RequiredApprovals == desired.RequiredApprovals &&
		len(run.Status.Approval.Approvals) == len(desired.Approvals) {
		return
	}
	run.Status.Approval = desired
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

func buildApprovalStatus(cp *store.Checkpoint) *faberv1alpha1.ApprovalStatus {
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
	st := &faberv1alpha1.ApprovalStatus{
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
		records := make([]faberv1alpha1.ApprovalRecord, 0, limit)
		for _, v := range cp.Approvals[:limit] {
			actor := truncateApprovalField(v.Actor, 256)
			if actor == "" {
				continue
			}
			rec := faberv1alpha1.ApprovalRecord{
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

func approvalStateFromDecision(dec store.ApprovalDecision) faberv1alpha1.ApprovalState {
	switch dec {
	case store.ApprovalDecisionApproved:
		return faberv1alpha1.ApprovalStateApproved
	case store.ApprovalDecisionRejected:
		return faberv1alpha1.ApprovalStateRejected
	case store.ApprovalDecisionExpired:
		return faberv1alpha1.ApprovalStateExpired
	default:
		return faberv1alpha1.ApprovalStatePending
	}
}

func parseApprovalDecisionAnnotation(run *faberv1alpha1.RemediationRun) (store.ApprovalDecision, bool) {
	if run == nil || run.Annotations == nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationApprovalDecision])) {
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
	Reconciler *RemediationRunReconciler
	Metrics    *observability.Metrics
	Audit      *observability.AuditLogger
	Interval   time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// ApprovalExpirySweeper periodically expires overdue WaitingApproval checkpoints
// and finalizes their RemediationRun CR, store record, Layer 3 lesson and metrics.
type ApprovalExpirySweeper struct {
	store      store.Store
	k8sClient  client.Client
	reconciler *RemediationRunReconciler
	metrics    *observability.Metrics
	audit      *observability.AuditLogger
	interval   time.Duration
	now        func() time.Time
	logger     *slog.Logger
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

// SweepOnce expires all overdue pending checkpoints and finalizes each run cleanly.
func (s *ApprovalExpirySweeper) SweepOnce(ctx context.Context) (int, error) {
	now := s.now().UTC()
	expired, err := s.store.ExpirePendingCheckpoints(ctx, now)
	if err != nil {
		return 0, err
	}
	if len(expired) == 0 {
		return 0, nil
	}

	rec := s.reconciler
	if rec == nil {
		rec = &RemediationRunReconciler{
			Client:  s.k8sClient,
			Store:   s.store,
			Metrics: s.metrics,
			Logger:  s.logger,
			Now:     s.now,
		}
	}

	for i := range expired {
		cp := &expired[i]
		auditLog := s.audit
		if auditLog == nil && rec != nil {
			auditLog = rec.Audit
		}
		auditLog.Record(observability.AuditEvent{
			EventType: observability.AuditEventApprovalDecided,
			Namespace: cp.PolicyNamespace,
			Policy:    cp.PolicyName,
			RunID:     cp.RunID,
			Actor:     cp.DecidedBy,
			Outcome:   string(cp.Decision),
			Reason:    cp.Comment,
		})
		var cr *faberv1alpha1.RemediationRun
		if s.k8sClient != nil {
			if stRun, getErr := s.store.GetRun(ctx, cp.RunID); getErr == nil && stRun.Namespace != "" && stRun.Name != "" {
				var fetched faberv1alpha1.RemediationRun
				if k8sErr := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: stRun.Namespace, Name: stRun.Name}, &fetched); k8sErr == nil {
					cr = &fetched
				} else if !apierrors.IsNotFound(k8sErr) {
					s.logger.Warn("fetch RemediationRun CR during expiry sweep failed",
						slog.String("run_id", cp.RunID),
						slog.Any("error", k8sErr),
					)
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
	for policyName, count := range counts {
		s.metrics.SetWaitingApprovals(policyName, float64(count))
	}
}
