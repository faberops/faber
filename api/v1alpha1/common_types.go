package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SecretKeyRef selects a key from a Secret in the same namespace.
type SecretKeyRef struct {
	// Name of the Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key within the Secret data map.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// ConfigMapKeyRef selects a key from a ConfigMap in the same namespace.
type ConfigMapKeyRef struct {
	// Name of the ConfigMap in the same namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key within the ConfigMap data map.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// LocalObjectRef references another object in the same namespace.
type LocalObjectRef struct {
	// Name of the referenced object in the same namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ObjectRef references an object in the same or another namespace.
type ObjectRef struct {
	// Name of the referenced object.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the referenced object. Defaults to the referrer's namespace when omitted.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ProtectedPodSelector identifies workloads whose resource settings or manifests
// are protected from automated reduction (for example GPU pods whose iGPU GTT
// memory is invisible to cgroup metrics).
type ProtectedPodSelector struct {
	// Name is a human-readable identifier for this protection rule.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespaces scopes this rule to specific namespaces. Empty matches all namespaces.
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// WorkloadNames matches deployment, statefulset, daemonset, helmrelease or pod names.
	// +optional
	WorkloadNames []string `json:"workloadNames,omitempty"`

	// LabelSelector matches pods or manifests carrying matching labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// PathPatterns matches repository file path globs belonging to protected workloads.
	// +optional
	PathPatterns []string `json:"pathPatterns,omitempty"`

	// ForbidMemoryReduction prevents lowering memory requests or limits for matching workloads.
	// +kubebuilder:default=true
	// +optional
	ForbidMemoryReduction *bool `json:"forbidMemoryReduction,omitempty"`

	// Reason explains why these workloads are protected.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Reason string `json:"reason,omitempty"`
}
