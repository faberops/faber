package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// SandboxVariantBase selects the lean base sandbox image (kubeconform, helm, kustomize).
	SandboxVariantBase = "base"
	// SandboxVariantSecurity selects the zero-egress security scanner sandbox variant (trivy, kyverno, pluto).
	SandboxVariantSecurity = "security"
	// SandboxVariantIaC selects the zero-egress infrastructure-as-code sandbox variant (opentofu, tflint).
	SandboxVariantIaC = "iac"
)

// SandboxVariantConfig selects a specialized zero-egress sandbox variant or explicit
// SandboxTemplate reference supplied by a ToolProfile.
type SandboxVariantConfig struct {
	// Variant selects a built-in zero-egress sandbox image variant (base, security, or iac).
	// +kubebuilder:validation:Enum=base;security;iac
	// +optional
	Variant string `json:"variant,omitempty"`

	// TemplateRef explicitly references an agent-sandbox SandboxTemplate overriding the
	// default template name derived from Variant.
	// +optional
	TemplateRef *ObjectRef `json:"templateRef,omitempty"`
}

// ToolProfileSpec defines a reusable set of MCP tool servers and read-only
// Kubernetes inspection scopes shared across MaintenancePolicies in the same namespace.
type ToolProfileSpec struct {
	// Default marks this ToolProfile as the namespace-scoped default for
	// MaintenancePolicies that do not set explicit tool profiles or inherit
	// defaults from a GitOpsRepository. At most one ToolProfile per namespace
	// may set default to true.
	// +optional
	Default bool `json:"default,omitempty"`

	// MCP configures external Streamable HTTP MCP tool servers.
	// +optional
	MCP []MCPServerConfig `json:"mcp,omitempty"`

	// Kubernetes configures scoped read-only cluster inspection tools.
	// Core v1 Secret access is unconditionally forbidden.
	// +optional
	Kubernetes []K8sToolScope `json:"kubernetes,omitempty"`

	// CodeMode configures hermetic Starlark Code Mode wrapping authorized read-only tools.
	// +optional
	CodeMode *CodeModeToolConfig `json:"codeMode,omitempty"`

	// OCI configures SSRF-guarded read-only OCI registry inspection tools.
	// +optional
	OCI *OCIToolConfig `json:"oci,omitempty"`

	// HTTPFetch configures SSRF-guarded read-only HTTP fetch tools.
	// +optional
	HTTPFetch *HTTPFetchToolConfig `json:"httpFetch,omitempty"`

	// Sandbox configures an optional specialized zero-egress sandbox variant or SandboxTemplate
	// inherited by Tier 1 policies referencing this ToolProfile.
	// +optional
	Sandbox *SandboxVariantConfig `json:"sandbox,omitempty"`

	// TargetClusterRefs references TargetCluster resources that read-only inspection
	// scopes in this ToolProfile may query alongside the local cluster.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	TargetClusterRefs []ObjectRef `json:"targetClusterRefs,omitempty"`
}

// ToolProfileStatus defines the observed state of a ToolProfile.
type ToolProfileStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// MCPCount is the number of configured MCP servers in this profile.
	// +optional
	MCPCount int32 `json:"mcpCount,omitempty"`

	// K8sCount is the number of configured Kubernetes read-only scopes in this profile.
	// +optional
	K8sCount int32 `json:"k8sCount,omitempty"`

	// Ready indicates whether all MCP endpoints, auth Secrets and K8s scopes are valid.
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
// +kubebuilder:resource:shortName=tprofile;tprof
// +kubebuilder:printcolumn:name="MCP",type="integer",JSONPath=".status.mcpCount"
// +kubebuilder:printcolumn:name="K8s",type="integer",JSONPath=".status.k8sCount"
// +kubebuilder:printcolumn:name="Default",type="boolean",JSONPath=".spec.default"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ToolProfile declares reusable MCP server and read-only Kubernetes tool scopes
// within one namespace.
type ToolProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ToolProfileSpec   `json:"spec,omitempty"`
	Status ToolProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ToolProfileList contains a list of ToolProfile.
type ToolProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ToolProfile `json:"items"`
}
