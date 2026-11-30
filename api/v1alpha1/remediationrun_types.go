package v1alpha1

import (
	"encoding/json"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// MaxRemediationRunStatusBytes caps serialized RemediationRun.status to keep
	// etcd objects compact (full transcripts and raw tool outputs live in internal/store).
	MaxRemediationRunStatusBytes = 64 * 1024

	// AnnotationRunID pre-assigns the internal/store run UUID on API/GUI-created
	// RemediationRun objects so clients can open /runs/<runId> with zero 404 race.
	AnnotationRunID = "faberops.dev/run-id"

	// AnnotationCancelRequested requests cooperative cancellation of an active or
	// queued RemediationRun when set to "true".
	AnnotationCancelRequested = "faberops.dev/cancel-requested"

	// AnnotationApprovalDecision records a human approval decision ("approved" or
	// "rejected") on a WaitingApproval RemediationRun to resume reconciliation.
	AnnotationApprovalDecision = "faberops.dev/approval-decision"

	// AnnotationApprovalActor identifies who approved or rejected a WaitingApproval run.
	AnnotationApprovalActor = "faberops.dev/approval-actor"

	// AnnotationApprovalComment carries an optional human review comment for an approval decision.
	AnnotationApprovalComment = "faberops.dev/approval-comment"

	// AnnotationPRFeedbackWatermark records the deterministic PR review feedback watermark
	// processed by a pr_feedback follow-up RemediationRun so the same review never triggers twice.
	AnnotationPRFeedbackWatermark = "faberops.dev/pr-feedback-watermark"

	// AnnotationPRNumber records the target GitHub pull request number on a pr_feedback run.
	AnnotationPRNumber = "faberops.dev/pr-number"

	// AnnotationPRReviewIDs records the comma-separated GitHub review IDs handled by a pr_feedback run.
	AnnotationPRReviewIDs = "faberops.dev/pr-review-ids"

	// AnnotationPRCommentIDs records the comma-separated GitHub review comment IDs handled by a pr_feedback run.
	AnnotationPRCommentIDs = "faberops.dev/pr-comment-ids"

	// AnnotationSourceAPIVersion records the watched Kubernetes source object apiVersion
	// for post-settle live CEL re-evaluation.
	AnnotationSourceAPIVersion = "faberops.dev/source-apiversion"

	// AnnotationSourceKind records the watched Kubernetes source object Kind
	// for post-settle live CEL re-evaluation.
	AnnotationSourceKind = "faberops.dev/source-kind"

	// AnnotationSourceNamespace records the watched Kubernetes source object namespace
	// for post-settle live CEL re-evaluation.
	AnnotationSourceNamespace = "faberops.dev/source-namespace"

	// AnnotationSourceName records the watched Kubernetes source object name
	// for post-settle live CEL re-evaluation.
	AnnotationSourceName = "faberops.dev/source-name"

	// AnnotationTriggerName records the policy trigger name that created this RemediationRun.
	AnnotationTriggerName = "faberops.dev/trigger-name"

	// TriggerSourcePRFeedback identifies a bounded follow-up run triggered by PR review feedback.
	TriggerSourcePRFeedback = "pr_feedback"
)

// RunPhase represents the lifecycle phase of a RemediationRun.
// +kubebuilder:validation:Enum=Pending;Settling;Running;Verifying;WaitingApproval;Succeeded;Failed;Skipped;Cancelled
type RunPhase string

const (
	// RunPhasePending indicates the run has been queued and has not started yet.
	RunPhasePending RunPhase = "Pending"
	// RunPhaseSettling indicates the run is waiting for its settle window to expire.
	RunPhaseSettling RunPhase = "Settling"
	// RunPhaseRunning indicates the engine loop is actively executing.
	RunPhaseRunning RunPhase = "Running"
	// RunPhaseVerifying indicates an independent verifier stage is checking the diff.
	RunPhaseVerifying RunPhase = "Verifying"
	// RunPhaseWaitingApproval indicates the run is paused awaiting human approval (v0.3).
	RunPhaseWaitingApproval RunPhase = "WaitingApproval"
	// RunPhaseSucceeded indicates the run completed successfully.
	RunPhaseSucceeded RunPhase = "Succeeded"
	// RunPhaseFailed indicates the run terminated with an error or hard cap breach.
	RunPhaseFailed RunPhase = "Failed"
	// RunPhaseSkipped indicates the run was deduplicated, cooled down or produced no changes.
	RunPhaseSkipped RunPhase = "Skipped"
	// RunPhaseCancelled indicates the run was cancelled before completion.
	RunPhaseCancelled RunPhase = "Cancelled"
)

// IsTerminal reports whether the phase is a final state.
func (p RunPhase) IsTerminal() bool {
	switch p {
	case RunPhaseSucceeded, RunPhaseFailed, RunPhaseSkipped, RunPhaseCancelled:
		return true
	default:
		return false
	}
}

// TokenUsage summarizes LLM token consumption and estimated USD cost for a run.
type TokenUsage struct {
	// InputTokens is the total input token count across all LLM turns.
	// +optional
	InputTokens int64 `json:"inputTokens,omitempty"`

	// CachedTokens is the subset of input tokens served from prompt cache.
	// +optional
	CachedTokens int64 `json:"cachedTokens,omitempty"`

	// OutputTokens is the total output token count across all LLM turns.
	// +optional
	OutputTokens int64 `json:"outputTokens,omitempty"`

	// ReasoningTokens is the reasoning token count reported by reasoning models.
	// +optional
	ReasoningTokens int64 `json:"reasoningTokens,omitempty"`

	// CostUSD is the cumulative estimated cost in USD as a decimal string.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	CostUSD string `json:"costUsd,omitempty"`
}

// ApprovalState represents the human-in-the-loop approval state of a RemediationRun.
// +kubebuilder:validation:Enum=Pending;Approved;Rejected;Expired
type ApprovalState string

const (
	// ApprovalStatePending indicates the run is awaiting a human decision.
	ApprovalStatePending ApprovalState = "Pending"
	// ApprovalStateApproved indicates a human approved the proposed changes.
	ApprovalStateApproved ApprovalState = "Approved"
	// ApprovalStateRejected indicates a human rejected the proposed changes.
	ApprovalStateRejected ApprovalState = "Rejected"
	// ApprovalStateExpired indicates the approval window expired without a human decision.
	ApprovalStateExpired ApprovalState = "Expired"
)

// ApprovalRecord captures one verified individual approval decision in a multi-approval workflow.
type ApprovalRecord struct {
	// Actor identifies the verified user who submitted this approval.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Actor string `json:"actor"`

	// DecidedAt records when this approval was recorded.
	// +optional
	DecidedAt *metav1.Time `json:"decidedAt,omitempty"`

	// Comment holds an optional short review note attached to this approval.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Comment string `json:"comment,omitempty"`
}

// ApprovalStatus summarizes human-in-the-loop approval metadata on RemediationRunStatus.
type ApprovalStatus struct {
	// Required reports whether human approval was required for this run.
	Required bool `json:"required"`

	// State is the current approval state (Pending, Approved, Rejected or Expired).
	// +optional
	State ApprovalState `json:"state,omitempty"`

	// DecidedBy identifies the human actor or system that decided the approval.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	DecidedBy string `json:"decidedBy,omitempty"`

	// DecidedAt records when the approval decision was made.
	// +optional
	DecidedAt *metav1.Time `json:"decidedAt,omitempty"`

	// Comment holds an optional human review note attached to the decision.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	Comment string `json:"comment,omitempty"`

	// ExpiresAt records when a pending approval automatically expires.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// RequiredApprovals is the total number of distinct verified approvals required
	// before this run transitions out of WaitingApproval.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=5
	// +optional
	RequiredApprovals int32 `json:"requiredApprovals,omitempty"`

	// Approvals records individual verified approvals collected so far for multi-approval runs.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Approvals []ApprovalRecord `json:"approvals,omitempty"`
}

// PullRequestState represents the lifecycle state of a pull request created by a run.
// +kubebuilder:validation:Enum=open;merged;closed;skipped;failed
type PullRequestState string

const (
	// PullRequestStateOpen indicates an open pull request.
	PullRequestStateOpen PullRequestState = "open"
	// PullRequestStateMerged indicates the pull request was merged.
	PullRequestStateMerged PullRequestState = "merged"
	// PullRequestStateClosed indicates the pull request was closed without merging.
	PullRequestStateClosed PullRequestState = "closed"
	// PullRequestStateSkipped indicates PR creation was skipped (for example dryRun or empty diff).
	PullRequestStateSkipped PullRequestState = "skipped"
	// PullRequestStateFailed indicates PR creation or update failed.
	PullRequestStateFailed PullRequestState = "failed"
)

// PullRequestStatus summarizes the GitHub pull request produced by a run.
type PullRequestStatus struct {
	// URL is the HTML URL of the pull request.
	// +optional
	URL string `json:"url,omitempty"`

	// Number is the GitHub pull request number.
	// +optional
	Number int32 `json:"number,omitempty"`

	// Branch is the head branch name used for the pull request (agent/<policy>/<key>).
	// +optional
	Branch string `json:"branch,omitempty"`

	// CommitSHA is the latest commit SHA created via GitHub GraphQL createCommitOnBranch.
	// +optional
	CommitSHA string `json:"commitSha,omitempty"`

	// Verified reports whether the commit carries a GitHub Verified signature.
	// +optional
	Verified bool `json:"verified,omitempty"`

	// State is the last observed state of the pull request.
	// +optional
	State PullRequestState `json:"state,omitempty"`
}

// TriggerOrigin identifies the trust boundary and entry channel that created a RemediationRun.
// +kubebuilder:validation:Enum=trigger;crd;cli;api;ui
type TriggerOrigin string

const (
	// TriggerOriginTrigger indicates an automated controller trigger (cron, watch, log, metric, webhook, or poll).
	TriggerOriginTrigger TriggerOrigin = "trigger"
	// TriggerOriginCRD indicates a RemediationRun created directly via the Kubernetes API.
	TriggerOriginCRD TriggerOrigin = "crd"
	// TriggerOriginCLI indicates a run initiated through faberctl.
	TriggerOriginCLI TriggerOrigin = "cli"
	// TriggerOriginAPI indicates a run initiated through the HTTP or MCP API.
	TriggerOriginAPI TriggerOrigin = "api"
	// TriggerOriginUI indicates a run initiated interactively through the Faber Web UI.
	TriggerOriginUI TriggerOrigin = "ui"
)

// PreCheckResultStatus summarizes the outcome of deterministic pre-checks evaluated before LLM execution.
type PreCheckResultStatus struct {
	// Passed reports whether all deterministic pre-checks passed (true means healthy short-circuit).
	Passed bool `json:"passed"`

	// ShortCircuited reports whether LLM execution was skipped because pre-checks reported healthy state.
	// +optional
	ShortCircuited bool `json:"shortCircuited,omitempty"`

	// CheckName identifies the first failing check or the last evaluated check name.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	CheckName string `json:"checkName,omitempty"`

	// Summary holds a compact human-readable pre-check evaluation summary.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Summary string `json:"summary,omitempty"`

	// EvaluatedAt records when pre-checks finished evaluating.
	// +optional
	EvaluatedAt *metav1.Time `json:"evaluatedAt,omitempty"`
}

// TrustVerdictStatus records the effective trust mode and gating decision for a RemediationRun.
type TrustVerdictStatus struct {
	// RequestedMode is the trust mode configured on the matching route, policy, or ActionProfile.
	// +optional
	RequestedMode TrustMode `json:"requestedMode,omitempty"`

	// EffectiveMode is the final trust mode applied after change freezes, demotions, or shadow mode.
	// +optional
	EffectiveMode TrustMode `json:"effectiveMode,omitempty"`

	// Allowed reports whether execution was permitted to proceed under EffectiveMode.
	Allowed bool `json:"allowed"`

	// Reason explains why the trust mode was allowed, downgraded, paused, or blocked.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Reason string `json:"reason,omitempty"`

	// FreezeWindow records the active change freeze window name if a freeze downgraded or blocked the action.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	FreezeWindow string `json:"freezeWindow,omitempty"`

	// DecidedAt records when the trust verdict was computed.
	// +optional
	DecidedAt *metav1.Time `json:"decidedAt,omitempty"`
}

// ActionResultStatus records the compact execution outcome of one routed action.
type ActionResultStatus struct {
	// RouteName identifies the RouteRule that triggered this action.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	RouteName string `json:"routeName"`

	// Action is the RouteActionType executed for this route.
	Action RouteActionType `json:"action"`

	// Status summarizes the outcome (succeeded, failed, skipped, blocked, pending_approval, or shadow).
	// +kubebuilder:validation:Enum=succeeded;failed;skipped;blocked;pending_approval;shadow
	Status string `json:"status"`

	// Target identifies the affected resource, PR, issue, or webhook endpoint.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Target string `json:"target,omitempty"`

	// Message holds a compact human-readable status or error message.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`

	// ExecutedAt records when the action finished executing.
	// +optional
	ExecutedAt *metav1.Time `json:"executedAt,omitempty"`
}

// PostCheckResultStatus summarizes post-action verification and any triggered rollback or demotion.
type PostCheckResultStatus struct {
	// Passed reports whether post-action verification confirmed recovery.
	Passed bool `json:"passed"`

	// RolledBack reports whether an automated rollback or revert PR was executed after failure.
	// +optional
	RolledBack bool `json:"rolledBack,omitempty"`

	// Demoted reports whether the ActionProfile was automatically demoted to HITL after failure.
	// +optional
	Demoted bool `json:"demoted,omitempty"`

	// Summary holds a compact summary of the post-check outcome.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Summary string `json:"summary,omitempty"`

	// EvaluatedAt records when post-action verification finished.
	// +optional
	EvaluatedAt *metav1.Time `json:"evaluatedAt,omitempty"`
}

// ShadowPlanStatus records the proposed non-mutating plan captured when running in Observe or ShadowMode.
type ShadowPlanStatus struct {
	// WouldExecute lists the planned action types that would have executed outside Observe or ShadowMode.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	WouldExecute []RouteActionType `json:"wouldExecute,omitempty"`

	// Targets lists compact identifiers of workloads, files, or external endpoints that would have been mutated.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Targets []string `json:"targets,omitempty"`

	// Summary holds a concise description of the proposed changes.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	Summary string `json:"summary,omitempty"`
}

// CorrelationStatus records compact metadata about correlated trigger events absorbed into this run.
type CorrelationStatus struct {
	// GroupID identifies the correlation group that produced this run.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	GroupID string `json:"groupId,omitempty"`

	// GroupBy records the correlation grouping dimension used for this group.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	GroupBy string `json:"groupBy,omitempty"`

	// AbsorbedCount is the number of additional correlated trigger events merged into this run.
	// +kubebuilder:validation:Minimum=0
	// +optional
	AbsorbedCount int32 `json:"absorbedCount,omitempty"`

	// AffectedWorkloads lists distinct workloads impacted within the correlation window.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	AffectedWorkloads []string `json:"affectedWorkloads,omitempty"`

	// Summary holds a concise description of the correlated incident burst.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Summary string `json:"summary,omitempty"`

	// WindowStartedAt records when the correlation collection window opened.
	// +optional
	WindowStartedAt *metav1.Time `json:"windowStartedAt,omitempty"`

	// WindowClosedAt records when the correlation collection window closed and dispatched this run.
	// +optional
	WindowClosedAt *metav1.Time `json:"windowClosedAt,omitempty"`
}

// RemediationRunSpec defines the immutable execution inputs of one RemediationRun.
type RemediationRunSpec struct {
	// PolicyRef references the MaintenancePolicy in the same namespace.
	PolicyRef LocalObjectRef `json:"policyRef"`

	// TriggerSource identifies what created this run (cron, webhook, cloudevent, manual, gui, policy, pr_feedback).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	TriggerSource string `json:"triggerSource"`

	// TriggerOrigin identifies the trust boundary that created this run (trigger, crd, cli, api, or ui).
	// +optional
	TriggerOrigin TriggerOrigin `json:"triggerOrigin,omitempty"`

	// Actor identifies the verified human user or service account that initiated the run, when applicable.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Actor string `json:"actor,omitempty"`

	// DedupeKey identifies the logical target used for deduplication, cooldown and history lookup.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	DedupeKey string `json:"dedupeKey,omitempty"`

	// Input carries structured JSON input validated against MaintenancePolicy.spec.inputSchema.
	// +optional
	Input *apiextensionsv1.JSON `json:"input,omitempty"`

	// DryRun runs investigation, sandbox validation and diff gates without creating or updating a PR.
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
}

// RemediationRunStatus holds compact execution metadata kept strictly under 64 KiB
// for etcd hygiene. Full turn transcripts, raw tool stdout/stderr and full diffs
// live in internal/store and are referenced via TranscriptRef.
type RemediationRunStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is the current lifecycle phase of the run.
	// +optional
	Phase RunPhase `json:"phase,omitempty"`

	// Tier records the highest execution tier used (0 for read-only, 1 for sandboxed edits).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +optional
	Tier int32 `json:"tier,omitempty"`

	// StartedAt records when execution started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FinishedAt records when execution reached a terminal phase.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// Steps is the number of ReAct steps executed.
	// +optional
	Steps int32 `json:"steps,omitempty"`

	// Usage summarizes token counts and estimated USD spend.
	// +optional
	Usage *TokenUsage `json:"usage,omitempty"`

	// SandboxClaimName records the ephemeral agent-sandbox SandboxClaim name when Tier 1 ran.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	SandboxClaimName string `json:"sandboxClaimName,omitempty"`

	// Output holds compact structured JSON matching MaintenancePolicy.spec.outputSchema.
	// +optional
	Output *apiextensionsv1.JSON `json:"output,omitempty"`

	// PR holds pull request metadata created or updated by this run.
	// +optional
	PR *PullRequestStatus `json:"pr,omitempty"`

	// Approval holds human-in-the-loop approval state when a matching route required approval.
	// +optional
	Approval *ApprovalStatus `json:"approval,omitempty"`

	// PreCheckResult holds the outcome of deterministic pre-checks evaluated before LLM execution.
	// +optional
	PreCheckResult *PreCheckResultStatus `json:"preCheckResult,omitempty"`

	// TrustVerdict holds the resolved trust mode and gating decision applied to this run.
	// +optional
	TrustVerdict *TrustVerdictStatus `json:"trustVerdict,omitempty"`

	// ActionResults holds compact execution outcomes for routed actions triggered by this run.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ActionResults []ActionResultStatus `json:"actionResults,omitempty"`

	// PostCheckResult holds post-action recovery verification and rollback or demotion status.
	// +optional
	PostCheckResult *PostCheckResultStatus `json:"postCheckResult,omitempty"`

	// ShadowPlan holds the proposed non-mutating action plan captured in Observe or ShadowMode.
	// +optional
	ShadowPlan *ShadowPlanStatus `json:"shadowPlan,omitempty"`

	// Correlation holds compact cross-service incident correlation metadata when multiple
	// related trigger events were grouped into this run.
	// +optional
	Correlation *CorrelationStatus `json:"correlation,omitempty"`

	// SuggestedRule holds an optional human-reviewed repository rule proposed by the run.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	SuggestedRule string `json:"suggestedRule,omitempty"`

	// TranscriptRef is an opaque reference pointing to the full run record and
	// artifacts stored off-etcd in internal/store.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	TranscriptRef string `json:"transcriptRef,omitempty"`

	// Error holds a short summary when the run failed.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	Error string `json:"error,omitempty"`

	// Conditions represent the latest available observations of the run state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ValidateStatusSize verifies that the JSON-encoded RemediationRunStatus stays
// strictly within MaxRemediationRunStatusBytes to preserve etcd hygiene.
func ValidateStatusSize(status *RemediationRunStatus) error {
	if status == nil {
		return nil
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal remediation run status: %w", err)
	}
	if len(raw) > MaxRemediationRunStatusBytes {
		return fmt.Errorf("remediation run status size %d exceeds %d byte etcd budget", len(raw), MaxRemediationRunStatusBytes)
	}
	return nil
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=remrun;rr
// +kubebuilder:printcolumn:name="Policy",type="string",JSONPath=".spec.policyRef.name"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Tier",type="integer",JSONPath=".status.tier"
// +kubebuilder:printcolumn:name="Steps",type="integer",JSONPath=".status.steps"
// +kubebuilder:printcolumn:name="PR",type="integer",JSONPath=".status.pr.number"
// +kubebuilder:printcolumn:name="DryRun",type="boolean",JSONPath=".spec.dryRun"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// RemediationRun records one immutable execution of a MaintenancePolicy.
type RemediationRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RemediationRunSpec   `json:"spec,omitempty"`
	Status RemediationRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RemediationRunList contains a list of RemediationRun.
type RemediationRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RemediationRun `json:"items"`
}
