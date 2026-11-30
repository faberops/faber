package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
