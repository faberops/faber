package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AutomationPlaybookSource references an OCI catalog Playbook directly without
// requiring a separate Playbook CustomResource in the cluster.
type AutomationPlaybookSource struct {
	// OCI is the OCI reference to a catalog playbook (for example ghcr.io/faberops/catalog/playbooks/cert-secret-expiry:2).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	OCI string `json:"oci"`

	// Digest optionally pins the exact SHA-256 digest of the OCI playbook artifact.
	// +kubebuilder:validation:Pattern=`^(sha256:[0-9a-f]{64})?$`
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Digest string `json:"digest,omitempty"`
}

// AutomationOverrides allows small per-automation overrides on top of a referenced Playbook.
type AutomationOverrides struct {
	// ModelConnectorRef selects a specific same-namespace llm Connector instead of the namespace default.
	// +optional
	ModelConnectorRef *LocalObjectRef `json:"modelConnectorRef,omitempty"`

	// Model overrides the primary model identifier for this automation.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Model string `json:"model,omitempty"`

	// FallbackModel overrides the fallback model identifier when the primary model fails.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	FallbackModel string `json:"fallbackModel,omitempty"`

	// VerifierModel overrides the independent verifier model used under AITL.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	VerifierModel string `json:"verifierModel,omitempty"`

	// ReasoningEffort hints reasoning token effort for reasoning-capable models.
	// +kubebuilder:validation:Enum=none;low;medium;high;xhigh
	// +optional
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	// MaxOutputTokens sets the per-turn output token ceiling.
	// +kubebuilder:validation:Minimum=256
	// +optional
	MaxOutputTokens int32 `json:"maxOutputTokens,omitempty"`

	// Limits overrides governor caps inherited from the Playbook.
	// +optional
	Limits *RunLimits `json:"limits,omitempty"`

	// Correlation overrides cross-service incident correlation settings.
	// +optional
	Correlation *CorrelationConfig `json:"correlation,omitempty"`

	// DedupeKey overrides the CEL expression deriving run deduplication keys.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	DedupeKey string `json:"dedupeKey,omitempty"`

	// CloseStalePRs closes open agent PRs when a subsequent run resolves to noop with zero diff.
	// +optional
	CloseStalePRs *bool `json:"closeStalePRs,omitempty"`

	// Namespaces scopes Kubernetes inspection targets to these namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// PromptAppend appends short environment-specific instructions to the Playbook prompt.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	PromptAppend string `json:"promptAppend,omitempty"`
}

// AutomationSpec binds a Playbook (by local reference or OCI reference) to parameters,
// target clusters, optional repositories, requested trust level, notification connectors,
// and small overrides.
// +kubebuilder:validation:XValidation:rule="has(self.playbookRef) != (has(self.playbook) && has(self.playbook.oci) && size(self.playbook.oci) > 0)",message="exactly one of playbookRef or playbook.oci must be configured"
type AutomationSpec struct {
	// Suspended pauses automated triggers and scheduled runs when true.
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// PlaybookRef references a same-namespace Playbook CustomResource.
	// Mutually exclusive with playbook.oci.
	// +optional
	PlaybookRef *LocalObjectRef `json:"playbookRef,omitempty"`

	// Playbook references a catalog Playbook directly by OCI URI.
	// Mutually exclusive with playbookRef.
	// +optional
	Playbook *AutomationPlaybookSource `json:"playbook,omitempty"`

	// Parameters supplies key-value template parameters bound into the Playbook.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Parameters map[string]string `json:"parameters,omitempty"`

	// TargetClusters binds remote TargetCluster objects inspected by this automation.
	// Empty targets the local controller cluster.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	TargetClusters []LocalObjectRef `json:"targetClusters,omitempty"`

	// RepositoryRefs binds Repository objects used for pull requests and validation.
	// Optional for read-only Observe workflows or when the Ownership resolver selects the repository.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	RepositoryRefs []LocalObjectRef `json:"repositoryRefs,omitempty"`

	// Trust sets the requested progressive autonomy level for this automation.
	// Effective autonomy is always bounded by the Playbook ceiling, TrustPolicy ceiling,
	// earned trust level, and active runtime freezes or kill switches.
	// +kubebuilder:default="HITL"
	// +optional
	Trust TrustLevel `json:"trust,omitempty"`

	// Notify lists same-namespace Connector references receiving briefs and approval notifications.
	// When omitted, the namespace default notification Connector is used.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Notify []LocalObjectRef `json:"notify,omitempty"`

	// ConnectorRefs optionally pins additional same-namespace Connectors (for example prometheus,
	// mcp, hubble, or tetragon) instead of relying on namespace defaults.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ConnectorRefs []LocalObjectRef `json:"connectorRefs,omitempty"`

	// Memory enables slim FTS5 operational memory recall and capture for this automation.
	// Defaults to false.
	// +optional
	Memory bool `json:"memory,omitempty"`

	// Overrides applies bounded per-automation model, limit, scope, and prompt overrides.
	// +optional
	Overrides *AutomationOverrides `json:"overrides,omitempty"`
}

// ActionTrustStatus tracks evidence-gated earned autonomy per Playbook action on AutomationStatus.
type ActionTrustStatus struct {
	// Action is the Playbook action name tracked by this trust record.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Action string `json:"action"`

	// Earned is the current evidence-gated trust level earned by this action.
	Earned TrustLevel `json:"earned"`

	// Effective is the most recently computed effective trust level for this action.
	// +optional
	Effective TrustLevel `json:"effective,omitempty"`

	// VerifiedCount is the count of post-merge or post-action Verified outcomes within the promotion window.
	// +kubebuilder:validation:Minimum=0
	// +optional
	VerifiedCount int32 `json:"verifiedCount,omitempty"`

	// RevertedCount is the count of Reverted or failed outcomes within the promotion window.
	// +kubebuilder:validation:Minimum=0
	// +optional
	RevertedCount int32 `json:"revertedCount,omitempty"`

	// Precision is the verified precision ratio over the evaluation window as a decimal string (0 to 1).
	// +kubebuilder:validation:Pattern=`^(0(\.[0-9]+)?|1(\.0+)?)?$`
	// +kubebuilder:validation:MaxLength=16
	// +optional
	Precision string `json:"precision,omitempty"`

	// PromotionEligible indicates whether this action satisfies the active TrustPolicy promotion criteria.
	// +optional
	PromotionEligible bool `json:"promotionEligible,omitempty"`

	// LastTransitionAt records when Earned last changed due to promotion or automatic demotion.
	// +optional
	LastTransitionAt *metav1.Time `json:"lastTransitionAt,omitempty"`

	// Reason explains the current earned trust state or last promotion or demotion event.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Reason string `json:"reason,omitempty"`
}

// AutomationStatus defines the observed reconciliation and per-action earned trust state.
type AutomationStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether the referenced Playbook, Connectors, and Repositories resolved cleanly.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// Trust tracks evidence-gated earned autonomy per Playbook action.
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=action
	// +optional
	Trust []ActionTrustStatus `json:"trust,omitempty"`

	// TrustDecision displays the verbatim human-readable outcome of the canonical trust formula.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	TrustDecision string `json:"trustDecision,omitempty"`

	// LastRunName records the name of the most recent AutomationRun created for this Automation.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	LastRunName string `json:"lastRunName,omitempty"`

	// LastRunAt records when the most recent AutomationRun started.
	// +optional
	LastRunAt *metav1.Time `json:"lastRunAt,omitempty"`

	// ActiveRuns counts currently in-flight AutomationRuns for this Automation.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ActiveRuns int32 `json:"activeRuns,omitempty"`

	// Conditions represent the latest available observations of the automation state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=fauto,categories=faber
// +kubebuilder:printcolumn:name="Trust",type="string",JSONPath=".spec.trust"
// +kubebuilder:printcolumn:name="Suspended",type="boolean",JSONPath=".spec.suspended"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Decision",type="string",JSONPath=".status.trustDecision"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Automation binds a Playbook to target clusters, optional repositories, notification
// connectors, requested trust level, and evidence-gated earned trust state.
type Automation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AutomationSpec   `json:"spec,omitempty"`
	Status AutomationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AutomationList contains a list of Automation.
type AutomationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Automation `json:"items"`
}
