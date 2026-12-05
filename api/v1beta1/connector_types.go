package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConnectorType classifies a typed external or in-cluster endpoint managed by a Connector.
// +kubebuilder:validation:Enum=llm;prometheus;loki;victorialogs;alertmanager;grafana;pagerduty;slack;matrix;webhook;mcp;hubble;tetragon;oci;datasource
type ConnectorType string

const (
	// ConnectorTypeLLM connects to an OpenAI-compatible or Anthropic LLM endpoint.
	ConnectorTypeLLM ConnectorType = "llm"
	// ConnectorTypePrometheus connects to a Prometheus, Mimir, Thanos, or VictoriaMetrics API.
	ConnectorTypePrometheus ConnectorType = "prometheus"
	// ConnectorTypeLoki connects to a Grafana Loki LogQL endpoint.
	ConnectorTypeLoki ConnectorType = "loki"
	// ConnectorTypeVictoriaLogs connects to a VictoriaLogs LogsQL endpoint.
	ConnectorTypeVictoriaLogs ConnectorType = "victorialogs"
	// ConnectorTypeAlertmanager connects to a Prometheus Alertmanager webhook or API endpoint.
	ConnectorTypeAlertmanager ConnectorType = "alertmanager"
	// ConnectorTypeGrafana connects to Grafana Alerting or Grafana HTTP APIs.
	ConnectorTypeGrafana ConnectorType = "grafana"
	// ConnectorTypePagerDuty connects to PagerDuty webhooks and Events v2 APIs.
	ConnectorTypePagerDuty ConnectorType = "pagerduty"
	// ConnectorTypeSlack connects to Slack notifications and interactive approval callbacks.
	ConnectorTypeSlack ConnectorType = "slack"
	// ConnectorTypeMatrix connects to a Matrix homeserver room for briefs and reactions.
	ConnectorTypeMatrix ConnectorType = "matrix"
	// ConnectorTypeWebhook connects to a generic signed HTTP webhook or CloudEvent endpoint.
	ConnectorTypeWebhook ConnectorType = "webhook"
	// ConnectorTypeMCP connects to a Streamable HTTP Model Context Protocol server.
	ConnectorTypeMCP ConnectorType = "mcp"
	// ConnectorTypeHubble connects to a Cilium Hubble Relay gRPC endpoint for network flow telemetry.
	ConnectorTypeHubble ConnectorType = "hubble"
	// ConnectorTypeTetragon connects to a Cilium Tetragon gRPC endpoint for kernel runtime security events.
	ConnectorTypeTetragon ConnectorType = "tetragon"
	// ConnectorTypeOCI connects to an OCI container or artifact registry or package mirror.
	ConnectorTypeOCI ConnectorType = "oci"
	// ConnectorTypeDatasource connects to a read-only upstream version or metadata datasource
	// (such as github-releases, helm-index, grafana-dashboards, or talos-factory).
	ConnectorTypeDatasource ConnectorType = "datasource"
)

// IsValid reports whether t is a supported ConnectorType.
func (t ConnectorType) IsValid() bool {
	switch t {
	case ConnectorTypeLLM,
		ConnectorTypePrometheus,
		ConnectorTypeLoki,
		ConnectorTypeVictoriaLogs,
		ConnectorTypeAlertmanager,
		ConnectorTypeGrafana,
		ConnectorTypePagerDuty,
		ConnectorTypeSlack,
		ConnectorTypeMatrix,
		ConnectorTypeWebhook,
		ConnectorTypeMCP,
		ConnectorTypeHubble,
		ConnectorTypeTetragon,
		ConnectorTypeOCI,
		ConnectorTypeDatasource:
		return true
	default:
		return false
	}
}

// ConnectorCapability describes what operations an automation may perform over a Connector.
// +kubebuilder:validation:Enum=read;notify;write;trigger
type ConnectorCapability string

const (
	// ConnectorCapabilityRead permits read-only telemetry, model, or tool queries.
	ConnectorCapabilityRead ConnectorCapability = "read"
	// ConnectorCapabilityNotify permits delivering outbound briefs and approval prompts.
	ConnectorCapabilityNotify ConnectorCapability = "notify"
	// ConnectorCapabilityWrite permits mutating external state over the connector.
	ConnectorCapabilityWrite ConnectorCapability = "write"
	// ConnectorCapabilityTrigger permits ingesting alerts or event streams to trigger runs.
	ConnectorCapabilityTrigger ConnectorCapability = "trigger"
)

// ConnectorSpec defines a typed external or in-cluster endpoint, its credential reference,
// allowed capabilities, and non-secret configuration.
// +kubebuilder:validation:XValidation:rule="self.url.startsWith('https://') || self.url.startsWith('http://') || self.url.startsWith('grpc://') || self.url.startsWith('grpcs://') || self.url.startsWith('oci://')",message="url must start with https://, http://, grpc://, grpcs://, or oci://"
type ConnectorSpec struct {
	// Type selects the connector protocol and integration driver.
	Type ConnectorType `json:"type"`

	// URL is the endpoint address for this connector.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`

	// SecretRef references a same-namespace Secret key holding authentication credentials.
	// +optional
	// OpenAI-compatible endpoints that accept anonymous requests can omit this reference.
	SecretRef *SecretKeyRef `json:"secretRef,omitempty"`

	// Capabilities declares which operations (read, notify, write, trigger) this connector allows.
	// +kubebuilder:validation:MaxItems=4
	// +optional
	Capabilities []ConnectorCapability `json:"capabilities,omitempty"`

	// Default marks this Connector as the namespace default for its Type when an
	// Automation does not specify an explicit reference.
	// +optional
	Default bool `json:"default,omitempty"`

	// Config holds optional non-secret type-specific key-value settings (for example protocol,
	// defaultModel, roomId, hmacHeader, or tlsServerName).
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Config map[string]string `json:"config,omitempty"`

	// AllowedTools optionally restricts callable MCP tool names when Type is mcp.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	AllowedTools []string `json:"allowedTools,omitempty"`
}

// EffectiveCapabilities returns the declared capabilities or safe defaults inferred from Type.
func (s ConnectorSpec) EffectiveCapabilities() []ConnectorCapability {
	if len(s.Capabilities) > 0 {
		out := make([]ConnectorCapability, len(s.Capabilities))
		copy(out, s.Capabilities)
		return out
	}
	switch s.Type {
	case ConnectorTypeSlack, ConnectorTypeMatrix:
		return []ConnectorCapability{ConnectorCapabilityNotify}
	case ConnectorTypeAlertmanager, ConnectorTypeGrafana, ConnectorTypePagerDuty, ConnectorTypeTetragon:
		return []ConnectorCapability{ConnectorCapabilityTrigger, ConnectorCapabilityRead}
	case ConnectorTypeWebhook:
		return []ConnectorCapability{ConnectorCapabilityNotify, ConnectorCapabilityTrigger}
	case ConnectorTypeDatasource, ConnectorTypeOCI:
		return []ConnectorCapability{ConnectorCapabilityRead}
	default:
		return []ConnectorCapability{ConnectorCapabilityRead}
	}
}

// ConnectorStatus defines the observed readiness and egress inventory state of a Connector.
type ConnectorStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether credentials and endpoint configuration passed validation.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// ResolvedHost records the normalized host and port derived from spec.url for egress auditing.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	ResolvedHost string `json:"resolvedHost,omitempty"`

	// LastCheckedAt records when connector readiness was last checked.
	// +optional
	LastCheckedAt *metav1.Time `json:"lastCheckedAt,omitempty"`

	// Conditions represent the latest available observations of the connector state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=fconn,categories=faber
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="URL",type="string",JSONPath=".spec.url"
// +kubebuilder:printcolumn:name="Default",type="boolean",JSONPath=".spec.default"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Connector declares a typed external or in-cluster endpoint and its credential reference.
// Listing all Connectors in a cluster provides the complete egress inventory.
type Connector struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ConnectorSpec   `json:"spec,omitempty"`
	Status ConnectorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ConnectorList contains a list of Connector.
type ConnectorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Connector `json:"items"`
}
