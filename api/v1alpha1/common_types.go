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

// OwnerACLConfig defines ownership-scoped user and group authorization rules
// and multi-approval controls for approving runs, triggering runs, or changing pause state.
type OwnerACLConfig struct {
	// Users lists authorized user identities matched against verified username or email.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Users []string `json:"users,omitempty"`

	// Groups lists authorized group or team identities matched against verified groups.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Groups []string `json:"groups,omitempty"`

	// RequireDistinctApprover requires the user approving a run to differ from the user
	// who triggered it.
	// +optional
	RequireDistinctApprover bool `json:"requireDistinctApprover,omitempty"`

	// MinApprovals sets the minimum number of distinct verified approvals required before
	// executing a mutating action (1 to 5). Defaults to 1 at runtime when omitted.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=5
	// +optional
	MinApprovals int32 `json:"minApprovals,omitempty"`
}

// EffectiveMinApprovals returns MinApprovals when positive, otherwise 1.
func (c OwnerACLConfig) EffectiveMinApprovals() int32 {
	if c.MinApprovals <= 0 {
		return 1
	}
	return c.MinApprovals
}

// ValidatorProfile selects a built-in deterministic offline validation preset
// executed inside Tier 1 gVisor sandboxes.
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

// IsValid reports whether p is a supported ValidatorProfile value.
func (p ValidatorProfile) IsValid() bool {
	switch p {
	case ValidatorProfileKubeconform,
		ValidatorProfileHelmTemplate,
		ValidatorProfileKustomizeBuild,
		ValidatorProfileKyverno,
		ValidatorProfileConftest,
		ValidatorProfileOpenTofu:
		return true
	default:
		return false
	}
}
