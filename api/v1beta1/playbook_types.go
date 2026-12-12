package v1beta1

import (
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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

// CronTrigger schedules periodic playbook runs.
type CronTrigger struct {
	// Schedule is a standard 5-field cron expression.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Schedule string `json:"schedule"`

	// TimeZone is an optional IANA time zone name (for example Europe/Warsaw).
	// +kubebuilder:validation:MaxLength=64
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// ConcurrencyPolicy specifies how to treat concurrent executions of the cron trigger.
	// +kubebuilder:default="Forbid"
	// +optional
	ConcurrencyPolicy CronConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`
}

// PRTriggerControls configures how a webhook trigger reacts to pull request events.
type PRTriggerControls struct {
	// Settle debounces burst pushes and rebases before a run starts. Defaults to 15m.
	// +kubebuilder:default="15m"
	// +optional
	Settle *metav1.Duration `json:"settle,omitempty"`

	// MaxRunsPerPR caps how many runs a single pull request may start. Zero means unlimited.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=50
	// +optional
	MaxRunsPerPR *int32 `json:"maxRunsPerPR,omitempty"`

	// CommentCommands lists comment commands that may trigger a run on demand
	// (for example "@faberops-bot review" or "@faberops-bot fix").
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern=`^@[a-z0-9-]+ [a-z0-9-]+$`
	// +optional
	CommentCommands []string `json:"commentCommands,omitempty"`

	// PostSkippedStatus posts a skipped commit status when a pull request is excluded
	// by a pre-check so branch protection checks stay clear.
	// +optional
	PostSkippedStatus bool `json:"postSkippedStatus,omitempty"`

	// CommitStatusContext is the commit status context used for review statuses. Defaults to faber/review.
	// +kubebuilder:default="faber/review"
	// +kubebuilder:validation:MaxLength=128
	// +optional
	CommitStatusContext string `json:"commitStatusContext,omitempty"`
}

// DefaultPRSettleDuration is the default debounce window for PR webhook triggers.
const DefaultPRSettleDuration = 15 * time.Minute

// DefaultMaxRunsPerPR is the default run cap per pull request when MaxRunsPerPR is nil.
const DefaultMaxRunsPerPR int32 = 3

// DefaultCommitStatusContext is the default GitHub/forge commit status context for PR reviews.
const DefaultCommitStatusContext = "faber/review"

// EffectiveSettle returns the configured settle duration or DefaultPRSettleDuration when nil.
func (c *PRTriggerControls) EffectiveSettle() time.Duration {
	if c == nil || c.Settle == nil {
		return DefaultPRSettleDuration
	}
	return c.Settle.Duration
}

// EffectiveMaxRunsPerPR returns the configured run cap per PR (0 means unlimited) or DefaultMaxRunsPerPR when nil.
func (c *PRTriggerControls) EffectiveMaxRunsPerPR() int32 {
	if c == nil || c.MaxRunsPerPR == nil {
		return DefaultMaxRunsPerPR
	}
	return *c.MaxRunsPerPR
}

// EffectiveCommitStatusContext returns the configured commit status context or DefaultCommitStatusContext.
func (c *PRTriggerControls) EffectiveCommitStatusContext() string {
	if c == nil || strings.TrimSpace(c.CommitStatusContext) == "" {
		return DefaultCommitStatusContext
	}
	return strings.TrimSpace(c.CommitStatusContext)
}

// WebhookTrigger accepts HTTP webhooks or CloudEvents routed through a Connector or path.
type WebhookTrigger struct {
	// Path is the HTTP path suffix handled by the operator webhook server.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Path string `json:"path"`

	// ConnectorRef optionally binds an alert or webhook Connector for signature verification.
	// +optional
	ConnectorRef *LocalObjectRef `json:"connectorRef,omitempty"`

	// CloudEvent expects CloudEvents v1.0 structured or binary encoding when true.
	// +optional
	CloudEvent bool `json:"cloudEvent,omitempty"`

	// Match is an optional CEL boolean expression filtering incoming events.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Match string `json:"match,omitempty"`

	// Input is an optional CEL expression transforming the incoming event into run input JSON.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Input string `json:"input,omitempty"`

	// PullRequest configures pull request trigger controls such as settle window,
	// run cap per pull request, and comment commands.
	// +optional
	PullRequest *PRTriggerControls `json:"pullRequest,omitempty"`
}

// KubernetesTrigger watches Kubernetes resources for condition transitions.
// Core v1 Secret resources are unconditionally forbidden.
// +kubebuilder:validation:XValidation:rule="!(self.kind.lowerAscii() in ['secret', 'secrets'] && (!self.apiVersion.contains('/') || self.apiVersion.startsWith('/')))",message="kubernetes triggers must not watch core v1 Secret resources"
type KubernetesTrigger struct {
	// APIVersion is the watched resource apiVersion (for example kustomize.toolkit.fluxcd.io/v1).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	APIVersion string `json:"apiVersion"`

	// Kind is the watched resource Kind (for example Kustomization or Pod).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Kind string `json:"kind"`

	// Namespaces restricts the watch to specific namespaces. Empty watches permitted namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// LabelSelector filters watched objects by labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Match is an optional CEL boolean expression filtering watched object events.
	// object (also event.object) is the watched Kubernetes object.
	// event.type is "Added", "Modified", or "Deleted", and event.oldObject holds
	// the previous object on modification or null otherwise. event.initialList is true
	// for Added events replayed for objects that already existed when the watch started,
	// for example after a controller restart. headers and pr are empty for watches.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Match string `json:"match,omitempty"`

	// Input is an optional CEL expression building run input JSON using the same bindings as match.
	// If omitted, the event envelope is used as the run input.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Input string `json:"input,omitempty"`
}

// ConnectorTrigger subscribes to alerts, flows, log queries, or metric queries via a typed Connector.
type ConnectorTrigger struct {
	// ConnectorType identifies the connector driver type (for example alertmanager, prometheus, loki, hubble, tetragon).
	ConnectorType ConnectorType `json:"connectorType"`

	// ConnectorRef optionally pins a specific same-namespace Connector rather than the namespace default.
	// +optional
	ConnectorRef *LocalObjectRef `json:"connectorRef,omitempty"`

	// Query is an optional LogsQL, LogQL, PromQL, or flow filter expression.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Query string `json:"query,omitempty"`

	// SignaturePack selects a curated catalog failure-signature pack name.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	SignaturePack string `json:"signaturePack,omitempty"`

	// Condition is an optional CEL boolean expression evaluated against polled results or incoming events.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Condition string `json:"condition,omitempty"`

	// Interval sets how frequently polling connectors are queried.
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// Window sets the lookback window evaluated on each poll.
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`

	// MinMatches sets the minimum matching entries required within Window to trigger a run.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MinMatches int32 `json:"minMatches,omitempty"`
}

// DependencyManager identifies a deterministic zero-cost dependency extractor.
// +kubebuilder:validation:Enum=flux-oci;flux-helm;helm-chart;k8s-image;dockerfile;github-actions;inline-annotations;mise;aqua;grafana-dashboard;talos;gomod;npm
type DependencyManager string

const (
	// DependencyManagerFluxOCI extracts Flux OCIRepository tag, semver, and digest pins.
	DependencyManagerFluxOCI DependencyManager = "flux-oci"
	// DependencyManagerFluxHelm extracts Flux HelmRelease chart references paired with HelmRepository sources.
	DependencyManagerFluxHelm DependencyManager = "flux-helm"
	// DependencyManagerHelmChart extracts Helm Chart.yaml versions and chart dependencies.
	DependencyManagerHelmChart DependencyManager = "helm-chart"
	// DependencyManagerK8sImage extracts container images from HelmRelease values and Kubernetes workloads.
	DependencyManagerK8sImage DependencyManager = "k8s-image"
	// DependencyManagerDockerfile extracts base images from Dockerfile FROM instructions.
	DependencyManagerDockerfile DependencyManager = "dockerfile"
	// DependencyManagerGitHubActions extracts SHA-pinned GitHub Actions workflow references.
	DependencyManagerGitHubActions DependencyManager = "github-actions"
	// DependencyManagerInlineAnnotations extracts inline renovate and faber annotation comments.
	DependencyManagerInlineAnnotations DependencyManager = "inline-annotations"
	// DependencyManagerMise extracts pinned tool versions from mise.toml files.
	DependencyManagerMise DependencyManager = "mise"
	// DependencyManagerAqua extracts pinned tool packages from aqua YAML manifests.
	DependencyManagerAqua DependencyManager = "aqua"
	// DependencyManagerGrafanaDashboard extracts Grafana dashboard gnetId and revision pins.
	DependencyManagerGrafanaDashboard DependencyManager = "grafana-dashboard"
	// DependencyManagerTalos extracts Talos Linux and Kubernetes version references.
	DependencyManagerTalos DependencyManager = "talos"
	// DependencyManagerGoMod extracts direct Go module dependencies from go.mod files.
	DependencyManagerGoMod DependencyManager = "gomod"
	// DependencyManagerNPM extracts direct npm dependencies from package.json files.
	DependencyManagerNPM DependencyManager = "npm"
)

// AllDependencyManagers returns all supported DependencyManager values in deterministic order.
func AllDependencyManagers() []DependencyManager {
	return []DependencyManager{
		DependencyManagerFluxOCI,
		DependencyManagerFluxHelm,
		DependencyManagerHelmChart,
		DependencyManagerK8sImage,
		DependencyManagerDockerfile,
		DependencyManagerGitHubActions,
		DependencyManagerInlineAnnotations,
		DependencyManagerMise,
		DependencyManagerAqua,
		DependencyManagerGrafanaDashboard,
		DependencyManagerTalos,
		DependencyManagerGoMod,
		DependencyManagerNPM,
	}
}

// MinimumReleaseAgeConfig defines default and per-update-type soak windows before
// proposing a newly observed release for upgrade.
type MinimumReleaseAgeConfig struct {
	// Default is the fallback soak duration when no update-type override is configured.
	// +optional
	Default *metav1.Duration `json:"default,omitempty"`

	// Digest overrides the soak duration for digest-only updates.
	// +optional
	Digest *metav1.Duration `json:"digest,omitempty"`

	// Patch overrides the soak duration for patch version updates.
	// +optional
	Patch *metav1.Duration `json:"patch,omitempty"`

	// Minor overrides the soak duration for minor version updates.
	// +optional
	Minor *metav1.Duration `json:"minor,omitempty"`

	// Major overrides the soak duration for major version updates.
	// +optional
	Major *metav1.Duration `json:"major,omitempty"`
}

// EffectiveForUpdateType returns the configured soak duration for updateType
// (digest, patch, minor, or major), falling back to Default or zero when unset.
func (c *MinimumReleaseAgeConfig) EffectiveForUpdateType(updateType string) time.Duration {
	if c == nil {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(updateType)) {
	case "digest":
		if c.Digest != nil {
			return c.Digest.Duration
		}
	case "patch":
		if c.Patch != nil {
			return c.Patch.Duration
		}
	case "minor":
		if c.Minor != nil {
			return c.Minor.Duration
		}
	case "major":
		if c.Major != nil {
			return c.Major.Duration
		}
	}
	if c.Default != nil {
		return c.Default.Duration
	}
	return 0
}

// DefaultDependencyGroupMinimumSize is the default minimum member count for a lockstep group.
const DefaultDependencyGroupMinimumSize int32 = 1

// DependencyGroup combines related packages into a single lockstep upgrade unit.
// +kubebuilder:validation:XValidation:rule="(has(self.matchPackages) && size(self.matchPackages) > 0) || (has(self.patterns) && size(self.patterns) > 0)",message="dependency group must specify at least one matchPackages or patterns entry"
type DependencyGroup struct {
	// Name uniquely identifies this lockstep dependency group.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// MatchPackages lists exact package names or glob patterns belonging to this group.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	MatchPackages []string `json:"matchPackages,omitempty"`

	// Patterns lists Go regular expressions matching package names belonging to this group.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Patterns []string `json:"patterns,omitempty"`

	// MinimumGroupSize requires at least this many group members to have eligible updates
	// before opening a lockstep upgrade pull request. Zero disables the threshold.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	// +optional
	MinimumGroupSize *int32 `json:"minimumGroupSize,omitempty"`
}

// EffectiveMinimumGroupSize returns MinimumGroupSize (0 disables the threshold) or
// DefaultDependencyGroupMinimumSize when nil.
func (g DependencyGroup) EffectiveMinimumGroupSize() int32 {
	if g.MinimumGroupSize == nil {
		return DefaultDependencyGroupMinimumSize
	}
	return *g.MinimumGroupSize
}

// Default constants for DependencyScanTrigger fields when omitted.
const (
	DefaultDependencyScanInterval       = 6 * time.Hour
	DefaultMaxConcurrentPRs       int32 = 10
	DefaultFanOutThreshold        int32 = 3
	DefaultCanaryCount            int32 = 1
)

// DependencyScanTrigger schedules periodic zero-cost dependency scanning and deterministic
// soak, lockstep, and fan-out upgrade planning.
type DependencyScanTrigger struct {
	// Interval sets how frequently the repository is scanned for dependency updates. Defaults to 6h.
	// +kubebuilder:default="6h"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// Managers restricts scanning to the listed extractors. Empty enables all managers.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Managers []DependencyManager `json:"managers,omitempty"`

	// MinimumReleaseAge defines default and per-update-type soak windows before proposing updates.
	// +optional
	MinimumReleaseAge *MinimumReleaseAgeConfig `json:"minimumReleaseAge,omitempty"`

	// Groups combines related packages into lockstep upgrade units.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Groups []DependencyGroup `json:"groups,omitempty"`

	// ProtectedPaths lists repository path globs whose updates require escalation and human review.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	ProtectedPaths []string `json:"protectedPaths,omitempty"`

	// IgnorePatterns lists Go regular expressions excluding matching packages from upgrades.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	IgnorePatterns []string `json:"ignorePatterns,omitempty"`

	// MaxConcurrentPRs limits open upgrade pull requests for non-terminal runs, including approved merges being retried. Zero means unlimited.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=200
	// +optional
	MaxConcurrentPRs *int32 `json:"maxConcurrentPRs,omitempty"`

	// FanOutThreshold sets the affected release count at or above which shared chart updates
	// split into canary and bulk rollout waves. Zero disables fan-out splitting.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	FanOutThreshold *int32 `json:"fanOutThreshold,omitempty"`

	// CanaryCount sets how many affected releases enter Wave 1 when fan-out splitting triggers.
	// Zero disables the canary wave.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=50
	// +optional
	CanaryCount *int32 `json:"canaryCount,omitempty"`
}

// EffectiveInterval returns the configured scan interval or DefaultDependencyScanInterval when nil.
func (t *DependencyScanTrigger) EffectiveInterval() time.Duration {
	if t == nil || t.Interval == nil || t.Interval.Duration <= 0 {
		return DefaultDependencyScanInterval
	}
	return t.Interval.Duration
}

// EffectiveMaxConcurrentPRs returns the configured open PR cap (0 means unlimited) or DefaultMaxConcurrentPRs when nil.
func (t *DependencyScanTrigger) EffectiveMaxConcurrentPRs() int32 {
	if t == nil || t.MaxConcurrentPRs == nil {
		return DefaultMaxConcurrentPRs
	}
	return *t.MaxConcurrentPRs
}

// EffectiveFanOutThreshold returns the configured fan-out wave threshold (0 disables splitting) or DefaultFanOutThreshold when nil.
func (t *DependencyScanTrigger) EffectiveFanOutThreshold() int32 {
	if t == nil || t.FanOutThreshold == nil {
		return DefaultFanOutThreshold
	}
	return *t.FanOutThreshold
}

// EffectiveCanaryCount returns the configured Wave 1 canary count (0 disables canary wave) or DefaultCanaryCount when nil.
func (t *DependencyScanTrigger) EffectiveCanaryCount() int32 {
	if t == nil || t.CanaryCount == nil {
		return DefaultCanaryCount
	}
	return *t.CanaryCount
}

// PlaybookTrigger defines one event source declared by a Playbook.
// +kubebuilder:validation:XValidation:rule="(has(self.cron) ? 1 : 0) + (has(self.webhook) ? 1 : 0) + (has(self.kubernetes) ? 1 : 0) + (has(self.connector) ? 1 : 0) + (has(self.dependencyScan) ? 1 : 0) == 1",message="exactly one trigger type (cron, webhook, kubernetes, connector, or dependencyScan) must be configured"
type PlaybookTrigger struct {
	// Name uniquely identifies this trigger within the playbook.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Name string `json:"name,omitempty"`

	// Cron schedules runs on a cron cadence.
	// +optional
	Cron *CronTrigger `json:"cron,omitempty"`

	// Webhook accepts HTTP webhook or CloudEvent payloads.
	// +optional
	Webhook *WebhookTrigger `json:"webhook,omitempty"`

	// Kubernetes watches cluster objects for condition transitions.
	// +optional
	Kubernetes *KubernetesTrigger `json:"kubernetes,omitempty"`

	// Connector triggers runs from a typed telemetry, alert, or eBPF Connector.
	// +optional
	Connector *ConnectorTrigger `json:"connector,omitempty"`

	// DependencyScan schedules periodic zero-cost dependency scanning and upgrade planning.
	// +optional
	DependencyScan *DependencyScanTrigger `json:"dependencyScan,omitempty"`
}

// K8sPreCheck evaluates a deterministic CEL predicate against Kubernetes objects.
// Core v1 Secret resources are unconditionally forbidden.
// +kubebuilder:validation:XValidation:rule="!(self.kind.lowerAscii() in ['secret', 'secrets'] && (!self.apiVersion.contains('/') || self.apiVersion.startsWith('/')))",message="kubernetes preChecks must not inspect core v1 Secret resources"
type K8sPreCheck struct {
	// APIVersion is the target Kubernetes resource apiVersion.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	APIVersion string `json:"apiVersion"`

	// Kind is the target Kubernetes resource Kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Kind string `json:"kind"`

	// Namespace restricts the query to a single namespace.
	// +kubebuilder:validation:MaxLength=63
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

// ConnectorPreCheck evaluates a deterministic zero-cost check through a typed Connector
// (such as Prometheus PromQL, Hubble flow verification, or HTTP status check).
type ConnectorPreCheck struct {
	// ConnectorType identifies the connector driver type used for the check.
	ConnectorType ConnectorType `json:"connectorType"`

	// ConnectorRef optionally selects a specific Connector in the same namespace.
	// +optional
	ConnectorRef *LocalObjectRef `json:"connectorRef,omitempty"`

	// Query holds the connector-specific query or path evaluated by the check.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Query string `json:"query"`

	// PassWhen is a CEL boolean expression evaluating true when state is healthy or recovered.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	PassWhen string `json:"passWhen"`
}

// PlaybookPreCheck defines one deterministic zero-cost check evaluated before invoking the LLM
// and reused during post-merge verification.
// +kubebuilder:validation:XValidation:rule="(has(self.kubernetes) ? 1 : 0) + (has(self.connector) ? 1 : 0) == 1",message="exactly one of kubernetes or connector must be configured on a preCheck"
type PlaybookPreCheck struct {
	// Name uniquely identifies this pre-check within the playbook.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// Kubernetes checks cluster objects with a deterministic CEL expression.
	// +optional
	Kubernetes *K8sPreCheck `json:"kubernetes,omitempty"`

	// Connector checks telemetry or endpoint health through a typed Connector.
	// +optional
	Connector *ConnectorPreCheck `json:"connector,omitempty"`
}

// BlastRadius defines deterministic mutation boundaries declared in a Playbook action contract.
// Sensitive cluster kinds are unconditionally rejected by schema validation and controller refusal rules.
// +kubebuilder:validation:XValidation:rule="!has(self.kinds) || self.kinds.all(k, !(k.lowerAscii() in ['secret', 'secrets', 'role', 'roles', 'clusterrole', 'clusterroles', 'rolebinding', 'rolebindings', 'clusterrolebinding', 'clusterrolebindings', 'customresourcedefinition', 'customresourcedefinitions', 'persistentvolumeclaim', 'persistentvolumeclaims', 'networkpolicy', 'networkpolicies', 'validatingwebhookconfiguration', 'mutatingwebhookconfiguration', 'nodepool', 'nodepools']))",message="blastRadius.kinds must not include sensitive controller-refused kinds"
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || !has(self.maxReplicas) || self.minReplicas <= self.maxReplicas",message="minReplicas must be less than or equal to maxReplicas"
type BlastRadius struct {
	// Kinds lists allowed Kubernetes resource kinds for k8s_action writes.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	Kinds []string `json:"kinds,omitempty"`

	// Verbs lists allowed Kubernetes write verbs or operations.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=32
	// +optional
	Verbs []string `json:"verbs,omitempty"`

	// Namespaces restricts target Kubernetes objects to these namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// MaxObjects caps the number of Kubernetes objects mutated in a single run.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +optional
	MaxObjects int32 `json:"maxObjects,omitempty"`

	// MinReplicas sets the lower replica bound permitted for scale operations.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// MaxReplicas sets the upper replica bound permitted for scale operations.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxReplicas *int32 `json:"maxReplicas,omitempty"`

	// MaxReplicaDelta caps the maximum replica change per action invocation.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxReplicaDelta int32 `json:"maxReplicaDelta,omitempty"`

	// Paths lists allowed repository path globs for Git diff actions.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Paths []string `json:"paths,omitempty"`

	// MaxFiles caps the maximum number of files modified in a single PR.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	MaxFiles int32 `json:"maxFiles,omitempty"`

	// MaxLines caps the total added and removed lines in a single PR.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	// +optional
	MaxLines int32 `json:"maxLines,omitempty"`

	// Fields optionally restricts which Kubernetes objects and field paths a Git diff may modify.
	// When non-empty, every changed object in every modified manifest must match at least one rule
	// and only fields under its allowedPaths may change.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Fields []FieldAllowRule `json:"fields,omitempty"`
}

// FieldAllowRule restricts which fields of matching Kubernetes objects a Git diff may touch.
type FieldAllowRule struct {
	// Kind matches the Kubernetes object kind (for example "Deployment" or "StatefulSet").
	// Empty matches any kind.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Kind string `json:"kind,omitempty"`

	// Namespace matches metadata.namespace (empty matches any namespace).
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name matches metadata.name (empty matches any name).
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Name string `json:"name,omitempty"`

	// AllowedPaths lists field paths permitted to change on the matched object, such as
	// "spec.template.spec.containers[name=app].resources.limits.cpu" or
	// "metadata.annotations.cert-manager.io/inject-ca-from".
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	AllowedPaths []string `json:"allowedPaths"`
}

// PostCheckFailureAction selects the automated response when post-action verification fails.
// +kubebuilder:validation:Enum=rollback_and_demote;rollback;alert
type PostCheckFailureAction string

const (
	// PostCheckFailureRollbackAndDemote rolls back the mutation and triggers automatic trust demotion.
	PostCheckFailureRollbackAndDemote PostCheckFailureAction = "rollback_and_demote"
	// PostCheckFailureRollback rolls back the mutation without changing earned trust.
	PostCheckFailureRollback PostCheckFailureAction = "rollback"
	// PostCheckFailureAlert records the regression and alerts without rolling back.
	PostCheckFailureAlert PostCheckFailureAction = "alert"
)

// ActionRollback defines the snapshot and post-action verification contract for an action.
type ActionRollback struct {
	// Snapshot captures a pre-mutation resource snapshot before executing a k8s_action.
	// +kubebuilder:default=true
	// +optional
	Snapshot *bool `json:"snapshot,omitempty"`

	// PostCheckDelay waits after action completion before evaluating recovery checks.
	// +optional
	PostCheckDelay *metav1.Duration `json:"postCheckDelay,omitempty"`

	// PostCheckTimeout bounds total time spent running post-action verification checks.
	// +optional
	PostCheckTimeout *metav1.Duration `json:"postCheckTimeout,omitempty"`

	// VerificationWindow sets how long to watch for post-merge or post-action regression (defaults to 24h).
	// +optional
	VerificationWindow *metav1.Duration `json:"verificationWindow,omitempty"`

	// PostCheck optionally overrides the Playbook preChecks used to confirm recovery.
	// +optional
	PostCheck *PlaybookPreCheck `json:"postCheck,omitempty"`

	// OnFailure selects the automated response when verification fails. Defaults to rollback_and_demote.
	// +kubebuilder:default="rollback_and_demote"
	// +optional
	OnFailure PostCheckFailureAction `json:"onFailure,omitempty"`
}

// ReviewPROnNoFindings selects what a review_pr action posts when a review finishes with no findings.
// +kubebuilder:validation:Enum=status;comment;approve;none
type ReviewPROnNoFindings string

const (
	// ReviewPROnNoFindingsStatus posts only the success commit status with no review comment.
	ReviewPROnNoFindingsStatus ReviewPROnNoFindings = "status"
	// ReviewPROnNoFindingsComment posts a COMMENT review and a success commit status.
	ReviewPROnNoFindingsComment ReviewPROnNoFindings = "comment"
	// ReviewPROnNoFindingsApprove posts an APPROVE review when allowApprove, maxRiskScoreForApprove,
	// destructive-diff checks and TrustPolicy allow it, falling back to comment otherwise.
	ReviewPROnNoFindingsApprove ReviewPROnNoFindings = "approve"
	// ReviewPROnNoFindingsNone posts neither a review nor a commit status.
	ReviewPROnNoFindingsNone ReviewPROnNoFindings = "none"
)

// ReviewPRConfig declares the contract of a review_pr action.
// The approval and change request flags are only representable in this phase.
// They stay gated by TrustPolicy and are never applied on destructive, CRD or PVC diffs.
type ReviewPRConfig struct {
	// CommitStatusContext is the commit status context used for the review verdict. Defaults to faber/review.
	// +kubebuilder:default="faber/review"
	// +kubebuilder:validation:MaxLength=128
	// +optional
	CommitStatusContext string `json:"commitStatusContext,omitempty"`

	// PostSkippedStatus posts a skipped commit status when a pull request is excluded
	// by a pre-check so branch protection checks stay clear. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	PostSkippedStatus *bool `json:"postSkippedStatus,omitempty"`

	// MaxRiskScoreForApprove is the highest risk score that may still be approved.
	// The score range is 0 to 5. Defaults to 1.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=5
	// +optional
	MaxRiskScoreForApprove *int32 `json:"maxRiskScoreForApprove,omitempty"`

	// AllowRequestChanges allows the review to request changes. Defaults to false.
	// The request is still gated by TrustPolicy.
	// +kubebuilder:default=false
	// +optional
	AllowRequestChanges *bool `json:"allowRequestChanges,omitempty"`

	// AllowApprove allows the review to approve the pull request. Defaults to false.
	// The approval is still gated by TrustPolicy and is never applied on destructive,
	// CRD or PVC diffs.
	// +kubebuilder:default=false
	// +optional
	AllowApprove *bool `json:"allowApprove,omitempty"`

	// OnNoFindings selects what Faber posts when a pull request review finishes with no findings.
	// When unset, comment-command runs post a COMMENT review and a success commit status, while
	// automatic pull request event runs post only the success commit status.
	// Setting approve posts an APPROVE review only when allowApprove is true, the risk score is
	// at most maxRiskScoreForApprove, the diff is not destructive and TrustPolicy allows it.
	// Otherwise it falls back to comment.
	// +optional
	OnNoFindings ReviewPROnNoFindings `json:"onNoFindings,omitempty"`
}

// EffectiveCommitStatusContext returns the configured commit status context or DefaultCommitStatusContext.
func (c *ReviewPRConfig) EffectiveCommitStatusContext() string {
	if c == nil || strings.TrimSpace(c.CommitStatusContext) == "" {
		return DefaultCommitStatusContext
	}
	return strings.TrimSpace(c.CommitStatusContext)
}

// EffectivePostSkippedStatus reports whether skipped commit statuses are enabled (defaults to true).
func (c *ReviewPRConfig) EffectivePostSkippedStatus() bool {
	if c == nil || c.PostSkippedStatus == nil {
		return true
	}
	return *c.PostSkippedStatus
}

// EffectiveMaxRiskScoreForApprove returns the configured approval risk ceiling or 1 when nil.
func (c *ReviewPRConfig) EffectiveMaxRiskScoreForApprove() int32 {
	if c == nil || c.MaxRiskScoreForApprove == nil {
		return 1
	}
	return *c.MaxRiskScoreForApprove
}

// EffectiveAllowRequestChanges reports whether REQUEST_CHANGES is enabled on the playbook action (defaults to false).
func (c *ReviewPRConfig) EffectiveAllowRequestChanges() bool {
	if c == nil || c.AllowRequestChanges == nil {
		return false
	}
	return *c.AllowRequestChanges
}

// EffectiveAllowApprove reports whether APPROVE is enabled on the playbook action (defaults to false).
func (c *ReviewPRConfig) EffectiveAllowApprove() bool {
	if c == nil || c.AllowApprove == nil {
		return false
	}
	return *c.AllowApprove
}

// EffectiveOnNoFindings returns the configured no-findings mode or empty string when unset.
func (c *ReviewPRConfig) EffectiveOnNoFindings() ReviewPROnNoFindings {
	if c == nil {
		return ""
	}
	return ReviewPROnNoFindings(strings.TrimSpace(string(c.OnNoFindings)))
}

// PlaybookAction declares one typed action and its machine-enforced safety contract.
// +kubebuilder:validation:XValidation:rule="self.kind != 'k8s_action' || has(self.rollback)",message="rollback contract is required when action kind is k8s_action"
// +kubebuilder:validation:XValidation:rule="!(self.kind == 'k8s_action' && self.ceiling == 'Auto' && has(self.k8sOperations) && self.k8sOperations.exists(op, op == 'delete-pod' || op == 'cordon'))",message="ceiling Auto is forbidden for destructive k8sOperations (delete-pod or cordon)"
// +kubebuilder:validation:XValidation:rule="!has(self.reviewPR) || self.kind == 'review_pr'",message="reviewPR configuration is only allowed when action kind is review_pr"
type PlaybookAction struct {
	// Name uniquely identifies this action within the Playbook.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// Kind selects the action execution driver.
	Kind ActionKind `json:"kind"`

	// Ceiling declares the highest trust level this action may ever execute under.
	// Unverified playbooks are further capped at HITL by the trust engine.
	Ceiling TrustLevel `json:"ceiling"`

	// BlastRadius defines deterministic scope and size caps for this action.
	// +optional
	BlastRadius *BlastRadius `json:"blastRadius,omitempty"`

	// Rollback defines snapshot and post-check recovery requirements. Required for k8s_action.
	// +optional
	Rollback *ActionRollback `json:"rollback,omitempty"`

	// K8sOperations restricts executable Kubernetes operations when Kind is k8s_action.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	K8sOperations []K8sActionOperation `json:"k8sOperations,omitempty"`

	// Draft opens newly created pull requests as drafts when true.
	// +optional
	Draft bool `json:"draft,omitempty"`

	// AutoMerge enables forge auto-merge after required checks and trust gates pass.
	// +optional
	AutoMerge bool `json:"autoMerge,omitempty"`

	// MaxRiskScoreForApprove caps the cross-vendor AITL gatekeeper risk score (0 to 5)
	// allowed to approve and merge a pull request. Defaults to 1 when omitted. Explicit 0 is preserved.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=5
	// +optional
	MaxRiskScoreForApprove *int32 `json:"maxRiskScoreForApprove,omitempty"`

	// Labels attaches forge labels to pull requests or issues created by this action.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	Labels []string `json:"labels,omitempty"`

	// AllowedAuthors restricts push_to_pr to pull requests authored by these exact logins.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	AllowedAuthors []string `json:"allowedAuthors,omitempty"`

	// DedupeByTitle skips creating duplicate issues with the same title.
	// +optional
	DedupeByTitle bool `json:"dedupeByTitle,omitempty"`

	// ReviewPR declares the review contract when Kind is review_pr.
	// +optional
	ReviewPR *ReviewPRConfig `json:"reviewPR,omitempty"`
}

// EffectiveMaxRiskScoreForApprove returns the configured AITL approval risk score ceiling
// (preserving explicit 0) or defaults to 1 when omitted.
func (a *PlaybookAction) EffectiveMaxRiskScoreForApprove() int32 {
	if a == nil {
		return 1
	}
	if a.MaxRiskScoreForApprove != nil {
		return *a.MaxRiskScoreForApprove
	}
	if a.ReviewPR != nil && a.ReviewPR.MaxRiskScoreForApprove != nil {
		return *a.ReviewPR.MaxRiskScoreForApprove
	}
	return 1
}

// PlaybookRoute maps a CEL condition over structured LLM output to a declared PlaybookAction.
type PlaybookRoute struct {
	// Name uniquely identifies this route within the Playbook.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`

	// When is a CEL boolean expression evaluated against the validated run output.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	When string `json:"when"`

	// Action references the Name of a PlaybookAction declared in spec.actions.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Action string `json:"action"`

	// Target optionally specifies a named target connector, repository, or workload selector.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Target string `json:"target,omitempty"`
}

// K8sReadScope declares read-only Kubernetes RBAC scopes required by a Playbook.
// Core Secrets and write verbs are unconditionally forbidden.
// +kubebuilder:validation:XValidation:rule="self.resources.all(r, r.lowerAscii() != 'secrets' && r.lowerAscii() != 'secret')",message="k8sReadScopes must not request access to Secrets"
// +kubebuilder:validation:XValidation:rule="!has(self.verbs) || self.verbs.all(v, v in ['get', 'list', 'watch'])",message="k8sReadScopes verbs may only include get, list, or watch"
type K8sReadScope struct {
	// APIGroups lists Kubernetes API groups to inspect (empty string denotes core v1).
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	APIGroups []string `json:"apiGroups,omitempty"`

	// Resources lists Kubernetes resource plural names to inspect (for example pods, deployments, events).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	Resources []string `json:"resources"`

	// Verbs lists read-only Kubernetes verbs (get, list, watch). Defaults to get and list at runtime.
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=16
	// +optional
	Verbs []string `json:"verbs,omitempty"`
}

// PlaybookValidatorRequirement declares the sandbox validator capabilities needed by a Playbook.
type PlaybookValidatorRequirement struct {
	// Required indicates whether a sandbox validator must run before any mutating action.
	// +kubebuilder:default=true
	// +optional
	Required *bool `json:"required,omitempty"`

	// Variant selects the sandbox image variant (base, security, iac, or gitops).
	// +kubebuilder:validation:Enum=base;security;iac;gitops
	// +optional
	Variant string `json:"variant,omitempty"`

	// Profiles lists deterministic validation profiles expected by this Playbook.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Profiles []ValidatorProfile `json:"profiles,omitempty"`
}

// PlaybookRequirements declares the connectors, Kubernetes read scopes, and validator
// capabilities required to execute a Playbook safely.
type PlaybookRequirements struct {
	// Connectors lists ConnectorType values required by this Playbook.
	// The llm connector is only required when execution reaches a model call.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Connectors []ConnectorType `json:"connectors,omitempty"`

	// K8sReadScopes lists read-only Kubernetes API scopes required for investigation.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	K8sReadScopes []K8sReadScope `json:"k8sReadScopes,omitempty"`

	// Validator specifies sandbox validation requirements for mutating playbooks.
	// +optional
	Validator *PlaybookValidatorRequirement `json:"validator,omitempty"`
}

// PlaybookSource records OCI catalog provenance and tier metadata for a Playbook.
type PlaybookSource struct {
	// OCI is the canonical OCI artifact reference (for example ghcr.io/faberops/catalog/playbooks/oomkill-rightsizer:2).
	// +kubebuilder:validation:MaxLength=512
	// +optional
	OCI string `json:"oci,omitempty"`

	// Digest is the pinned content digest verified by Cosign in sha256 hex format.
	// +kubebuilder:validation:Pattern=`^(sha256:[0-9a-f]{64})?$`
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Digest string `json:"digest,omitempty"`

	// Tier records the catalog verification tier (verified, community, or experimental).
	// +kubebuilder:validation:Enum=verified;community;experimental
	// +optional
	Tier string `json:"tier,omitempty"`
}

// EvidenceFetchConfig configures controller side read-only upstream evidence fetching.
// The fetch runs on the controller, never inside the sandbox, and the collected files are
// mounted read-only into /workspace/.faber-context/release-notes.md before the sandbox starts.
// +kubebuilder:validation:XValidation:rule="!has(self.timeout) || duration(self.timeout) <= duration('30s')",message="evidence timeout must not exceed 30s"
type EvidenceFetchConfig struct {
	// FetchReleaseNotes enables fetching upstream release notes for the detected version bump.
	// +optional
	FetchReleaseNotes bool `json:"fetchReleaseNotes,omitempty"`

	// AllowedHosts lists the hosts the controller may read from. Defaults to api.github.com.
	// +kubebuilder:default={"api.github.com"}
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	AllowedHosts []string `json:"allowedHosts,omitempty"`

	// MaxBytes caps the number of bytes read from one upstream response. Defaults to 65536.
	// +kubebuilder:default=65536
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=262144
	// +optional
	MaxBytes int64 `json:"maxBytes,omitempty"`

	// Timeout bounds one upstream fetch. Defaults to 10s and must not exceed 30s.
	// +kubebuilder:default="10s"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// PlaybookSpec defines reusable investigation and remediation content together with
// its machine-enforced safety contract.
type PlaybookSpec struct {
	// Version is the semantic version of this Playbook content.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Version string `json:"version,omitempty"`

	// Description summarizes what this Playbook investigates and resolves.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Description string `json:"description,omitempty"`

	// Source records optional OCI catalog provenance and signature tier metadata.
	// +optional
	Source *PlaybookSource `json:"source,omitempty"`

	// Triggers declares event sources that can start runs for automations using this Playbook.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Triggers []PlaybookTrigger `json:"triggers,omitempty"`

	// PreChecks defines deterministic zero-cost checks evaluated before invoking the LLM.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	PreChecks []PlaybookPreCheck `json:"preChecks,omitempty"`

	// Prompt is the main investigation and remediation task prompt template.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32768
	Prompt string `json:"prompt"`

	// SystemPrompt optionally overrides or extends the base operator system instructions.
	// +kubebuilder:validation:MaxLength=16384
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`

	// InputSchema optionally validates structured trigger input JSON before spending tokens.
	// +optional
	InputSchema *apiextensionsv1.JSON `json:"inputSchema,omitempty"`

	// OutputSchema defines the strict JSON Schema enforced on the LLM final output.
	// +optional
	OutputSchema *apiextensionsv1.JSON `json:"outputSchema,omitempty"`

	// Routes maps CEL predicates over structured output to declared actions.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Routes []PlaybookRoute `json:"routes,omitempty"`

	// Actions declares typed post-run actions with autonomy ceilings, blast radii, and rollback contracts.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Actions []PlaybookAction `json:"actions,omitempty"`

	// Requires declares external connector types, Kubernetes read scopes, and validator capabilities.
	// +optional
	Requires *PlaybookRequirements `json:"requires,omitempty"`

	// FixturesDigest records the SHA-256 digest of the offline evaluation fixture suite for this Playbook.
	// +kubebuilder:validation:Pattern=`^(sha256:[0-9a-f]{64})?$`
	// +kubebuilder:validation:MaxLength=128
	// +optional
	FixturesDigest string `json:"fixturesDigest,omitempty"`

	// Limits defines default governor caps inherited by Automations referencing this Playbook.
	// +optional
	Limits *RunLimits `json:"limits,omitempty"`

	// Evidence configures optional controller side read-only upstream evidence fetching.
	// +optional
	Evidence *EvidenceFetchConfig `json:"evidence,omitempty"`
}

// PlaybookVerificationState reports whether a Playbook signature or local fixture suite passed verification.
// +kubebuilder:validation:Enum=Unverified;Verified;VerifiedLocal;Failed
type PlaybookVerificationState string

const (
	// PlaybookVerificationUnverified indicates the playbook has not passed signature or fixture verification (capped at HITL).
	PlaybookVerificationUnverified PlaybookVerificationState = "Unverified"
	// PlaybookVerificationVerified indicates a signed OCI playbook whose Cosign signature and digest matched.
	PlaybookVerificationVerified PlaybookVerificationState = "Verified"
	// PlaybookVerificationVerifiedLocal indicates a custom local playbook whose fixture suite passed faber-eval.
	PlaybookVerificationVerifiedLocal PlaybookVerificationState = "VerifiedLocal"
	// PlaybookVerificationFailed indicates signature or fixture verification failed.
	PlaybookVerificationFailed PlaybookVerificationState = "Failed"
)

// IsVerified reports whether the verification state unlocks playbook action ceilings above HITL.
func (s PlaybookVerificationState) IsVerified() bool {
	return s == PlaybookVerificationVerified || s == PlaybookVerificationVerifiedLocal
}

// PlaybookStatus defines the observed verification state of a Playbook.
type PlaybookStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// VerificationState records whether this Playbook is Unverified, Verified, VerifiedLocal, or Failed.
	// +optional
	VerificationState PlaybookVerificationState `json:"verificationState,omitempty"`

	// VerifiedDigest records the verified canonical content digest of the Playbook.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	VerifiedDigest string `json:"verifiedDigest,omitempty"`

	// FixturesPassed reports whether all offline evaluation fixtures passed.
	// +optional
	FixturesPassed bool `json:"fixturesPassed,omitempty"`

	// LastVerifiedAt records when signature or fixture verification last ran.
	// +optional
	LastVerifiedAt *metav1.Time `json:"lastVerifiedAt,omitempty"`

	// Conditions represent the latest available observations of the playbook state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=fpb,categories=faber
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".spec.version"
// +kubebuilder:printcolumn:name="Verified",type="string",JSONPath=".status.verificationState"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Playbook declares reusable investigation and remediation content together with
// its machine-enforced safety contract.
type Playbook struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PlaybookSpec   `json:"spec,omitempty"`
	Status PlaybookStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PlaybookList contains a list of Playbook.
type PlaybookList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Playbook `json:"items"`
}
