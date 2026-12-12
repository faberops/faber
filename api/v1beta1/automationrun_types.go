package v1beta1

import (
	"encoding/json"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MaxAutomationRunStatusBytes caps serialized AutomationRun.status strictly under 64 KiB
// to preserve etcd hygiene while full transcripts and evidence bundles live in internal/store.
const (
	MaxAutomationRunStatusBytes = 64 * 1024

	// AnnotationRunID pre-assigns the internal/store run UUID on API/GUI-created
	// AutomationRun objects so clients can open /runs/<runId> with zero 404 race.
	AnnotationRunID = "faberops.dev/run-id"

	// AnnotationCancelRequested requests cooperative cancellation of an active or
	// queued AutomationRun when set to "true".
	AnnotationCancelRequested = "faberops.dev/cancel-requested"

	// AnnotationApprovalDecision records a human approval decision ("approved" or
	// "rejected") on a WaitingApproval AutomationRun to resume reconciliation.
	AnnotationApprovalDecision = "faberops.dev/approval-decision"

	// AnnotationApprovalActor identifies who approved or rejected a WaitingApproval run.
	AnnotationApprovalActor = "faberops.dev/approval-actor"

	// AnnotationApprovalComment carries an optional human review comment for an approval decision.
	AnnotationApprovalComment = "faberops.dev/approval-comment"

	// AnnotationPRFeedbackWatermark records the deterministic PR review feedback watermark
	// processed by a pr_feedback follow-up AutomationRun so the same review never triggers twice.
	AnnotationPRFeedbackWatermark = "faberops.dev/pr-feedback-watermark"

	// AnnotationPRNumber records the target forge pull request number on a pr_feedback or PR review run.
	AnnotationPRNumber = "faberops.dev/pr-number"

	// AnnotationPRHeadSHA records the reviewed or targeted pull request head commit SHA.
	AnnotationPRHeadSHA = "faberops.dev/pr-head-sha"

	// AnnotationPRHeadRef records the pull request head branch ref.
	AnnotationPRHeadRef = "faberops.dev/pr-head-ref"

	// AnnotationPRSettleUntil records the RFC3339Nano timestamp until which a PR trigger run debounces.
	AnnotationPRSettleUntil = "faberops.dev/pr-settle-until"

	// AnnotationPRCommand records an explicit pull request comment command (for example "@faberops-bot review" or "@faberops-bot fix").
	AnnotationPRCommand = "faberops.dev/pr-command"

	// AnnotationPRCommandActor records the verified collaborator login who issued AnnotationPRCommand.
	AnnotationPRCommandActor = "faberops.dev/pr-command-actor"

	// AnnotationPRReviewIDs records the comma-separated forge review IDs handled by a pr_feedback run.
	AnnotationPRReviewIDs = "faberops.dev/pr-review-ids"

	// AnnotationPRCommentIDs records the comma-separated forge review comment IDs handled by a pr_feedback run.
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

	// AnnotationTriggerName records the playbook trigger name that created this AutomationRun.
	AnnotationTriggerName = "faberops.dev/trigger-name"

	// AnnotationRevertPRURL records the idempotent auto-revert pull request URL opened
	// by PostMergeVerifier on post-merge regression.
	AnnotationRevertPRURL = "faberops.dev/revert-pr-url"

	// AnnotationReactionTargetKind records the integration target kind that triggered
	// this run so Faber can acknowledge lifecycle transitions with reactions.
	AnnotationReactionTargetKind = "faberops.dev/reaction-target-kind"

	// AnnotationReactionTargetID records the triggering object identifier (GitHub issue
	// number or comment ID, Slack message timestamp, or Matrix event ID).
	AnnotationReactionTargetID = "faberops.dev/reaction-target-id"

	// AnnotationReactionTargetChannel records the triggering channel or room identifier
	// (Slack channel ID or Matrix room ID).
	AnnotationReactionTargetChannel = "faberops.dev/reaction-target-channel"

	// AnnotationReactionConnector records the Connector name associated with the
	// triggering chat integration when known.
	AnnotationReactionConnector = "faberops.dev/reaction-connector"

	// AnnotationReactionRepository records the verified Repository CR name associated
	// with a GitHub trigger reaction target.
	AnnotationReactionRepository = "faberops.dev/reaction-repository"

	// ReactionTargetGitHubIssue targets a GitHub issue or pull request by number.
	ReactionTargetGitHubIssue = "github_issue"

	// ReactionTargetGitHubIssueComment targets a GitHub issue or PR conversation comment by ID.
	ReactionTargetGitHubIssueComment = "github_issue_comment"

	// ReactionTargetGitHubPRReviewComment targets a GitHub pull request review comment by ID.
	ReactionTargetGitHubPRReviewComment = "github_pr_review_comment"

	// ReactionTargetSlackMessage targets a Slack message by channel and timestamp.
	ReactionTargetSlackMessage = "slack_message"

	// ReactionTargetMatrixEvent targets a Matrix room event by room ID and event ID.
	ReactionTargetMatrixEvent = "matrix_event"

	// TriggerSourcePRFeedback identifies a bounded follow-up run triggered by PR review feedback.
	TriggerSourcePRFeedback = "pr_feedback"

	// AITLGatekeeperDecisionApprove indicates the cross-vendor AITL verifier and all
	// deterministic Go hard-guards approved merging the pull request.
	AITLGatekeeperDecisionApprove = "APPROVE"

	// AITLGatekeeperDecisionEscalateHITL indicates the AITL gatekeeper failed closed
	// to human-in-the-loop approval.
	AITLGatekeeperDecisionEscalateHITL = "ESCALATE_HITL"
)

// RunPhase represents the lifecycle phase of an AutomationRun.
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
	// RunPhaseWaitingApproval indicates the run is paused awaiting verified human approval.
	RunPhaseWaitingApproval RunPhase = "WaitingApproval"
	// RunPhaseSucceeded indicates the run completed successfully.
	RunPhaseSucceeded RunPhase = "Succeeded"
	// RunPhaseFailed indicates the run terminated with an error or hard cap breach.
	RunPhaseFailed RunPhase = "Failed"
	// RunPhaseSkipped indicates the run was deduplicated, cooled down, or produced no changes.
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

// TriggerOrigin identifies the trust boundary and entry channel that created an AutomationRun.
// +kubebuilder:validation:Enum=trigger;crd;cli;api;ui
type TriggerOrigin string

const (
	// TriggerOriginTrigger indicates an automated controller trigger.
	TriggerOriginTrigger TriggerOrigin = "trigger"
	// TriggerOriginCRD indicates an AutomationRun created directly via the Kubernetes API.
	TriggerOriginCRD TriggerOrigin = "crd"
	// TriggerOriginCLI indicates a run initiated through faberctl.
	TriggerOriginCLI TriggerOrigin = "cli"
	// TriggerOriginAPI indicates a run initiated through the HTTP or MCP API.
	TriggerOriginAPI TriggerOrigin = "api"
	// TriggerOriginUI indicates a run initiated interactively through the Web UI.
	TriggerOriginUI TriggerOrigin = "ui"
)

// VerificationState records the post-merge or post-action verification outcome of an AutomationRun.
// +kubebuilder:validation:Enum=Pending;Verified;Reverted;Failed;Skipped
type VerificationState string

const (
	// VerificationStatePending indicates post-action verification is still in progress or awaiting reconciliation.
	VerificationStatePending VerificationState = "Pending"
	// VerificationStateVerified indicates recovery checks passed without regression over the verification window.
	VerificationStateVerified VerificationState = "Verified"
	// VerificationStateReverted indicates the change was rolled back or its PR was reverted.
	VerificationStateReverted VerificationState = "Reverted"
	// VerificationStateFailed indicates post-action recovery checks failed or detected a regression.
	VerificationStateFailed VerificationState = "Failed"
	// VerificationStateSkipped indicates no mutating action required post-action verification.
	VerificationStateSkipped VerificationState = "Skipped"
)

// EvidenceStatus records the cryptographically verifiable sandbox validation verdict,
// egress audit inventory, secret scan outcome, and server-side dry-run result.
// No mutating action above Observe executes without a passing verdict and recorded VerdictDigest.
type EvidenceStatus struct {
	// VerdictDigest is the canonical SHA-256 digest covering inputs, validator execution,
	// egress hosts, diff summary, secret scan, and dry-run verdict in sha256 hex format.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	VerdictDigest string `json:"verdictDigest,omitempty"`

	// InputsDigest is the SHA-256 digest of the normalized run inputs.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	InputsDigest string `json:"inputsDigest,omitempty"`

	// ModelDigest is the SHA-256 digest binding the model identifier and prompt hash.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	ModelDigest string `json:"modelDigest,omitempty"`

	// BundleDigest is the SHA-256 digest of the full off-etcd evidence bundle stored in internal/store.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	BundleDigest string `json:"bundleDigest,omitempty"`

	// SandboxClaimName records the ephemeral agent-sandbox SandboxClaim name used for validation.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SandboxClaimName string `json:"sandboxClaimName,omitempty"`

	// SandboxClass records the sandbox runtime class or template class (for example gvisor).
	// +kubebuilder:validation:MaxLength=128
	// +optional
	SandboxClass string `json:"sandboxClass,omitempty"`

	// EgressHosts lists every external host permitted during execution (empty for zero-egress runs).
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	EgressHosts []string `json:"egressHosts,omitempty"`

	// ValidatorCommand records the validation command executed inside the sandbox.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ValidatorCommand string `json:"validatorCommand,omitempty"`

	// ValidatorExitCode records the process exit code of the sandbox validation command (0 indicates pass).
	// +optional
	ValidatorExitCode *int32 `json:"validatorExitCode,omitempty"`

	// DryRunPassed records whether Kubernetes server-side dry-run (dryRun=All) succeeded.
	// +optional
	DryRunPassed *bool `json:"dryRunPassed,omitempty"`

	// DiffFiles is the number of files changed in the validated diff.
	// +kubebuilder:validation:Minimum=0
	// +optional
	DiffFiles int32 `json:"diffFiles,omitempty"`

	// DiffLines is the total added and removed lines in the validated diff.
	// +kubebuilder:validation:Minimum=0
	// +optional
	DiffLines int32 `json:"diffLines,omitempty"`

	// SecretScanPassed records whether deterministic secret scanning passed with zero findings.
	// +optional
	SecretScanPassed *bool `json:"secretScanPassed,omitempty"`

	// RecordedAt records when the evidence verdict was computed and sealed.
	// +optional
	RecordedAt *metav1.Time `json:"recordedAt,omitempty"`
}

// AITLGatekeeperStatus records the structured verdict of the independent
// cross-vendor AITL pull request gatekeeper and deterministic Go hard-guards.
type AITLGatekeeperStatus struct {
	// Decision is the final gatekeeper decision after applying deterministic Go hard-guards (APPROVE or ESCALATE_HITL).
	// +kubebuilder:validation:Enum=APPROVE;ESCALATE_HITL
	// +optional
	Decision string `json:"decision,omitempty"`

	// ModelDecision is the raw decision returned by the independent cross-vendor verifier model before Go hard-guards.
	// +kubebuilder:validation:Enum=APPROVE;ESCALATE_HITL
	// +optional
	ModelDecision string `json:"modelDecision,omitempty"`

	// RiskScore is the verifier risk score (0 to 5).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=5
	// +optional
	RiskScore *int32 `json:"riskScore,omitempty"`

	// DestructiveChanges reports whether the verifier or deterministic diff inspection detected destructive mutations.
	// +optional
	DestructiveChanges bool `json:"destructiveChanges,omitempty"`

	// AuthorModel records the author model identifier (empty for deterministic fast-path runs).
	// +kubebuilder:validation:MaxLength=256
	// +optional
	AuthorModel string `json:"authorModel,omitempty"`

	// VerifierModel records the independent cross-vendor verifier model identifier.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	VerifierModel string `json:"verifierModel,omitempty"`

	// GuardFailure identifies the deterministic Go hard-guard that forced escalation to HITL, if any.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	GuardFailure string `json:"guardFailure,omitempty"`

	// Rationale holds the concise verifier rationale or hard-guard explanation.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Rationale string `json:"rationale,omitempty"`

	// Merged reports whether the gatekeeper merged or enabled auto-merge on the pull request.
	// +optional
	Merged bool `json:"merged,omitempty"`

	// EvaluatedAt records when the AITL gatekeeper evaluated the pull request.
	// +optional
	EvaluatedAt *metav1.Time `json:"evaluatedAt,omitempty"`
}

// VerificationStatus records post-merge or post-action recovery verification used
// exclusively for evidence-gated trust promotion and automatic demotion.
type VerificationStatus struct {
	// State is the current verification outcome (Pending, Verified, Reverted, Failed, or Skipped).
	State VerificationState `json:"state"`

	// CheckedAt records when verification was last evaluated.
	// +optional
	CheckedAt *metav1.Time `json:"checkedAt,omitempty"`

	// Message holds a compact human-readable verification summary or failure reason.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`

	// CommitSHA records the merged or reverted commit SHA verified by the controller.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	CommitSHA string `json:"commitSha,omitempty"`

	// RevertPRURL records the URL of an automated revert pull request opened on post-merge regression.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	RevertPRURL string `json:"revertPrUrl,omitempty"`

	// QuarantinedVersions lists package@version entries automatically quarantined on post-merge regression.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	QuarantinedVersions []string `json:"quarantinedVersions,omitempty"`

	// AITLGatekeeper records the independent cross-vendor AITL PR gatekeeper outcome, when evaluated.
	// +optional
	AITLGatekeeper *AITLGatekeeperStatus `json:"aitlGatekeeper,omitempty"`
}

// TrustDecisionStatus records the deterministic output of the canonical trust formula
// applied to this AutomationRun.
type TrustDecisionStatus struct {
	// Effective is the final trust level enforced for this run.
	Effective TrustLevel `json:"effective"`

	// Requested is the trust level requested by the Automation.
	// +optional
	Requested TrustLevel `json:"requested,omitempty"`

	// Reason holds the verbatim human-readable explanation of the trust decision.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Reason string `json:"reason,omitempty"`

	// BlockedBy identifies which factor limited or capped autonomy (for example trust_policy_ceiling, change_freeze, or kill_switch).
	// +kubebuilder:validation:MaxLength=64
	// +optional
	BlockedBy string `json:"blockedBy,omitempty"`

	// FreezeActive reports whether an active change freeze window capped autonomy to Observe.
	// +optional
	FreezeActive bool `json:"freezeActive,omitempty"`

	// KillSwitchActive reports whether a TrustPolicy or global kill switch capped autonomy to Observe.
	// +optional
	KillSwitchActive bool `json:"killSwitchActive,omitempty"`

	// BudgetExceeded reports whether a TrustPolicy action or cost budget was exceeded.
	// +optional
	BudgetExceeded bool `json:"budgetExceeded,omitempty"`

	// DecidedAt records when the trust decision was evaluated.
	// +optional
	DecidedAt *metav1.Time `json:"decidedAt,omitempty"`
}

// ActionResultStatus records the compact execution outcome of one routed Playbook action.
type ActionResultStatus struct {
	// ActionName identifies the PlaybookAction executed.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ActionName string `json:"actionName"`

	// Kind is the ActionKind executed.
	Kind ActionKind `json:"kind"`

	// Status summarizes the outcome (succeeded, failed, skipped, blocked, pending_approval, or observe).
	// +kubebuilder:validation:Enum=succeeded;failed;skipped;blocked;pending_approval;observe
	Status string `json:"status"`

	// Target identifies the affected resource, pull request, issue, or connector.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Target string `json:"target,omitempty"`

	// Message holds a compact human-readable status or error message.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`

	// ExecutedAt records when the action finished executing.
	// +optional
	ExecutedAt *metav1.Time `json:"executedAt,omitempty"`
}

// AutomationRunSpec defines the immutable execution inputs of one AutomationRun.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="AutomationRun spec is immutable once created"
type AutomationRunSpec struct {
	// AutomationRef references the owning Automation in the same namespace.
	AutomationRef LocalObjectRef `json:"automationRef"`

	// TriggerSource identifies what created this run (cron, webhook, kubernetes, connector, manual, api, ui).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	TriggerSource string `json:"triggerSource"`

	// TriggerOrigin identifies the trust boundary that created this run.
	// +optional
	TriggerOrigin TriggerOrigin `json:"triggerOrigin,omitempty"`

	// Actor identifies the verified user or service account that initiated the run, when applicable.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Actor string `json:"actor,omitempty"`

	// DedupeKey identifies the logical target used for deduplication, cooldown, and history lookup.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	DedupeKey string `json:"dedupeKey,omitempty"`

	// Input carries structured JSON input validated against Playbook.spec.inputSchema.
	// +optional
	Input *apiextensionsv1.JSON `json:"input,omitempty"`

	// DryRun runs investigation, validation, and evidence sealing without executing mutations.
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
}

// ReviewAnswerStatus records the selected review action and outstanding forge writes.
type ReviewAnswerStatus struct {
	// PlaybookName identifies the Playbook containing the selected action.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PlaybookName string `json:"playbookName,omitempty"`

	// ActionName is the review action selected by the controller for this run.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	ActionName string `json:"actionName,omitempty"`

	// NoFindings records that the controller established a terminal noop verdict.
	// +optional
	NoFindings bool `json:"noFindings,omitempty"`

	// BlockApproval preserves an execution-time safety veto across delivery attempts.
	// +optional
	BlockApproval bool `json:"blockApproval,omitempty"`

	// VerifierApproved records approval from the independent verifier, when run.
	// +optional
	VerifierApproved bool `json:"verifierApproved,omitempty"`

	// StatusPosted records that the commit status write succeeded.
	// +optional
	StatusPosted bool `json:"statusPosted,omitempty"`

	// ReviewPosted records that the review or comment has been delivered.
	// +optional
	ReviewPosted bool `json:"reviewPosted,omitempty"`

	// Complete records that no further delivery attempts are needed.
	// +optional
	Complete bool `json:"complete,omitempty"`
}

// PRMergeRetryStatus records the retry window for a human-approved pull request.
type PRMergeRetryStatus struct {
	// StartedAt records the first merge refusal.
	StartedAt metav1.Time `json:"startedAt"`

	// NextAttemptAt records when the next merge attempt is due.
	NextAttemptAt metav1.Time `json:"nextAttemptAt"`
}

// AutomationRunStatus holds compact execution metadata kept strictly under 64 KiB
// for etcd hygiene. Full transcripts, raw tool outputs, and evidence bundles live in internal/store.
type AutomationRunStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is the current lifecycle phase of the run.
	// +optional
	Phase RunPhase `json:"phase,omitempty"`

	// StartedAt records when execution started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FinishedAt records when execution reached a terminal phase.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// Steps is the number of ReAct steps executed.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Steps int32 `json:"steps,omitempty"`

	// Usage summarizes token counts and estimated USD spend.
	// +optional
	Usage *TokenUsage `json:"usage,omitempty"`

	// Output holds compact structured JSON matching Playbook.spec.outputSchema.
	// +optional
	Output *apiextensionsv1.JSON `json:"output,omitempty"`

	// PR holds pull request metadata created or updated by this run.
	// +optional
	PR *PullRequestStatus `json:"pr,omitempty"`

	// PRMergeRetry holds the retry schedule when the forge refuses an approved merge.
	// +optional
	PRMergeRetry *PRMergeRetryStatus `json:"prMergeRetry,omitempty"`

	// Approval holds human-in-the-loop approval state and quorum records.
	// +optional
	Approval *ApprovalStatus `json:"approval,omitempty"`

	// TrustDecision records the canonical trust formula outcome applied to this run.
	// +optional
	TrustDecision *TrustDecisionStatus `json:"trustDecision,omitempty"`

	// ActionResults holds compact execution outcomes for routed actions triggered by this run.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ActionResults []ActionResultStatus `json:"actionResults,omitempty"`

	// ReviewAnswer records delivery progress independently of the run phase.
	// +optional
	ReviewAnswer *ReviewAnswerStatus `json:"reviewAnswer,omitempty"`

	// Evidence records the sandbox validation verdict digest, egress audit list, diff metrics,
	// secret scan outcome, and server-side dry-run result.
	// +optional
	Evidence *EvidenceStatus `json:"evidence,omitempty"`

	// Verification records post-merge or post-action recovery verification state.
	// +optional
	Verification *VerificationStatus `json:"verification,omitempty"`

	// TranscriptRef is an opaque reference pointing to the full run record and
	// artifacts stored off-etcd in internal/store.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	TranscriptRef string `json:"transcriptRef,omitempty"`

	// Error holds a concise summary of a failure or blocked merge.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Error string `json:"error,omitempty"`

	// Conditions represent the latest available observations of the run state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ValidateAutomationRunStatusSize verifies that the JSON-encoded AutomationRunStatus
// stays strictly within MaxAutomationRunStatusBytes to preserve etcd hygiene.
func ValidateAutomationRunStatusSize(status *AutomationRunStatus) error {
	if status == nil {
		return nil
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal automation run status: %w", err)
	}
	if len(raw) > MaxAutomationRunStatusBytes {
		return fmt.Errorf("automation run status size %d exceeds %d byte etcd budget", len(raw), MaxAutomationRunStatusBytes)
	}
	return nil
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=frun,categories=faber
// +kubebuilder:printcolumn:name="Automation",type="string",JSONPath=".spec.automationRef.name"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Trust",type="string",JSONPath=".status.trustDecision.effective"
// +kubebuilder:printcolumn:name="Verified",type="string",JSONPath=".status.verification.state"
// +kubebuilder:printcolumn:name="PR",type="integer",JSONPath=".status.pr.number"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// AutomationRun records one immutable execution of an Automation along with its
// cryptographically verifiable sandbox evidence and post-merge verification outcome.
type AutomationRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AutomationRunSpec   `json:"spec,omitempty"`
	Status AutomationRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AutomationRunList contains a list of AutomationRun.
type AutomationRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AutomationRun `json:"items"`
}
