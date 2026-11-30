package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelProfileSpec defines reusable LLM endpoint, model selection and default
// execution limit settings shared across MaintenancePolicies in the same namespace.
type ModelProfileSpec struct {
	// Default marks this ModelProfile as the namespace-scoped default for
	// MaintenancePolicies that do not set an explicit model profile or inherit
	// one from a GitOpsRepository. At most one ModelProfile per namespace may
	// set default to true.
	// +optional
	Default bool `json:"default,omitempty"`

	// Endpoint configures the LLM API base URL, wire protocol and API key Secret reference.
	Endpoint ModelEndpointConfig `json:"endpoint"`

	// Primary is the main model identifier used for the remediation loop.
	// +kubebuilder:validation:MinLength=1
	Primary string `json:"primary"`

	// Fallback is an optional backup model identifier used when Primary is unavailable.
	// +optional
	Fallback string `json:"fallback,omitempty"`

	// Verifier is an optional second model identifier used for independent diff verification.
	// +optional
	Verifier string `json:"verifier,omitempty"`

	// ReasoningEffort hints reasoning token effort for reasoning-capable models.
	// +kubebuilder:validation:Enum=none;low;medium;high;xhigh
	// +optional
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	// MaxOutputTokens sets the per-turn output token ceiling.
	// +kubebuilder:default=4096
	// +kubebuilder:validation:Minimum=256
	// +optional
	MaxOutputTokens int32 `json:"maxOutputTokens,omitempty"`

	// DefaultLimits sets default governor limits inherited by policies using this profile.
	// Non-zero fields on MaintenancePolicy.spec.limits override these defaults.
	// +optional
	DefaultLimits *RunLimits `json:"defaultLimits,omitempty"`
}

// ModelProfileStatus defines the observed state of a ModelProfile.
type ModelProfileStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether the endpoint configuration and API key Secret reference are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// Conditions represent the latest available observations of the profile state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mprofile;mprof
// +kubebuilder:printcolumn:name="Primary",type="string",JSONPath=".spec.primary"
// +kubebuilder:printcolumn:name="Verifier",type="string",JSONPath=".spec.verifier"
// +kubebuilder:printcolumn:name="Default",type="boolean",JSONPath=".spec.default"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ModelProfile declares reusable LLM endpoint, model and default limit settings
// within one namespace.
type ModelProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelProfileSpec   `json:"spec,omitempty"`
	Status ModelProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelProfileList contains a list of ModelProfile.
type ModelProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelProfile `json:"items"`
}
