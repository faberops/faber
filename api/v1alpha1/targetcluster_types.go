package v1alpha1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultKubeconfigSecretKey is the default Secret key holding kubeconfig YAML
// when a TargetCluster references a kubeconfig Secret.
const DefaultKubeconfigSecretKey = "kubeconfig"

// TargetClusterEndpoint configures direct Kubernetes API server access
// using a bearer token Secret and an optional custom CA Secret.
// +kubebuilder:validation:XValidation:rule="self.server.startsWith('https://') || self.server.startsWith('http://')",message="endpoint.server must start with https:// or http://"
// +kubebuilder:validation:XValidation:rule="has(self.bearerTokenSecretRef)",message="endpoint.bearerTokenSecretRef is required when endpoint is set"
type TargetClusterEndpoint struct {
	// Server is the Kubernetes API server base URL (must start with https:// or http://).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Server string `json:"server"`

	// CASecretRef references a same-namespace Secret key holding PEM-encoded CA certificate data.
	// +optional
	CASecretRef *SecretKeyRef `json:"caSecretRef,omitempty"`

	// BearerTokenSecretRef references a same-namespace Secret key holding a scoped bearer token.
	// Required when endpoint is configured.
	// +optional
	BearerTokenSecretRef *SecretKeyRef `json:"bearerTokenSecretRef,omitempty"`

	// InsecureSkipTLSVerify disables TLS server certificate verification for lab or dev clusters.
	// +optional
	InsecureSkipTLSVerify bool `json:"insecureSkipTLSVerify,omitempty"`
}

// TargetClusterSpec defines connection credentials and namespace boundaries for a
// remote Kubernetes cluster inspected or operated on by Faber.
// +kubebuilder:validation:XValidation:rule="has(self.kubeconfigSecretRef) != has(self.endpoint)",message="exactly one of kubeconfigSecretRef or endpoint must be set"
type TargetClusterSpec struct {
	// KubeconfigSecretRef references a same-namespace Secret holding kubeconfig YAML
	// (default key kubeconfig). Mutually exclusive with endpoint.
	// +optional
	KubeconfigSecretRef *SecretKeyRef `json:"kubeconfigSecretRef,omitempty"`

	// Endpoint configures direct Kubernetes API server access with a bearer token Secret.
	// Mutually exclusive with kubeconfigSecretRef.
	// +optional
	Endpoint *TargetClusterEndpoint `json:"endpoint,omitempty"`

	// DefaultNamespace sets the default namespace used when queries omit a namespace.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	DefaultNamespace string `json:"defaultNamespace,omitempty"`

	// AllowedNamespaces restricts inspection and actions on this cluster to these namespaces.
	// Empty allows all namespaces permitted by the cluster credentials.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	AllowedNamespaces []string `json:"allowedNamespaces,omitempty"`

	// ReadOnly restricts operations against this TargetCluster to read-only inspection.
	// Defaults to true at runtime when omitted.
	// +optional
	ReadOnly *bool `json:"readOnly,omitempty"`

	// Labels holds arbitrary cluster metadata tags (for example region, env, or tier)
	// used for fleet grouping and routing.
	// +kubebuilder:validation:MaxProperties=20
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// EffectiveReadOnly reports whether this TargetCluster is restricted to read-only access.
// When ReadOnly is omitted (nil), it defaults to true.
func (s TargetClusterSpec) EffectiveReadOnly() bool {
	if s.ReadOnly == nil {
		return true
	}
	return *s.ReadOnly
}

// EffectiveKubeconfigKey returns the kubeconfig Secret key, defaulting to "kubeconfig" when empty.
func (s TargetClusterSpec) EffectiveKubeconfigKey() string {
	if s.KubeconfigSecretRef == nil || strings.TrimSpace(s.KubeconfigSecretRef.Key) == "" {
		return DefaultKubeconfigSecretKey
	}
	return strings.TrimSpace(s.KubeconfigSecretRef.Key)
}

// TargetClusterStatus defines the observed connectivity state of a TargetCluster.
type TargetClusterStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether credentials are valid and the remote API server is reachable.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// KubernetesVersion is the server version reported by the remote cluster discovery endpoint.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// LastCheckedAt records when connectivity to the remote cluster was last verified.
	// +optional
	LastCheckedAt *metav1.Time `json:"lastCheckedAt,omitempty"`

	// Conditions represent the latest available observations of the cluster state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=ftc;tcluster,categories=faber
// +kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".spec.endpoint.server"
// +kubebuilder:printcolumn:name="ReadOnly",type="boolean",JSONPath=".spec.readOnly"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.kubernetesVersion"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// TargetCluster declares connection credentials and namespace boundaries for an
// optional remote Kubernetes cluster within one namespace.
type TargetCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TargetClusterSpec   `json:"spec,omitempty"`
	Status TargetClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TargetClusterList contains a list of TargetCluster.
type TargetClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TargetCluster `json:"items"`
}
