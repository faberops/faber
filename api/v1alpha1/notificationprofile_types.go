package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NotificationProfileSpec defines a reusable set of outbound notification
// targets shared across GitOpsRepositories, PolicyTemplates, and
// MaintenancePolicies in the same namespace.
type NotificationProfileSpec struct {
	// Default marks this NotificationProfile as the namespace-scoped default for
	// MaintenancePolicies that do not set explicit notification profiles or
	// inline targets or inherit defaults from a GitOpsRepository. At most one
	// NotificationProfile per namespace may set default to true.
	// +optional
	Default bool `json:"default,omitempty"`

	// Targets configures one or more reusable outbound notification sinks.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Targets []NotificationTarget `json:"targets"`
}

// NotificationProfileStatus defines the observed state of a NotificationProfile.
type NotificationProfileStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether all notification targets and Secret references are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// TargetCount is the number of configured notification targets in this profile.
	// +optional
	TargetCount int32 `json:"targetCount,omitempty"`

	// Conditions represent the latest available observations of the profile state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=fnp
// +kubebuilder:printcolumn:name="Targets",type="integer",JSONPath=".status.targetCount"
// +kubebuilder:printcolumn:name="Default",type="boolean",JSONPath=".spec.default"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NotificationProfile declares reusable outbound notification targets within
// one namespace.
type NotificationProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NotificationProfileSpec   `json:"spec,omitempty"`
	Status NotificationProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NotificationProfileList contains a list of NotificationProfile.
type NotificationProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NotificationProfile `json:"items"`
}
