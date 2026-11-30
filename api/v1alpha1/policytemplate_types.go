package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PolicyTemplateSpec defines a reusable organizational MaintenancePolicy
// template that may optionally extend a compiled-in PolicyPreset.
// +kubebuilder:validation:XValidation:rule="!has(self.diffPolicy) || ((!has(self.diffPolicy.maxChangedFiles) || self.diffPolicy.maxChangedFiles <= 1000) && (!has(self.diffPolicy.maxChangedLines) || self.diffPolicy.maxChangedLines <= 50000))",message="diffPolicy maxChangedFiles must be <= 1000 and maxChangedLines must be <= 50000"
// +kubebuilder:validation:XValidation:rule="(has(self.systemPrompt) && size(self.systemPrompt) > 0) || (has(self.preset) && size(self.preset) > 0)",message="either systemPrompt or preset must be configured"
type PolicyTemplateSpec struct {
	// Description summarizes the purpose of this reusable policy template.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Description string `json:"description,omitempty"`

	// Preset optionally selects a compiled-in PolicyPreset that this template extends.
	// +optional
	Preset PolicyPreset `json:"preset,omitempty"`

	// Model configures default LLM endpoint, profile, model and generation settings.
	// +optional
	Model ModelConfig `json:"model,omitempty"`

	// Triggers declares default cron, webhook/CloudEvents, Kubernetes watch, log, metric, or HTTP poll triggers.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Triggers []TriggerSpec `json:"triggers,omitempty"`

	// PreChecks declares default deterministic zero-cost checks evaluated before waking the LLM.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	PreChecks []PreCheckSpec `json:"preChecks,omitempty"`

	// Policy configures default deduplication, settle window, cooldown and concurrency limits.
	// +optional
	Policy ExecutionPolicy `json:"policy,omitempty"`

	// Correlation configures default short-window cross-service incident correlation
	// for policies using this template.
	// +optional
	Correlation *CorrelationConfig `json:"correlation,omitempty"`

	// Limits configures default hard execution caps enforced by the engine governor.
	// +optional
	Limits RunLimits `json:"limits,omitempty"`

	// SystemPrompt provides default task instructions appended after cached repository standards.
	// Optional when spec.preset is set.
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`

	// Tools configures default MCP servers, scoped read-only Kubernetes tools and optional sandbox execution.
	// +optional
	Tools ToolsConfig `json:"tools,omitempty"`

	// DiffPolicy configures default allowed and denied paths and validation requirements.
	// +optional
	DiffPolicy *DiffPolicyConfig `json:"diffPolicy,omitempty"`

	// InputSchema is an optional default OpenAPI v3 JSON Schema validated before starting a run.
	// +optional
	InputSchema *apiextensionsv1.JSON `json:"inputSchema,omitempty"`

	// OutputSchema is an optional default OpenAPI v3 JSON Schema enforced on completion.
	// +optional
	OutputSchema *apiextensionsv1.JSON `json:"outputSchema,omitempty"`

	// Routes declares default deterministic CEL post-run routing rules.
	// +optional
	Routes []RouteRule `json:"routes,omitempty"`

	// ActionProfileRefs references same-namespace ActionProfiles applied before
	// MaintenancePolicy actionProfileRefs.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ActionProfileRefs []LocalObjectRef `json:"actionProfileRefs,omitempty"`

	// TrustMode configures the default progressive autonomy mode for policies using this template.
	// +optional
	TrustMode TrustMode `json:"trustMode,omitempty"`

	// ShadowMode defaults policies using this template to non-mutating Observe execution.
	// +optional
	ShadowMode bool `json:"shadowMode,omitempty"`

	// NotificationProfileRefs references same-namespace NotificationProfiles applied before
	// template inline notifications and MaintenancePolicy notification settings.
	// +optional
	NotificationProfileRefs []LocalObjectRef `json:"notificationProfileRefs,omitempty"`

	// Notifications configures default inline outbound notification sinks for policies using this template.
	// +optional
	Notifications []NotificationTarget `json:"notifications,omitempty"`

	// Owners configures default ownership-scoped user and group ACLs and approval controls
	// inherited by MaintenancePolicies referencing this template.
	// +optional
	Owners *OwnerACLConfig `json:"owners,omitempty"`
}

// PolicyTemplateStatus defines the observed state of a PolicyTemplate.
type PolicyTemplateStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether the template spec, preset, schemas, CEL expressions and references are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// Conditions represent the latest available observations of the template state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=fpt
// +kubebuilder:printcolumn:name="Preset",type="string",JSONPath=".spec.preset"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// PolicyTemplate declares a reusable organizational MaintenancePolicy template
// within one namespace.
type PolicyTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PolicyTemplateSpec   `json:"spec,omitempty"`
	Status PolicyTemplateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PolicyTemplateList contains a list of PolicyTemplate.
type PolicyTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PolicyTemplate `json:"items"`
}
