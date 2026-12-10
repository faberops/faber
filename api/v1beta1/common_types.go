package v1beta1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TrustLevel enumerates the ordered progressive autonomy levels enforced by
// Faber before executing a write action.
// +kubebuilder:validation:Enum=Observe;HITL;AITL;Auto
type TrustLevel string

const (
	// TrustLevelObserve records proposed plans and diffs without executing mutations.
	TrustLevelObserve TrustLevel = "Observe"
	// TrustLevelHITL pauses execution in WaitingApproval for verified human sign-off.
	TrustLevelHITL TrustLevel = "HITL"
	// TrustLevelAITL requires an independent verifier and deterministic safety gates before executing.
	TrustLevelAITL TrustLevel = "AITL"
	// TrustLevelAuto executes automatically after deterministic policy and evidence gates pass.
	TrustLevelAuto TrustLevel = "Auto"
)

// IsValid reports whether l is a recognized TrustLevel.
func (l TrustLevel) IsValid() bool {
	switch l {
	case TrustLevelObserve, TrustLevelHITL, TrustLevelAITL, TrustLevelAuto:
		return true
	default:
		return false
	}
}

// Rank returns the monotonic autonomy rank (Observe=0, HITL=1, AITL=2, Auto=3).
// Invalid values return -1.
func (l TrustLevel) Rank() int {
	switch l {
	case TrustLevelObserve:
		return 0
	case TrustLevelHITL:
		return 1
	case TrustLevelAITL:
		return 2
	case TrustLevelAuto:
		return 3
	default:
		return -1
	}
}

// ParseTrustLevel normalizes a trust level string. Unrecognized values return empty string.
func ParseTrustLevel(raw string) TrustLevel {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "observe":
		return TrustLevelObserve
	case "hitl":
		return TrustLevelHITL
	case "aitl":
		return TrustLevelAITL
	case "auto":
		return TrustLevelAuto
	default:
		return ""
	}
}

// ConditionTypeCircuitOpen is the Automation status condition type the operator
// publishes while the per-automation circuit breaker or a 24h spend cap is open.
// Triggers use it to avoid creating runs that the controller would only skip
// again.
const ConditionTypeCircuitOpen = "CircuitOpen"

// ConditionTypeCircuitReset is the Automation status condition type the
// operator publishes to preserve a manual reset cutoff when a spend cap or
// another trip overwrites CircuitOpen. It is cleared on the next manual reset
// or once a run succeeds.
const ConditionTypeCircuitReset = "CircuitReset"

// ActionKind enumerates typed post-run actions declared in a Playbook.
// +kubebuilder:validation:Enum=open_pr;push_to_pr;comment_on_pr;review_pr;create_issue;k8s_action;notify;webhook
type ActionKind string

const (
	// ActionKindOpenPR opens or updates a pull or merge request on a bound Repository.
	ActionKindOpenPR ActionKind = "open_pr"
	// ActionKindPushToPR pushes validated fix commits to an existing pull request branch.
	ActionKindPushToPR ActionKind = "push_to_pr"
	// ActionKindCommentOnPR posts a diagnostic comment on an existing pull request.
	ActionKindCommentOnPR ActionKind = "comment_on_pr"
	// ActionKindReviewPR posts a structured pull request review and a commit status.
	// Approval and change requests stay gated by TrustPolicy.
	ActionKindReviewPR ActionKind = "review_pr"
	// ActionKindCreateIssue creates a deduplicated issue in a bound Repository forge.
	ActionKindCreateIssue ActionKind = "create_issue"
	// ActionKindK8sAction performs a blast-radius-bounded Kubernetes write operation.
	ActionKindK8sAction ActionKind = "k8s_action"
	// ActionKindNotify delivers a read-only brief or alert to configured notification Connectors.
	ActionKindNotify ActionKind = "notify"
	// ActionKindWebhook dispatches a signed outbound webhook or CloudEvent.
	ActionKindWebhook ActionKind = "webhook"
)

// IsValid reports whether k is a supported ActionKind.
func (k ActionKind) IsValid() bool {
	switch k {
	case ActionKindOpenPR,
		ActionKindPushToPR,
		ActionKindCommentOnPR,
		ActionKindReviewPR,
		ActionKindCreateIssue,
		ActionKindK8sAction,
		ActionKindNotify,
		ActionKindWebhook:
		return true
	default:
		return false
	}
}

// K8sActionOperation enumerates allowlisted read-write Kubernetes operations.
// +kubebuilder:validation:Enum=rollout-restart;scale;delete-pod;cordon;annotate
type K8sActionOperation string

const (
	// K8sActionOperationRolloutRestart restarts a workload controller by patching its pod template annotation.
	K8sActionOperationRolloutRestart K8sActionOperation = "rollout-restart"
	// K8sActionOperationScale adjusts workload replicas within configured bounds.
	K8sActionOperationScale K8sActionOperation = "scale"
	// K8sActionOperationDeletePod deletes a single target pod so its controller recreates it.
	K8sActionOperationDeletePod K8sActionOperation = "delete-pod"
	// K8sActionOperationCordon marks a Kubernetes node unschedulable.
	K8sActionOperationCordon K8sActionOperation = "cordon"
	// K8sActionOperationAnnotate applies non-sensitive annotations to a target resource.
	K8sActionOperationAnnotate K8sActionOperation = "annotate"
)

// ValidatorProfile selects a built-in deterministic offline validation preset
// executed inside ephemeral sandboxes.
// +kubebuilder:validation:Enum=kubeconform;helm-template;kustomize-build;kyverno;conftest;opentofu
type ValidatorProfile string

const (
	// ValidatorProfileKubeconform validates Kubernetes manifests offline with kubeconform.
	ValidatorProfileKubeconform ValidatorProfile = "kubeconform"
	// ValidatorProfileHelmTemplate renders local Helm charts offline with helm template.
	ValidatorProfileHelmTemplate ValidatorProfile = "helm-template"
	// ValidatorProfileKustomizeBuild renders local Kustomize overlays offline with kustomize build.
	ValidatorProfileKustomizeBuild ValidatorProfile = "kustomize-build"
	// ValidatorProfileKyverno evaluates Kyverno policies offline against repository manifests.
	ValidatorProfileKyverno ValidatorProfile = "kyverno"
	// ValidatorProfileConftest evaluates OPA Rego policies offline with conftest.
	ValidatorProfileConftest ValidatorProfile = "conftest"
	// ValidatorProfileOpenTofu validates OpenTofu modules offline with tofu validate.
	ValidatorProfileOpenTofu ValidatorProfile = "opentofu"
)

// SecretKeyRef selects a key from a Secret in the same namespace.
type SecretKeyRef struct {
	// Name of the Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key within the Secret data map.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// ConfigMapKeyRef selects a key from a ConfigMap in the same namespace.
type ConfigMapKeyRef struct {
	// Name of the ConfigMap in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key within the ConfigMap data map.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// LocalObjectRef references another object in the same namespace.
type LocalObjectRef struct {
	// Name of the referenced object in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// ObjectRef references an object in the same or another namespace.
type ObjectRef struct {
	// Name of the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Namespace of the referenced object. Defaults to the referrer namespace when omitted.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ProtectedWorkloadSelector identifies sensitive workloads protected from automated
// resource reduction or autonomous writes.
type ProtectedWorkloadSelector struct {
	// Name is a human-readable identifier for this protection rule.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// Namespaces scopes this rule to specific namespaces. Empty matches all namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// WorkloadNames matches deployment, statefulset, daemonset, helmrelease, or pod names.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	WorkloadNames []string `json:"workloadNames,omitempty"`

	// LabelSelector matches pods or manifests carrying matching labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// PathPatterns matches repository file path globs belonging to protected workloads.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	PathPatterns []string `json:"pathPatterns,omitempty"`

	// ForbidMemoryReduction prevents lowering memory requests or limits for matching workloads.
	// +kubebuilder:default=true
	// +optional
	ForbidMemoryReduction *bool `json:"forbidMemoryReduction,omitempty"`

	// Ceiling optionally caps the maximum trust level allowed against matching workloads.
	// Defaults to HITL when omitted.
	// +optional
	Ceiling TrustLevel `json:"ceiling,omitempty"`

	// Reason explains why these workloads are protected.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ChangeFreezeWindow defines one recurring time window during which autonomous
// mutations are capped to Observe.
type ChangeFreezeWindow struct {
	// Name identifies this change freeze window.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// DaysOfWeek lists days when this window applies (for example Mon, Tue, Sat, Sun). Empty matches every day.
	// +kubebuilder:validation:MaxItems=7
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=16
	// +optional
	DaysOfWeek []string `json:"daysOfWeek,omitempty"`

	// StartHour is the inclusive window start hour in 24-hour time (0 to 23).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=23
	StartHour int32 `json:"startHour"`

	// EndHour is the window end hour in 24-hour time (0 to 23).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=23
	EndHour int32 `json:"endHour"`

	// Timezone is an IANA time zone name for evaluating daysOfWeek and hours. Defaults to UTC.
	// +kubebuilder:default="UTC"
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Timezone string `json:"timezone,omitempty"`
}

// RunLimits defines external hard caps enforced by internal/engine/governor.
type RunLimits struct {
	// MaxSteps caps the number of ReAct loop steps per run.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxSteps int32 `json:"maxSteps,omitempty"`

	// MaxInputTokens caps cumulative input tokens per run.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxInputTokens int64 `json:"maxInputTokens,omitempty"`

	// MaxOutputTokens caps cumulative output tokens per run.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxOutputTokens int64 `json:"maxOutputTokens,omitempty"`

	// MaxCostUSD caps cumulative estimated spend in USD as a decimal string (for example "0.10").
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	MaxCostUSD string `json:"maxCostUsd,omitempty"`

	// Timeout bounds total wall-clock execution duration for one run.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// ToolOutputBytes caps inline tool stdout/stderr before spilling full output to the store.
	// +kubebuilder:validation:Minimum=1024
	// +optional
	ToolOutputBytes int32 `json:"toolOutputBytes,omitempty"`

	// MaxConcurrent limits simultaneous active runs for one automation.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrent int32 `json:"maxConcurrent,omitempty"`

	// Cooldown enforces a minimum interval between completed runs for the same dedupe key.
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// SettleWindow waits before starting a run so transient flapping events coalesce.
	// +optional
	SettleWindow *metav1.Duration `json:"settleWindow,omitempty"`

	// MaxQueuedRuns caps active or queued runs before new triggers are dropped.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxQueuedRuns int32 `json:"maxQueuedRuns,omitempty"`
}

// CorrelationConfig configures short-window cross-service incident correlation that
// groups burst failures across related workloads into a single root-cause run.
// +kubebuilder:validation:XValidation:rule="!has(self.window) || size(self.window) == 0 || (duration(self.window) > duration('0s') && duration(self.window) <= duration('5m'))",message="correlation window must be greater than 0s and at most 5m"
type CorrelationConfig struct {
	// Enabled activates cross-service incident correlation when true.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Window bounds the collection window before flushing a correlated burst into one run.
	// Defaults to 30s at runtime and must not exceed 5m.
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`

	// GroupBy selects the correlation grouping key (signature, namespace, owner, or automation).
	// Defaults to signature at runtime.
	// +kubebuilder:validation:Enum=signature;namespace;owner;automation
	// +optional
	GroupBy string `json:"groupBy,omitempty"`

	// MaxGroupSize caps the maximum number of correlated trigger events absorbed into one run.
	// Defaults to 20 at runtime.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxGroupSize int32 `json:"maxGroupSize,omitempty"`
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

// ApprovalState represents the human-in-the-loop approval state of an AutomationRun.
// +kubebuilder:validation:Enum=Pending;Approved;Rejected;Expired
type ApprovalState string

const (
	// ApprovalStatePending indicates the run is awaiting a human decision.
	ApprovalStatePending ApprovalState = "Pending"
	// ApprovalStateApproved indicates verified reviewers approved the proposed changes.
	ApprovalStateApproved ApprovalState = "Approved"
	// ApprovalStateRejected indicates a human reviewer rejected the proposed changes.
	ApprovalStateRejected ApprovalState = "Rejected"
	// ApprovalStateExpired indicates the approval window expired without a decision.
	ApprovalStateExpired ApprovalState = "Expired"
)

// ApprovalRecord captures one verified individual approval decision in a quorum workflow.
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

// ApprovalStatus summarizes human-in-the-loop approval metadata on AutomationRunStatus.
type ApprovalStatus struct {
	// Required reports whether human approval was required for this run.
	Required bool `json:"required"`

	// State is the current approval state (Pending, Approved, Rejected, or Expired).
	// +optional
	State ApprovalState `json:"state,omitempty"`

	// DecidedBy identifies the human actor or system that finalized the approval.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	DecidedBy string `json:"decidedBy,omitempty"`

	// DecidedAt records when the approval decision was finalized.
	// +optional
	DecidedAt *metav1.Time `json:"decidedAt,omitempty"`

	// Comment holds an optional review note attached to the decision.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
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

	// Approvals records individual verified approvals collected so far.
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
	// PullRequestStateSkipped indicates PR creation was skipped.
	PullRequestStateSkipped PullRequestState = "skipped"
	// PullRequestStateFailed indicates PR creation or update failed.
	PullRequestStateFailed PullRequestState = "failed"
)

// PullRequestStatus summarizes the pull or merge request produced by a run.
type PullRequestStatus struct {
	// URL is the HTML URL of the pull request.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`

	// Number is the forge pull request number.
	// +optional
	Number int32 `json:"number,omitempty"`

	// Branch is the head branch name used for the pull request.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Branch string `json:"branch,omitempty"`

	// CommitSHA is the latest commit SHA created by the run.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	CommitSHA string `json:"commitSha,omitempty"`

	// Verified reports whether the commit carries a verified forge signature.
	// +optional
	Verified bool `json:"verified,omitempty"`

	// State is the last observed state of the pull request.
	// +optional
	State PullRequestState `json:"state,omitempty"`
}
