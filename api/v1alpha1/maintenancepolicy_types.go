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

// TriggerSpec defines one event source for a MaintenancePolicy.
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
// +kubebuilder:validation:Enum=OpenPR;Notify;EmitCloudEvent;TriggerPolicy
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

	// Triggers declares cron, webhook/CloudEvents or Kubernetes watch triggers.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Triggers []TriggerSpec `json:"triggers,omitempty"`

	// Policy configures deduplication, settle window, cooldown and concurrency limits.
	// +optional
	Policy ExecutionPolicy `json:"policy,omitempty"`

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

	// NotificationProfileRefs references same-namespace NotificationProfiles merged
	// after repository defaults and PolicyTemplate notifications and before inline notifications.
	// +optional
	NotificationProfileRefs []LocalObjectRef `json:"notificationProfileRefs,omitempty"`

	// Notifications configures outbound notification sinks for lifecycle alerts and Notify routes.
	// +optional
	Notifications []NotificationTarget `json:"notifications,omitempty"`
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
