package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TrustMode selects the progressive autonomy level enforced before executing a write action.
// +kubebuilder:validation:Enum=Observe;HITL;AITL;Auto
type TrustMode string

const (
	// TrustModeObserve records proposed plans and diffs without executing mutations.
	TrustModeObserve TrustMode = "Observe"
	// TrustModeHITL pauses execution in WaitingApproval for verified human sign-off.
	TrustModeHITL TrustMode = "HITL"
	// TrustModeAITL requires an independent second-model verifier and blast-radius gates before executing.
	TrustModeAITL TrustMode = "AITL"
	// TrustModeAuto executes automatically after deterministic policy gates pass.
	TrustModeAuto TrustMode = "Auto"
)

// IsValid reports whether m is a supported TrustMode value.
func (m TrustMode) IsValid() bool {
	switch m {
	case TrustModeObserve, TrustModeHITL, TrustModeAITL, TrustModeAuto:
		return true
	default:
		return false
	}
}

// ChangeFreezeMode selects how a matching change freeze window restricts autonomous actions.
// +kubebuilder:validation:Enum=downgrade_to_hitl;observe_only;block
type ChangeFreezeMode string

const (
	// ChangeFreezeModeDowngradeToHITL downgrades Auto and AITL actions to HITL approval during the window.
	ChangeFreezeModeDowngradeToHITL ChangeFreezeMode = "downgrade_to_hitl"
	// ChangeFreezeModeObserveOnly downgrades actions to Observe dry-run mode during the window.
	ChangeFreezeModeObserveOnly ChangeFreezeMode = "observe_only"
	// ChangeFreezeModeBlock prevents executing the action during the window.
	ChangeFreezeModeBlock ChangeFreezeMode = "block"
)

// ChangeFreezeWindow defines one recurring time window during which autonomous actions are restricted.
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

	// Mode controls how actions are restricted while the window is active.
	// +kubebuilder:default="downgrade_to_hitl"
	// +optional
	Mode ChangeFreezeMode `json:"mode,omitempty"`
}

// ChangeFreezeConfig configures recurring time windows that restrict autonomous execution.
type ChangeFreezeConfig struct {
	// Windows lists recurring change freeze windows evaluated in order.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Windows []ChangeFreezeWindow `json:"windows,omitempty"`
}

// PushToPRActionConfig controls pushing validated fix commits onto existing pull request branches.
type PushToPRActionConfig struct {
	// Enabled permits pushing validated commits directly to existing pull request branches.
	Enabled bool `json:"enabled"`

	// AllowedAuthors restricts push-to-PR to pull requests authored by these exact logins
	// (for example renovate[bot] or dependabot[bot]).
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	AllowedAuthors []string `json:"allowedAuthors,omitempty"`
}

// OpenPRActionConfig configures pull request creation, commenting, auto-merge and branch push behavior.
type OpenPRActionConfig struct {
	// Draft opens newly created pull requests in draft mode.
	// +optional
	Draft bool `json:"draft,omitempty"`

	// AutoMerge enables forge auto-merge after required CI checks and trust gates pass.
	// +optional
	AutoMerge bool `json:"autoMerge,omitempty"`

	// CommentOnPR allows posting diagnostic or blast-radius comments on existing pull requests.
	// +optional
	CommentOnPR bool `json:"commentOnPR,omitempty"`

	// PushToPR configures pushing validated fix commits onto existing pull request branches.
	// +optional
	PushToPR *PushToPRActionConfig `json:"pushToPR,omitempty"`
}

// CreateIssueActionConfig configures creating and deduplicating forge issues.
type CreateIssueActionConfig struct {
	// Enabled permits creating issues in the configured forge repository.
	Enabled bool `json:"enabled"`

	// Labels applies these labels to newly created issues.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	Labels []string `json:"labels,omitempty"`

	// Assignees assigns newly created issues to these forge usernames.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	Assignees []string `json:"assignees,omitempty"`

	// DedupeByTitle skips creating a duplicate issue when an open issue with the same title exists.
	// +optional
	DedupeByTitle bool `json:"dedupeByTitle,omitempty"`
}

// WebhookActionConfig configures signed outbound HTTP webhook or CloudEvent action dispatch.
type WebhookActionConfig struct {
	// Enabled permits dispatching signed outbound webhooks or CloudEvents.
	Enabled bool `json:"enabled"`

	// URL is the destination HTTP or HTTPS endpoint for webhook delivery.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`

	// Method is the HTTP method used for delivery. Defaults to POST.
	// +kubebuilder:default="POST"
	// +kubebuilder:validation:Enum=POST;PUT;PATCH
	// +optional
	Method string `json:"method,omitempty"`

	// SecretRef references a same-namespace Secret key used to sign outbound requests with HMAC-SHA256.
	// +optional
	SecretRef *SecretKeyRef `json:"secretRef,omitempty"`

	// HMACHeader sets the HTTP header carrying the HMAC-SHA256 signature. Defaults to X-Faber-Signature-256.
	// +kubebuilder:default="X-Faber-Signature-256"
	// +kubebuilder:validation:MaxLength=128
	// +optional
	HMACHeader string `json:"hmacHeader,omitempty"`

	// CloudEventType sets the CloudEvents ce-type header when emitting structured or binary CloudEvents.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	CloudEventType string `json:"cloudEventType,omitempty"`

	// Headers supplies additional static non-secret HTTP headers included with each request.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Headers map[string]string `json:"headers,omitempty"`
}

// K8sActionOperation enumerates allowlisted read-write Kubernetes operations.
// +kubebuilder:validation:Enum=rollout-restart;scale;delete-pod;cordon;annotate
type K8sActionOperation string

const (
	// K8sActionOperationRolloutRestart restarts a workload controller by patching its pod template annotation.
	K8sActionOperationRolloutRestart K8sActionOperation = "rollout-restart"
	// K8sActionOperationScale adjusts workload replicas within minReplicas and maxReplicas bounds.
	K8sActionOperationScale K8sActionOperation = "scale"
	// K8sActionOperationDeletePod deletes a single target pod so its controller recreates it.
	K8sActionOperationDeletePod K8sActionOperation = "delete-pod"
	// K8sActionOperationCordon marks a Kubernetes node unschedulable.
	K8sActionOperationCordon K8sActionOperation = "cordon"
	// K8sActionOperationAnnotate applies non-sensitive annotations to a target resource.
	K8sActionOperationAnnotate K8sActionOperation = "annotate"
)

// K8sActionConfig configures opt-in, blast-radius-bounded read-write Kubernetes actions.
// Sensitive cluster kinds (Secret, Role, ClusterRole, CustomResourceDefinition, PersistentVolumeClaim)
// are unconditionally forbidden.
// +kubebuilder:validation:XValidation:rule="!has(self.allowedKinds) || self.allowedKinds.all(k, !(k.lowerAscii() in ['secret', 'secrets', 'role', 'roles', 'clusterrole', 'clusterroles', 'customresourcedefinition', 'customresourcedefinitions', 'persistentvolumeclaim', 'persistentvolumeclaims']))",message="allowedKinds must not include forbidden kinds (Secret, Role, ClusterRole, CustomResourceDefinition, or PersistentVolumeClaim)"
// +kubebuilder:validation:XValidation:rule="!self.enabled || (has(self.allowedOperations) && size(self.allowedOperations) > 0 && has(self.allowedNamespaces) && size(self.allowedNamespaces) > 0)",message="when k8sAction.enabled is true, at least one allowedOperations entry and one allowedNamespaces entry must be configured"
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || !has(self.maxReplicas) || self.minReplicas <= self.maxReplicas",message="minReplicas must be less than or equal to maxReplicas"
type K8sActionConfig struct {
	// Enabled activates scoped read-write Kubernetes actions when true.
	Enabled bool `json:"enabled"`

	// AllowedOperations restricts executable Kubernetes operations to this explicit allowlist.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	AllowedOperations []K8sActionOperation `json:"allowedOperations,omitempty"`

	// AllowedNamespaces restricts target resources to these explicit namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	AllowedNamespaces []string `json:"allowedNamespaces,omitempty"`

	// AllowedKinds restricts target Kubernetes resource kinds (for example Deployment, StatefulSet, Pod).
	// Forbidden sensitive kinds are unconditionally rejected by schema validation and runtime guards.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	AllowedKinds []string `json:"allowedKinds,omitempty"`

	// MaxTargets caps the number of Kubernetes objects mutated in a single run. Defaults to 1.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +optional
	MaxTargets int32 `json:"maxTargets,omitempty"`

	// Cooldown enforces a minimum interval between Kubernetes write actions against the same target.
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// MinReplicas sets the lower replica bound permitted for scale operations.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// MaxReplicas sets the upper replica bound permitted for scale operations.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxReplicas *int32 `json:"maxReplicas,omitempty"`
}

// PostCheckFailureAction selects the automated response when post-action verification fails.
// +kubebuilder:validation:Enum=rollback_and_demote;rollback;alert
type PostCheckFailureAction string

const (
	// PostCheckFailureRollbackAndDemote rolls back the action and demotes the profile from AITL to HITL.
	PostCheckFailureRollbackAndDemote PostCheckFailureAction = "rollback_and_demote"
	// PostCheckFailureRollback rolls back the action without changing the profile trust mode.
	PostCheckFailureRollback PostCheckFailureAction = "rollback"
	// PostCheckFailureAlert records the regression and emits an alert without rolling back.
	PostCheckFailureAlert PostCheckFailureAction = "alert"
)

// PostCheckConfig configures post-action verification and automated regression handling.
type PostCheckConfig struct {
	// Enabled activates post-action verification after a write action completes.
	Enabled bool `json:"enabled"`

	// Delay waits after action completion before evaluating recovery checks.
	// +optional
	Delay *metav1.Duration `json:"delay,omitempty"`

	// Timeout bounds total time spent running post-action verification checks.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// Kubernetes verifies recovery against Kubernetes objects using a CEL predicate.
	// +optional
	Kubernetes *K8sPreCheck `json:"kubernetes,omitempty"`

	// HTTP verifies recovery against an HTTP endpoint using a CEL predicate.
	// +optional
	HTTP *HTTPPreCheck `json:"http,omitempty"`

	// Prometheus verifies recovery against a PromQL query using a CEL predicate.
	// +optional
	Prometheus *PrometheusPreCheck `json:"prometheus,omitempty"`

	// OnFailure selects the response when post-action verification fails. Defaults to rollback_and_demote.
	// +kubebuilder:default="rollback_and_demote"
	// +optional
	OnFailure PostCheckFailureAction `json:"onFailure,omitempty"`
}

// ActionProfileSpec defines reusable output action targets, trust gradient settings,
// change freeze windows and post-action verification rules shared across policies in one namespace.
// +kubebuilder:validation:XValidation:rule="!(has(self.trustMode) && self.trustMode == 'Auto' && has(self.k8sAction) && self.k8sAction.enabled && has(self.k8sAction.allowedOperations) && self.k8sAction.allowedOperations.exists(op, op == 'delete-pod' || op == 'cordon'))",message="trustMode Auto is forbidden when k8sAction enables destructive operations (delete-pod or cordon), use Observe, HITL, or AITL instead"
type ActionProfileSpec struct {
	// Default marks this ActionProfile as the namespace-scoped default for
	// MaintenancePolicies that do not set explicit actionProfileRefs.
	// At most one ActionProfile per namespace may set default to true.
	// +optional
	Default bool `json:"default,omitempty"`

	// TrustMode selects the progressive autonomy mode (Observe, HITL, AITL, or Auto). Defaults to HITL.
	// +kubebuilder:default="HITL"
	// +optional
	TrustMode TrustMode `json:"trustMode,omitempty"`

	// ChangeFreeze configures recurring time windows that downgrade or block autonomous actions.
	// +optional
	ChangeFreeze *ChangeFreezeConfig `json:"changeFreeze,omitempty"`

	// OpenPR configures pull request creation, auto-merge, commenting and push-to-PR behavior.
	// +optional
	OpenPR *OpenPRActionConfig `json:"openPR,omitempty"`

	// CreateIssue configures forge issue creation and deduplication.
	// +optional
	CreateIssue *CreateIssueActionConfig `json:"createIssue,omitempty"`

	// Webhook configures signed outbound HTTP webhook or CloudEvent action dispatch.
	// +optional
	Webhook *WebhookActionConfig `json:"webhook,omitempty"`

	// K8sAction configures opt-in scoped read-write Kubernetes actions and blast-radius caps.
	// +optional
	K8sAction *K8sActionConfig `json:"k8sAction,omitempty"`

	// PostCheck configures post-action recovery verification and automated rollback or demotion.
	// +optional
	PostCheck *PostCheckConfig `json:"postCheck,omitempty"`

	// Approvers configures ownership-scoped user and group ACLs and multi-approval
	// controls required to approve WaitingApproval runs using this ActionProfile.
	// +optional
	Approvers *OwnerACLConfig `json:"approvers,omitempty"`
}

// ActionProfileStatus defines the observed state of an ActionProfile.
type ActionProfileStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether the ActionProfile configuration and Secret references are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// TrustStreak counts consecutive approved and regression-free executions using this profile.
	// +optional
	TrustStreak int32 `json:"trustStreak,omitempty"`

	// DemotedAt records when a post-check failure automatically demoted this profile to HITL.
	// +optional
	DemotedAt *metav1.Time `json:"demotedAt,omitempty"`

	// Conditions represent the latest available observations of the profile state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=fap;aprof
// +kubebuilder:printcolumn:name="TrustMode",type="string",JSONPath=".spec.trustMode"
// +kubebuilder:printcolumn:name="Default",type="boolean",JSONPath=".spec.default"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ActionProfile declares reusable output action destinations, trust gradient rules,
// change freeze windows and post-action verification settings within one namespace.
type ActionProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ActionProfileSpec   `json:"spec,omitempty"`
	Status ActionProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ActionProfileList contains a list of ActionProfile.
type ActionProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ActionProfile `json:"items"`
}
