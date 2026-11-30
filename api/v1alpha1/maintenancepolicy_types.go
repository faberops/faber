package v1alpha1

import (
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultApprovalTimeout is the default window a WaitingApproval run waits
// for a human decision before expiring automatically.
const DefaultApprovalTimeout = 24 * time.Hour

// DefaultCircuitOpenCooldown is the default window a per-policy circuit breaker
// stays open before automatically resetting.
const DefaultCircuitOpenCooldown = 6 * time.Hour

// DefaultMaxQueuedRuns is the default per-policy cap on active or queued
// (Pending, Settling, Running, Verifying) RemediationRun objects before
// incoming watch or webhook triggers are dropped.
const DefaultMaxQueuedRuns int32 = 10

const (
	// CorrelationGroupBySignature groups correlated trigger bursts by incident signature.
	CorrelationGroupBySignature = "signature"
	// CorrelationGroupByNamespace groups correlated trigger bursts within the same namespace.
	CorrelationGroupByNamespace = "namespace"
	// CorrelationGroupByOwner groups correlated trigger bursts sharing an owning controller or team.
	CorrelationGroupByOwner = "owner"
	// CorrelationGroupByPolicy groups correlated trigger bursts across one MaintenancePolicy.
	CorrelationGroupByPolicy = "policy"

	// DefaultCorrelationWindow is the default short-window duration for cross-service correlation.
	DefaultCorrelationWindow = 30 * time.Second
	// MaxCorrelationWindow is the maximum allowed correlation window duration.
	MaxCorrelationWindow = 5 * time.Minute
	// DefaultCorrelationGroupBy is the default correlation grouping key.
	DefaultCorrelationGroupBy = CorrelationGroupBySignature
	// DefaultCorrelationMaxGroupSize is the default maximum number of events grouped into one run.
	DefaultCorrelationMaxGroupSize int32 = 20
)

// CorrelationConfig configures short-window cross-service incident correlation that
// groups burst failures across related workloads into a single root-cause run.
// +kubebuilder:validation:XValidation:rule="!has(self.window) || size(self.window) == 0 || (duration(self.window) > duration('0s') && duration(self.window) <= duration('5m'))",message="correlation window must be greater than 0s and at most 5m"
type CorrelationConfig struct {
	// Enabled activates cross-service incident correlation when true.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Window bounds the collection window before flushing a correlated burst into one run.
	// Defaults to 30s at runtime and must not exceed 5m.
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`

	// GroupBy selects the correlation grouping key (signature, namespace, owner, or policy).
	// Defaults to signature at runtime.
	// +kubebuilder:validation:Enum=signature;namespace;owner;policy
	// +optional
	GroupBy string `json:"groupBy,omitempty"`

	// MaxGroupSize caps the maximum number of correlated trigger events absorbed into one run.
	// Defaults to 20 at runtime.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxGroupSize int32 `json:"maxGroupSize,omitempty"`
}

// ModelProtocol selects the LLM HTTP API wire protocol.
// +kubebuilder:validation:Enum=openai;anthropic
type ModelProtocol string

const (
	// ModelProtocolOpenAI uses an OpenAI-compatible Chat Completions or Responses API endpoint.
	ModelProtocolOpenAI ModelProtocol = "openai"
	// ModelProtocolAnthropic uses an Anthropic Messages API endpoint.
	ModelProtocolAnthropic ModelProtocol = "anthropic"
)

// ModelEndpointConfig configures an API-key LLM endpoint (such as LiteLLM).
type ModelEndpointConfig struct {
	// BaseURL is the base HTTP URL for the model API endpoint.
	// +kubebuilder:validation:MinLength=1
	BaseURL string `json:"baseUrl"`

	// Protocol selects the wire protocol (openai or anthropic).
	// +kubebuilder:default="openai"
	// +optional
	Protocol ModelProtocol `json:"protocol,omitempty"`

	// APIKeySecretRef points to the Secret key holding the API key.
	APIKeySecretRef SecretKeyRef `json:"apiKeySecretRef"`
}

// ModelConfig selects models, fallback, verifier and generation parameters.
// Fields left empty inherit from ProfileRef or GitOpsRepository.spec.defaultModelProfileRef.
type ModelConfig struct {
	// ProfileRef references a same-namespace ModelProfile supplying default endpoint,
	// model and limit settings for this policy.
	// +optional
	ProfileRef *LocalObjectRef `json:"profileRef,omitempty"`

	// EndpointRef configures or overrides the LLM API endpoint and credentials.
	// +optional
	EndpointRef *ModelEndpointConfig `json:"endpointRef,omitempty"`

	// Primary is the main model identifier used for the remediation loop.
	// +optional
	Primary string `json:"primary,omitempty"`

	// Fallback is an optional backup model identifier when the primary is unavailable.
	// +optional
	Fallback string `json:"fallback,omitempty"`

	// Verifier is an optional second model used for independent diff verification.
	// +optional
	Verifier string `json:"verifier,omitempty"`

	// DisableVerifier explicitly suppresses any verifier model inherited from a ModelProfile.
	// +optional
	DisableVerifier bool `json:"disableVerifier,omitempty"`

	// ReasoningEffort hints reasoning token effort for reasoning-capable models.
	// +kubebuilder:validation:Enum=none;low;medium;high;xhigh
	// +optional
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	// MaxOutputTokens sets the per-turn output token ceiling (must leave headroom for reasoning tokens).
	// +kubebuilder:validation:Minimum=256
	// +optional
	MaxOutputTokens int32 `json:"maxOutputTokens,omitempty"`
}

// CronConcurrencyPolicy controls overlapping cron executions.
// +kubebuilder:validation:Enum=Allow;Forbid;Replace
type CronConcurrencyPolicy string

const (
	// CronConcurrencyAllow allows concurrent cron runs.
	CronConcurrencyAllow CronConcurrencyPolicy = "Allow"
	// CronConcurrencyForbid skips a new run if the previous one is still active.
	CronConcurrencyForbid CronConcurrencyPolicy = "Forbid"
	// CronConcurrencyReplace cancels the active run and starts a new one.
	CronConcurrencyReplace CronConcurrencyPolicy = "Replace"
)

// CronTrigger schedules periodic runs.
type CronTrigger struct {
	// Schedule is a standard 5-field cron expression.
	// +kubebuilder:validation:MinLength=1
	Schedule string `json:"schedule"`

	// TimeZone is an optional IANA time zone name (for example Europe/Warsaw).
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// ConcurrencyPolicy specifies how to treat concurrent executions of the cron trigger.
	// +kubebuilder:default="Forbid"
	// +optional
	ConcurrencyPolicy CronConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`
}

// WebhookTrigger accepts HTTP webhooks or CloudEvents.
type WebhookTrigger struct {
	// Path is the HTTP path suffix handled by the operator webhook server.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`

	// AuthSecretRef optionally validates incoming webhook signatures or bearer tokens.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// CloudEvent expects CloudEvents v1.0 structured or binary encoding when true.
	// +optional
	CloudEvent bool `json:"cloudEvent,omitempty"`

	// Match is an optional CEL boolean expression filtering incoming events.
	// +optional
	Match string `json:"match,omitempty"`

	// Input is an optional CEL expression transforming the incoming event into run input JSON.
	// +optional
	Input string `json:"input,omitempty"`
}

// KubernetesTrigger watches Kubernetes resources for changes (v0.2).
// +kubebuilder:validation:XValidation:rule="!(self.kind.lowerAscii() == 'secret' && (self.apiVersion == 'v1' || size(self.apiVersion) == 0))",message="kubernetes triggers must not watch core v1 Secret resources"
type KubernetesTrigger struct {
	// APIVersion is the watched resource apiVersion (for example kustomize.toolkit.fluxcd.io/v1).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	APIVersion string `json:"apiVersion"`

	// Kind is the watched resource Kind (for example Kustomization).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Kind string `json:"kind"`

	// Namespaces restricts the watch to specific namespaces. Empty watches all namespaces.
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// LabelSelector filters watched objects by labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Match is an optional CEL boolean expression filtering watched object events.
	// +optional
	Match string `json:"match,omitempty"`

	// Input is an optional CEL expression building run input JSON from the watched object.
	// +optional
	Input string `json:"input,omitempty"`
}

// LogQueryBackend selects the log query API dialect for a LogQueryTrigger.
// +kubebuilder:validation:Enum=victorialogs;loki;http
type LogQueryBackend string

const (
	// LogQueryBackendVictoriaLogs queries a VictoriaLogs LogsQL endpoint.
	LogQueryBackendVictoriaLogs LogQueryBackend = "victorialogs"
	// LogQueryBackendLoki queries a Grafana Loki LogQL endpoint.
	LogQueryBackendLoki LogQueryBackend = "loki"
	// LogQueryBackendHTTP queries a generic JSON HTTP log search endpoint.
	LogQueryBackendHTTP LogQueryBackend = "http"
)

// LogQueryTrigger polls a log backend on an interval and triggers when matching lines meet minMatches.
// +kubebuilder:validation:XValidation:rule="(has(self.query) && size(self.query) > 0) || (has(self.signaturePack) && size(self.signaturePack) > 0)",message="either query or signaturePack must be configured on a logQuery trigger"
type LogQueryTrigger struct {
	// Backend selects the log API dialect (victorialogs, loki, or http).
	Backend LogQueryBackend `json:"backend"`

	// URL is the base HTTP endpoint of the log backend.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`

	// AuthSecretRef optionally supplies authentication credentials for the log backend.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// Query is the LogsQL, LogQL, or HTTP query string executed on each poll.
	// Optional when signaturePack is set.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Query string `json:"query,omitempty"`

	// SignaturePack selects a curated built-in failure-signature pack
	// (for example db-pool-exhausted or tls-cert-expired-in-memory).
	// +kubebuilder:validation:MaxLength=128
	// +optional
	SignaturePack string `json:"signaturePack,omitempty"`

	// Interval sets how frequently the log backend is polled.
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// Window sets the lookback time window evaluated on each poll.
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`

	// MinMatches is the minimum matching log lines required within window to trigger a run.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MinMatches int32 `json:"minMatches,omitempty"`
}

// PodLogTrigger inspects bounded Kubernetes pod logs against RE2 patterns or a signature pack.
// +kubebuilder:validation:XValidation:rule="(has(self.patterns) && size(self.patterns) > 0) || (has(self.signaturePack) && size(self.signaturePack) > 0)",message="either patterns or signaturePack must be configured on a podLog trigger"
type PodLogTrigger struct {
	// Namespaces restricts watched pods to these namespaces. Empty watches permitted namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// LabelSelector selects target pods whose logs are inspected.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Container restricts log inspection to this container name. Empty uses the default container.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Container string `json:"container,omitempty"`

	// Patterns lists RE2 regular expressions matched against log lines.
	// Optional when signaturePack is set.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	// +optional
	Patterns []string `json:"patterns,omitempty"`

	// SignaturePack selects a curated built-in failure-signature pack.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	SignaturePack string `json:"signaturePack,omitempty"`

	// Window sets the rolling time window over which matching log lines are counted.
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`

	// MinMatches is the minimum matching log lines required within window to trigger a run.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MinMatches int32 `json:"minMatches,omitempty"`

	// MaxPods caps the number of pods watched concurrently to bound controller memory.
	// +kubebuilder:default=20
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +optional
	MaxPods int32 `json:"maxPods,omitempty"`
}

// MetricQueryTrigger polls a Prometheus-compatible endpoint and triggers when condition holds.
type MetricQueryTrigger struct {
	// URL is the base HTTP endpoint of the Prometheus-compatible query API.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`

	// AuthSecretRef optionally supplies authentication credentials for the metrics endpoint.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// Query is the PromQL expression evaluated on each poll.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Query string `json:"query"`

	// Interval sets how frequently the metrics endpoint is polled.
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// Condition is a CEL boolean expression evaluated against the query result.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Condition string `json:"condition"`

	// ForDuration requires condition to hold continuously for this duration before triggering a run.
	// +optional
	ForDuration *metav1.Duration `json:"forDuration,omitempty"`
}

// HTTPPollTrigger polls an HTTP JSON or feed endpoint with cursor or ETag state and triggers on CEL matches.
type HTTPPollTrigger struct {
	// URL is the HTTP or HTTPS endpoint to poll.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`

	// AuthSecretRef optionally supplies authentication credentials for the polled endpoint.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// Interval sets how frequently the endpoint is polled.
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// CursorKey is the JSON field or expression identifying seen items for cursor persistence.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	CursorKey string `json:"cursorKey,omitempty"`

	// Filter is an optional CEL boolean expression filtering fetched items before triggering a run.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Filter string `json:"filter,omitempty"`

	// UseETag sends If-None-Match headers and skips unchanged 304 responses when true. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	UseETag *bool `json:"useETag,omitempty"`
}

// TriggerSpec defines one event source for a MaintenancePolicy.
// +kubebuilder:validation:XValidation:rule="has(self.cron) || has(self.webhook) || has(self.kubernetes) || has(self.logQuery) || has(self.podLog) || has(self.metricQuery) || has(self.httpPoll)",message="at least one trigger type (cron, webhook, kubernetes, logQuery, podLog, metricQuery, or httpPoll) must be configured"
type TriggerSpec struct {
	// Name uniquely identifies this trigger within the policy.
	// +optional
	Name string `json:"name,omitempty"`

	// Cron schedules runs on a cron cadence.
	// +optional
	Cron *CronTrigger `json:"cron,omitempty"`

	// Webhook accepts HTTP webhook or CloudEvent payloads.
	// +optional
	Webhook *WebhookTrigger `json:"webhook,omitempty"`

	// Kubernetes watches cluster objects for condition transitions (v0.2).
	// +optional
	Kubernetes *KubernetesTrigger `json:"kubernetes,omitempty"`

	// LogQuery polls a VictoriaLogs, Loki, or HTTP log backend for matching error patterns.
	// +optional
	LogQuery *LogQueryTrigger `json:"logQuery,omitempty"`

	// PodLog inspects bounded Kubernetes pod logs directly against RE2 patterns or a signature pack.
	// +optional
	PodLog *PodLogTrigger `json:"podLog,omitempty"`

	// MetricQuery polls a Prometheus-compatible endpoint and evaluates a CEL threshold condition.
	// +optional
	MetricQuery *MetricQueryTrigger `json:"metricQuery,omitempty"`

	// HTTPPoll polls an HTTP feed or JSON endpoint with ETag and cursor tracking.
	// +optional
	HTTPPoll *HTTPPollTrigger `json:"httpPoll,omitempty"`
}

// K8sPreCheck evaluates a deterministic CEL predicate against Kubernetes objects.
// Core v1 Secret resources are unconditionally forbidden.
// +kubebuilder:validation:XValidation:rule="!(self.kind.lowerAscii() == 'secret' && (self.apiVersion == 'v1' || size(self.apiVersion) == 0))",message="kubernetes preChecks must not inspect core v1 Secret resources"
type K8sPreCheck struct {
	// APIVersion is the target Kubernetes resource apiVersion (for example apps/v1 or v1).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	APIVersion string `json:"apiVersion"`

	// Kind is the target Kubernetes resource Kind (for example Deployment or Pod).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Kind string `json:"kind"`

	// Namespace restricts the query to a single namespace. Empty queries across permitted namespaces.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// LabelSelector filters inspected Kubernetes objects by labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// PassWhen is a CEL boolean expression evaluating true when state is healthy or recovered.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	PassWhen string `json:"passWhen"`
}

// HTTPPreCheck evaluates a deterministic CEL predicate against an HTTP endpoint response.
type HTTPPreCheck struct {
	// URL is the target HTTP or HTTPS endpoint to probe.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`

	// Method is the HTTP method used for the probe. Defaults to GET.
	// +kubebuilder:default="GET"
	// +kubebuilder:validation:Enum=GET;HEAD;POST
	// +optional
	Method string `json:"method,omitempty"`

	// AuthSecretRef optionally supplies authentication credentials for the HTTP probe.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// PassWhen is a CEL boolean expression evaluating true when state is healthy or recovered.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	PassWhen string `json:"passWhen"`
}

// PrometheusPreCheck evaluates a deterministic CEL predicate against a PromQL query result.
type PrometheusPreCheck struct {
	// URL is the base HTTP endpoint of the Prometheus-compatible query API.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`

	// AuthSecretRef optionally supplies authentication credentials for the Prometheus endpoint.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// Query is the PromQL expression executed for this check.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Query string `json:"query"`

	// PassWhen is a CEL boolean expression evaluating true when state is healthy or recovered.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	PassWhen string `json:"passWhen"`
}

// PreCheckSpec defines one deterministic zero-cost check evaluated before waking the LLM.
// +kubebuilder:validation:XValidation:rule="(has(self.kubernetes) ? 1 : 0) + (has(self.http) ? 1 : 0) + (has(self.prometheus) ? 1 : 0) == 1",message="exactly one of kubernetes, http, or prometheus must be configured on a preCheck"
type PreCheckSpec struct {
	// Name uniquely identifies this pre-check within the policy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// Kubernetes checks cluster objects with a deterministic CEL expression.
	// +optional
	Kubernetes *K8sPreCheck `json:"kubernetes,omitempty"`

	// HTTP checks an HTTP endpoint response with a deterministic CEL expression.
	// +optional
	HTTP *HTTPPreCheck `json:"http,omitempty"`

	// Prometheus checks a PromQL query result with a deterministic CEL expression.
	// +optional
	Prometheus *PrometheusPreCheck `json:"prometheus,omitempty"`
}

// ExecutionPolicy controls deduplication, settle windows, cooldowns and concurrency.
type ExecutionPolicy struct {
	// DedupeKey is a CEL expression deriving the deduplication key from the run input.
	// +optional
	DedupeKey string `json:"dedupeKey,omitempty"`

	// SettleWindow waits before starting a run so transient flapping events coalesce.
	// +optional
	SettleWindow *metav1.Duration `json:"settleWindow,omitempty"`

	// Cooldown enforces a minimum interval between completed runs for the same dedupe key.
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// MaxConcurrent limits simultaneous active runs for this policy.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrent int32 `json:"maxConcurrent,omitempty"`

	// MaxRunsPerKey limits total runs executed for a single dedupe key within the cooldown window.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxRunsPerKey int32 `json:"maxRunsPerKey,omitempty"`

	// MaxQueuedRuns caps active or queued (Pending, Settling, Running, Verifying)
	// RemediationRun objects for this policy before new watch or webhook triggers
	// are dropped. Defaults to 10 when unset or zero.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxQueuedRuns int32 `json:"maxQueuedRuns,omitempty"`

	// ApprovalTimeout bounds how long a WaitingApproval run waits for a human decision
	// before expiring automatically. Defaults to 24h when omitted.
	// +optional
	ApprovalTimeout *metav1.Duration `json:"approvalTimeout,omitempty"`

	// MaxConsecutiveFailures opens the per-policy circuit breaker after this many
	// consecutive failed or human-rejected runs. Zero disables the breaker.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxConsecutiveFailures int32 `json:"maxConsecutiveFailures,omitempty"`

	// CircuitOpenCooldown bounds how long a per-policy circuit breaker stays open
	// before automatically resetting. Defaults to 6h when omitted.
	// +kubebuilder:default="6h"
	// +optional
	CircuitOpenCooldown *metav1.Duration `json:"circuitOpenCooldown,omitempty"`

	// RespondToPRFeedback enables automatic bounded follow-up runs when open agent PRs
	// receive CHANGES_REQUESTED reviews or actionable inline review comments.
	// +optional
	RespondToPRFeedback bool `json:"respondToPRFeedback,omitempty"`

	// CloseStalePRs closes an existing open agent PR with an explanatory comment
	// when a subsequent non-dry run for the same dedupe key finishes as noop with zero diff.
	// +optional
	CloseStalePRs bool `json:"closeStalePRs,omitempty"`
}

// RunLimits defines external hard caps enforced by internal/engine/governor.
type RunLimits struct {
	// MaxSteps caps the number of ReAct loop steps per run.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxSteps int32 `json:"maxSteps,omitempty"`

	// MaxInputTokens caps cumulative input tokens per run.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxInputTokens int64 `json:"maxInputTokens,omitempty"`

	// MaxOutputTokens caps cumulative output tokens per run.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxOutputTokens int64 `json:"maxOutputTokens,omitempty"`

	// MaxCostUSD caps cumulative estimated spend in USD as a decimal string (for example "0.10").
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	MaxCostUSD string `json:"maxCostUsd,omitempty"`

	// Timeout bounds total wall-clock execution duration for one run.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// ToolOutputBytes caps inline tool stdout/stderr before spilling full output to the store.
	// +kubebuilder:validation:Minimum=1024
	// +optional
	ToolOutputBytes int32 `json:"toolOutputBytes,omitempty"`
}

// MCPServerConfig declares a Streamable HTTP MCP server and its tool allowlist.
type MCPServerConfig struct {
	// Name identifies this MCP server in tool names and metrics.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// URL is the Streamable HTTP endpoint of the MCP server.
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`

	// AuthSecretRef optionally supplies a bearer token Secret for the MCP server.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`

	// AllowTools restricts callable MCP tools to this allowlist.
	// +optional
	AllowTools []string `json:"allowTools,omitempty"`
}

// K8sReadVerb enumerates read-only Kubernetes API verbs permitted for agent tools.
// +kubebuilder:validation:Enum=get;list;watch
type K8sReadVerb string

const (
	// K8sReadVerbGet allows reading individual Kubernetes objects.
	K8sReadVerbGet K8sReadVerb = "get"
	// K8sReadVerbList allows listing Kubernetes objects.
	K8sReadVerbList K8sReadVerb = "list"
	// K8sReadVerbWatch allows watching Kubernetes objects.
	K8sReadVerbWatch K8sReadVerb = "watch"
)

// K8sToolScope grants scoped read-only Kubernetes inspection access to a policy.
type K8sToolScope struct {
	// APIGroups lists allowed API groups ("" for core).
	APIGroups []string `json:"apiGroups"`

	// Resources lists allowed resource plural names (for example pods, deployments).
	// +kubebuilder:validation:MinItems=1
	Resources []string `json:"resources"`

	// Namespaces scopes reads to specific namespaces. Empty allows all namespaces the operator may read.
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// Verbs restricts Kubernetes access strictly to read-only verbs (get, list, watch).
	// +kubebuilder:default={"get","list"}
	// +optional
	Verbs []K8sReadVerb `json:"verbs,omitempty"`

	// Cluster optionally names a TargetCluster in the same namespace to inspect.
	// Empty targets the local cluster where Faber runs.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Cluster string `json:"cluster,omitempty"`
}

// SandboxToolConfig configures optional Tier 1 ephemeral gvisor sandbox execution.
type SandboxToolConfig struct {
	// Enabled turns on Tier 1 sandbox execution for file editing and offline validation.
	Enabled bool `json:"enabled"`

	// TemplateRef overrides the GitOpsRepository default SandboxTemplate.
	// +optional
	TemplateRef *ObjectRef `json:"templateRef,omitempty"`

	// Timeout bounds sandbox lifetime for one run.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// ValidationCommands overrides or appends validation commands executed inside the sandbox.
	// +optional
	ValidationCommands []string `json:"validationCommands,omitempty"`

	// ValidationProfiles selects built-in deterministic offline validation presets
	// expanded and merged cleanly with ValidationCommands.
	// +optional
	ValidationProfiles []ValidatorProfile `json:"validationProfiles,omitempty"`
}

// CodeModeToolConfig configures hermetic pure-Go Starlark Code Mode execution
// exposing a single run_script tool backed by the policy's authorized read-only tools.
type CodeModeToolConfig struct {
	// Enabled activates Starlark Code Mode when true.
	Enabled bool `json:"enabled"`

	// HideWrappedTools hides individual wrapped read-only tools from the LLM tool list
	// when Code Mode is active. Defaults to true when omitted.
	// +optional
	HideWrappedTools *bool `json:"hideWrappedTools,omitempty"`

	// MaxSteps caps the Starlark bytecode step budget per script execution.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxSteps int64 `json:"maxSteps,omitempty"`

	// Timeout bounds wall-clock execution duration for one script invocation.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// MaxToolCalls caps nested tool invocations made from within a single script.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxToolCalls int32 `json:"maxToolCalls,omitempty"`

	// MaxOutputBytes caps serialized output bytes returned by result() in one script.
	// +kubebuilder:validation:Minimum=256
	// +optional
	MaxOutputBytes int32 `json:"maxOutputBytes,omitempty"`

	// MaxBatchConcurrency caps concurrent tool calls inside a batch() invocation.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +optional
	MaxBatchConcurrency int32 `json:"maxBatchConcurrency,omitempty"`
}

// OCIToolConfig configures read-only OCI registry inspection tools (oci_list_tags and oci_resolve_digest).
// +kubebuilder:validation:XValidation:rule="!has(self.allowedRegistries) || self.allowedRegistries.all(r, !r.contains('*'))",message="allowedRegistries must not contain wildcard entries"
type OCIToolConfig struct {
	// Enabled activates read-only OCI registry tools when true.
	Enabled bool `json:"enabled"`

	// AllowedRegistries is the explicit host allowlist (for example ghcr.io or registry.k8s.io).
	// Wildcards are unconditionally rejected.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	AllowedRegistries []string `json:"allowedRegistries,omitempty"`

	// AuthSecretRef optionally supplies registry pull credentials from a same-namespace Secret.
	// +optional
	AuthSecretRef *SecretKeyRef `json:"authSecretRef,omitempty"`
}

// HTTPFetchToolConfig configures SSRF-guarded read-only HTTP fetch tools.
// +kubebuilder:validation:XValidation:rule="!has(self.allowedHosts) || self.allowedHosts.all(h, !h.contains('*'))",message="allowedHosts must not contain wildcard entries"
type HTTPFetchToolConfig struct {
	// Enabled activates SSRF-guarded read-only HTTP fetch tools when true.
	Enabled bool `json:"enabled"`

	// AllowedHosts is the explicit destination host allowlist. Wildcards are unconditionally rejected.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	AllowedHosts []string `json:"allowedHosts,omitempty"`

	// MaxBytes caps response body bytes read per fetch.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=10485760
	// +optional
	MaxBytes int32 `json:"maxBytes,omitempty"`

	// Timeout bounds wall-clock duration per HTTP fetch request.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// ToolsConfig declares the tools available to a MaintenancePolicy.
type ToolsConfig struct {
	// ProfileRefs references same-namespace ToolProfiles composed in order after
	// repository defaultToolProfileRefs and before inline MCP and Kubernetes tools.
	// +optional
	ProfileRefs []LocalObjectRef `json:"profileRefs,omitempty"`

	// MCP configures external Streamable HTTP MCP tool servers.
	// +optional
	MCP []MCPServerConfig `json:"mcp,omitempty"`

	// Kubernetes configures scoped read-only cluster inspection tools.
	// +optional
	Kubernetes []K8sToolScope `json:"kubernetes,omitempty"`

	// Sandbox configures optional Tier 1 gvisor sandbox execution.
	// +optional
	Sandbox *SandboxToolConfig `json:"sandbox,omitempty"`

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

// DiffPolicyConfig narrows allowed repository edits for one MaintenancePolicy.
type DiffPolicyConfig struct {
	// AllowPaths restricts modified files to matching globs (for example kubernetes/apps/**).
	// +optional
	AllowPaths []string `json:"allowPaths,omitempty"`

	// DenyPaths adds policy-specific forbidden path globs on top of GitOpsRepository guardrails.
	// +optional
	DenyPaths []string `json:"denyPaths,omitempty"`

	// MaxChangedFiles optionally lowers the file count cap for this policy.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxChangedFiles *int32 `json:"maxChangedFiles,omitempty"`

	// MaxChangedLines optionally lowers the changed line cap for this policy.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxChangedLines *int32 `json:"maxChangedLines,omitempty"`

	// RequireValidation requires sandbox validation commands to pass before opening a PR.
	// +kubebuilder:default=true
	// +optional
	RequireValidation *bool `json:"requireValidation,omitempty"`
}

// RouteActionType enumerates deterministic post-run actions.
// +kubebuilder:validation:Enum=OpenPR;Notify;EmitCloudEvent;TriggerPolicy;create_issue;webhook;k8s_action;comment_on_pr;push_to_pr
type RouteActionType string

const (
	// RouteActionOpenPR creates or updates a GitHub pull request from the validated diff.
	RouteActionOpenPR RouteActionType = "OpenPR"
	// RouteActionNotify dispatches a structured notification.
	RouteActionNotify RouteActionType = "Notify"
	// RouteActionEmitCloudEvent emits a CloudEvent describing the completed run.
	RouteActionEmitCloudEvent RouteActionType = "EmitCloudEvent"
	// RouteActionTriggerPolicy creates a follow-up RemediationRun for another policy.
	RouteActionTriggerPolicy RouteActionType = "TriggerPolicy"
	// RouteActionCreateIssue creates or deduplicates a forge issue from the run output.
	RouteActionCreateIssue RouteActionType = "create_issue"
	// RouteActionWebhook dispatches a signed outbound HTTP webhook or CloudEvent action.
	RouteActionWebhook RouteActionType = "webhook"
	// RouteActionK8sAction executes an allowlisted scoped read-write Kubernetes action.
	RouteActionK8sAction RouteActionType = "k8s_action"
	// RouteActionCommentOnPR posts a diagnostic comment on an existing pull request.
	RouteActionCommentOnPR RouteActionType = "comment_on_pr"
	// RouteActionPushToPR pushes validated fix commits onto an existing pull request branch.
	RouteActionPushToPR RouteActionType = "push_to_pr"
)

// RouteRule defines one deterministic CEL post-run routing rule.
type RouteRule struct {
	// Name identifies the route rule.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// When is a CEL boolean expression evaluated against status.output.
	// +kubebuilder:validation:MinLength=1
	When string `json:"when"`

	// Action selects the post-run action to perform when the expression evaluates true.
	Action RouteActionType `json:"action"`

	// Target identifies the destination (for example follow-up policy name or notification sink).
	// +optional
	Target string `json:"target,omitempty"`

	// MaxDepth bounds follow-up policy fan-out depth (capped at 1 to prevent cycles).
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +optional
	MaxDepth int32 `json:"maxDepth,omitempty"`

	// Draft opens new pull requests in draft mode when action is OpenPR.
	// +optional
	Draft bool `json:"draft,omitempty"`

	// Labels applies GitHub labels to pull requests when action is OpenPR.
	// +optional
	Labels []string `json:"labels,omitempty"`

	// RequireApproval pauses the run in WaitingApproval before executing this route
	// so a human can inspect the diff and approve or reject it.
	// +optional
	RequireApproval bool `json:"requireApproval,omitempty"`

	// ActionProfileRef references a same-namespace ActionProfile supplying action settings
	// and trust policy for this route.
	// +optional
	ActionProfileRef *LocalObjectRef `json:"actionProfileRef,omitempty"`

	// TrustMode overrides the effective TrustMode for this route rule.
	// +optional
	TrustMode TrustMode `json:"trustMode,omitempty"`
}

// NotificationTargetType enumerates supported outbound notification sinks.
// +kubebuilder:validation:Enum=webhook;matrix;slack;discord;apprise
type NotificationTargetType string

const (
	// NotificationTargetWebhook posts structured JSON notifications to an HTTP webhook.
	NotificationTargetWebhook NotificationTargetType = "webhook"
	// NotificationTargetMatrix sends formatted room messages via the Matrix Client-Server v3 API.
	NotificationTargetMatrix NotificationTargetType = "matrix"
	// NotificationTargetSlack posts concise Slack mrkdwn notifications to a Slack webhook URL.
	NotificationTargetSlack NotificationTargetType = "slack"
	// NotificationTargetDiscord posts concise markdown notifications to a Discord webhook URL.
	NotificationTargetDiscord NotificationTargetType = "discord"
	// NotificationTargetApprise posts notifications to an Apprise API webhook endpoint.
	NotificationTargetApprise NotificationTargetType = "apprise"
)

// NotificationEvent enumerates lifecycle and route events that trigger outbound notifications.
// +kubebuilder:validation:Enum=waiting_approval;circuit_open;pr_opened;failed;notify
type NotificationEvent string

const (
	// NotificationEventWaitingApproval fires when a run pauses for human approval.
	NotificationEventWaitingApproval NotificationEvent = "waiting_approval"
	// NotificationEventCircuitOpen fires when a global or per-policy circuit breaker trips.
	NotificationEventCircuitOpen NotificationEvent = "circuit_open"
	// NotificationEventPROpened fires when a run opens or updates a pull request.
	NotificationEventPROpened NotificationEvent = "pr_opened"
	// NotificationEventFailed fires when a remediation run finishes in Failed phase.
	NotificationEventFailed NotificationEvent = "failed"
	// NotificationEventNotify fires for deterministic RouteRule actions with action Notify.
	NotificationEventNotify NotificationEvent = "notify"
)

// WebhookAuthMode selects credential delivery for generic webhook notification targets.
// +kubebuilder:validation:Enum=hmac;bearer
type WebhookAuthMode string

const (
	// WebhookAuthModeHMAC signs request bodies with HMAC-SHA256 in X-Faber-Signature-256.
	WebhookAuthModeHMAC WebhookAuthMode = "hmac"
	// WebhookAuthModeBearer sends the secret value in the Authorization Bearer header.
	WebhookAuthModeBearer WebhookAuthMode = "bearer"
)

// NotificationTarget configures one outbound notification destination on a MaintenancePolicy.
type NotificationTarget struct {
	// Name uniquely identifies this notification target within the policy.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Type selects the sink implementation (webhook, matrix, slack, discord or apprise).
	Type NotificationTargetType `json:"type"`

	// URL is the target webhook URL or Matrix homeserver base URL.
	// +optional
	URL string `json:"url,omitempty"`

	// RoomID is the Matrix room identifier when type is matrix.
	// +optional
	RoomID string `json:"roomId,omitempty"`

	// SecretRef references a Secret key in the policy namespace supplying auth credentials
	// (HMAC signing secret or Bearer token for webhook, access token for matrix, or webhook URL/token for chat sinks).
	// +optional
	SecretRef *SecretKeyRef `json:"secretRef,omitempty"`

	// AuthMode selects webhook credential delivery (hmac or bearer, defaults to hmac when secretRef is set).
	// +optional
	AuthMode WebhookAuthMode `json:"authMode,omitempty"`

	// Events lists lifecycle and route events subscribed to this notification target.
	// +optional
	Events []NotificationEvent `json:"events,omitempty"`
}

// PolicyPreset selects a curated built-in MaintenancePolicy template expanded
// before profile resolution, trigger sync, and execution.
// +kubebuilder:validation:Enum=cert-and-secret-watch;flux-failure-fixer;argocd-sync-fixer;ops-hygiene;renovate-cochange-fixer
type PolicyPreset string

const (
	// PolicyPresetCertAndSecretWatch runs a Tier 0 daily audit of ExternalSecrets and cert-manager Certificates.
	PolicyPresetCertAndSecretWatch PolicyPreset = "cert-and-secret-watch"
	// PolicyPresetFluxFailureFixer watches Flux Kustomization and HelmRelease Ready=False failures.
	PolicyPresetFluxFailureFixer PolicyPreset = "flux-failure-fixer"
	// PolicyPresetArgoCDSyncFixer watches Argo CD Application Degraded and Failed sync states.
	PolicyPresetArgoCDSyncFixer PolicyPreset = "argocd-sync-fixer"
	// PolicyPresetOpsHygiene runs a weekly Alertmanager silence hygiene audit.
	PolicyPresetOpsHygiene PolicyPreset = "ops-hygiene"
	// PolicyPresetRenovateCochangeFixer opens draft PRs for failing Renovate dependency updates.
	PolicyPresetRenovateCochangeFixer PolicyPreset = "renovate-cochange-fixer"
)

// IsValid reports whether p is a supported PolicyPreset value.
func (p PolicyPreset) IsValid() bool {
	switch p {
	case PolicyPresetCertAndSecretWatch,
		PolicyPresetFluxFailureFixer,
		PolicyPresetArgoCDSyncFixer,
		PolicyPresetOpsHygiene,
		PolicyPresetRenovateCochangeFixer:
		return true
	default:
		return false
	}
}

// MaintenancePolicySpec defines the desired state of a MaintenancePolicy.
// +kubebuilder:validation:XValidation:rule="!has(self.diffPolicy) || ((!has(self.diffPolicy.maxChangedFiles) || self.diffPolicy.maxChangedFiles <= 1000) && (!has(self.diffPolicy.maxChangedLines) || self.diffPolicy.maxChangedLines <= 50000))",message="diffPolicy maxChangedFiles must be <= 1000 and maxChangedLines must be <= 50000"
// +kubebuilder:validation:XValidation:rule="(has(self.systemPrompt) && size(self.systemPrompt) > 0) || (has(self.preset) && size(self.preset) > 0) || has(self.templateRef)",message="at least one of systemPrompt, preset, or templateRef must be configured"
// +kubebuilder:validation:XValidation:rule="!(has(self.preset) && size(self.preset) > 0 && has(self.templateRef))",message="preset and templateRef cannot both be set on the same MaintenancePolicy"
type MaintenancePolicySpec struct {
	// Preset selects a curated built-in MaintenancePolicy template whose defaults
	// are merged beneath any explicit fields set on this spec.
	// Cannot be combined with templateRef.
	// +optional
	Preset PolicyPreset `json:"preset,omitempty"`

	// TemplateRef references a same-namespace PolicyTemplate whose defaults
	// (including any compiled-in preset on that template) are merged beneath any
	// explicit fields set on this spec. Cannot be combined with preset.
	// +optional
	TemplateRef *LocalObjectRef `json:"templateRef,omitempty"`

	// Suspended pauses automatic triggers for this policy while keeping manual runs possible.
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// RepositoryRef references the target GitOpsRepository in the same namespace.
	// Optional for Tier 0 read-only policies (no sandbox and no OpenPR route) when
	// model.profileRef or model.endpointRef is configured directly.
	// +optional
	RepositoryRef LocalObjectRef `json:"repositoryRef,omitempty,omitzero"`

	// Model configures the LLM endpoint, primary/fallback/verifier models and generation limits.
	// Optional when inherited via GitOpsRepository.spec.defaultModelProfileRef.
	// +optional
	Model ModelConfig `json:"model,omitempty"`

	// Triggers declares cron, webhook/CloudEvents, Kubernetes watch, log, metric, or HTTP poll triggers.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Triggers []TriggerSpec `json:"triggers,omitempty"`

	// PreChecks declares deterministic zero-cost checks evaluated before waking the LLM.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	PreChecks []PreCheckSpec `json:"preChecks,omitempty"`

	// Policy configures deduplication, settle window, cooldown and concurrency limits.
	// +optional
	Policy ExecutionPolicy `json:"policy,omitempty"`

	// Correlation configures short-window cross-service incident correlation grouping burst
	// failures across related workloads into a single root-cause run.
	// +optional
	Correlation *CorrelationConfig `json:"correlation,omitempty"`

	// Limits configures hard execution caps enforced by the engine governor.
	// +optional
	Limits RunLimits `json:"limits,omitempty"`

	// SystemPrompt provides concise task instructions appended after the cached repository standards.
	// Optional when spec.preset is set.
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`

	// Tools configures MCP servers, scoped read-only Kubernetes tools and optional sandbox execution.
	// +optional
	Tools ToolsConfig `json:"tools,omitempty"`

	// DiffPolicy configures allowed and denied paths and validation requirements for proposed changes.
	// +optional
	DiffPolicy *DiffPolicyConfig `json:"diffPolicy,omitempty"`

	// InputSchema is an optional OpenAPI v3 JSON Schema validated before starting a run.
	// +optional
	InputSchema *apiextensionsv1.JSON `json:"inputSchema,omitempty"`

	// OutputSchema is an optional OpenAPI v3 JSON Schema enforced on completion.
	// +optional
	OutputSchema *apiextensionsv1.JSON `json:"outputSchema,omitempty"`

	// Routes declares deterministic CEL post-run routing rules.
	// +optional
	Routes []RouteRule `json:"routes,omitempty"`

	// ActionProfileRefs references same-namespace ActionProfiles supplying output action
	// destinations, trust mode, change freeze windows and post-action verification.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ActionProfileRefs []LocalObjectRef `json:"actionProfileRefs,omitempty"`

	// TrustMode overrides the default progressive autonomy mode for actions in this policy.
	// +optional
	TrustMode TrustMode `json:"trustMode,omitempty"`

	// ShadowMode forces non-mutating Observe execution and captures proposed plans in status.shadowPlan.
	// +optional
	ShadowMode bool `json:"shadowMode,omitempty"`

	// NotificationProfileRefs references same-namespace NotificationProfiles merged
	// after repository defaults and PolicyTemplate notifications and before inline notifications.
	// +optional
	NotificationProfileRefs []LocalObjectRef `json:"notificationProfileRefs,omitempty"`

	// Notifications configures outbound notification sinks for lifecycle alerts and Notify routes.
	// +optional
	Notifications []NotificationTarget `json:"notifications,omitempty"`

	// Owners configures ownership-scoped user and group ACLs and approval controls
	// for approving runs, triggering runs, or changing pause state on this policy.
	// +optional
	Owners *OwnerACLConfig `json:"owners,omitempty"`

	// TargetClusterRefs references TargetCluster resources that this policy may inspect
	// or correlate across alongside the local cluster.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	TargetClusterRefs []ObjectRef `json:"targetClusterRefs,omitempty"`
}

// MaintenancePolicyStatus defines the observed state of a MaintenancePolicy.
type MaintenancePolicyStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether the policy and its referenced repository are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// LastRunTime records when the most recent RemediationRun started.
	// +optional
	LastRunTime *metav1.Time `json:"lastRunTime,omitempty"`

	// ActiveRuns counts currently running RemediationRun objects for this policy.
	// +optional
	ActiveRuns int32 `json:"activeRuns,omitempty"`

	// EffectiveModel is the resolved primary model after applying ModelProfile inheritance.
	// +optional
	EffectiveModel string `json:"effectiveModel,omitempty"`

	// EffectiveVerifier is the resolved verifier model after applying ModelProfile inheritance.
	// +optional
	EffectiveVerifier string `json:"effectiveVerifier,omitempty"`

	// ModelProfile is the name of the ModelProfile applied to this policy, if any.
	// +optional
	ModelProfile string `json:"modelProfile,omitempty"`

	// ActivePreset records the built-in PolicyPreset active on this policy, if any.
	// +optional
	ActivePreset string `json:"activePreset,omitempty"`

	// ActiveTemplate records the PolicyTemplate name active on this policy, if any.
	// +optional
	ActiveTemplate string `json:"activeTemplate,omitempty"`

	// Conditions represent the latest available observations of the policy state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mpolicy;mp
// +kubebuilder:printcolumn:name="Repository",type="string",JSONPath=".spec.repositoryRef.name"
// +kubebuilder:printcolumn:name="Model",type="string",JSONPath=".status.effectiveModel"
// +kubebuilder:printcolumn:name="Suspended",type="boolean",JSONPath=".spec.suspended"
// +kubebuilder:printcolumn:name="Active",type="integer",JSONPath=".status.activeRuns"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// MaintenancePolicy declares one bounded GitOps maintenance job bound to a GitOpsRepository.
type MaintenancePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MaintenancePolicySpec   `json:"spec,omitempty"`
	Status MaintenancePolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MaintenancePolicyList contains a list of MaintenancePolicy.
type MaintenancePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MaintenancePolicy `json:"items"`
}
