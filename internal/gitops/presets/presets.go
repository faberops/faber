package presets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

// RBACRule describes one extra ClusterRole rule required by a built-in preset
// beyond the default Helm chart ClusterRole.
type RBACRule struct {
	APIGroups []string `json:"apiGroups" yaml:"apiGroups"`
	Resources []string `json:"resources" yaml:"resources"`
	Verbs     []string `json:"verbs" yaml:"verbs"`
}

// Preset defines one curated built-in MaintenancePolicy template.
type Preset struct {
	Name        faberv1alpha1.PolicyPreset          `json:"name"`
	Title       string                              `json:"title"`
	Description string                              `json:"description"`
	Tier        int                                 `json:"tier"`
	Category    string                              `json:"category"`
	RBACRules   []RBACRule                          `json:"rbacRules,omitempty"`
	DefaultSpec faberv1alpha1.MaintenancePolicySpec `json:"-"`
}

// CatalogEntry is the API and Web GUI representation of one built-in preset.
type CatalogEntry struct {
	Name               faberv1alpha1.PolicyPreset       `json:"name"`
	Title              string                           `json:"title"`
	Description        string                           `json:"description"`
	Tier               int                              `json:"tier"`
	Category           string                           `json:"category"`
	RBACRules          []RBACRule                       `json:"rbacRules,omitempty"`
	HelmRBACValues     string                           `json:"helmRbacValues,omitempty"`
	SampleYAML         string                           `json:"sampleYaml"`
	ExpandedYAML       string                           `json:"expandedYaml"`
	Triggers           []faberv1alpha1.TriggerSpec      `json:"triggers,omitempty"`
	ValidationProfiles []faberv1alpha1.ValidatorProfile `json:"validationProfiles,omitempty"`
}

// RenderOptions configures YAML rendering for a built-in preset.
type RenderOptions struct {
	Name         string
	Namespace    string
	Repo         string
	ModelProfile string
	Schedule     string
	TimeZone     string
	Expanded     bool
	Suspended    *bool
}

var certAndSecretWatchSchemaJSON = []byte(`{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "action",
    "summary",
    "unhealthyExternalSecrets",
    "expiringCertificates",
    "recommendedAction"
  ],
  "properties": {
    "action": {
      "type": "string",
      "enum": ["notify", "noop"]
    },
    "summary": {
      "type": "string"
    },
    "unhealthyExternalSecrets": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["namespace", "name", "reason", "message"],
        "properties": {
          "namespace": {"type": "string"},
          "name": {"type": "string"},
          "reason": {"type": "string"},
          "message": {"type": "string"}
        }
      }
    },
    "expiringCertificates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["namespace", "name", "notAfter", "daysRemaining", "ready"],
        "properties": {
          "namespace": {"type": "string"},
          "name": {"type": "string"},
          "notAfter": {"type": "string"},
          "daysRemaining": {"type": "integer"},
          "ready": {"type": "boolean"}
        }
      }
    },
    "recommendedAction": {
      "type": "string"
    }
  }
}`)

func durationPtr(d time.Duration) *metav1.Duration {
	return &metav1.Duration{Duration: d}
}

func int32Ptr(v int32) *int32 {
	return &v
}

func boolPtr(v bool) *bool {
	return &v
}

func builtinPresets() []Preset {
	return []Preset{
		{
			Name:        faberv1alpha1.PolicyPresetCertAndSecretWatch,
			Title:       "Certificate & ExternalSecret Watch",
			Description: "Daily read-only Tier 0 audit of ExternalSecrets and cert-manager Certificates without reading Kubernetes Secret values.",
			Tier:        0,
			Category:    "platform",
			RBACRules: []RBACRule{
				{
					APIGroups: []string{"external-secrets.io"},
					Resources: []string{"externalsecrets"},
					Verbs:     []string{"get", "list"},
				},
				{
					APIGroups: []string{"cert-manager.io"},
					Resources: []string{"certificates"},
					Verbs:     []string{"get", "list"},
				},
			},
			DefaultSpec: faberv1alpha1.MaintenancePolicySpec{
				Triggers: []faberv1alpha1.TriggerSpec{
					{
						Name: "daily-cert-and-secret-audit",
						Cron: &faberv1alpha1.CronTrigger{
							Schedule:          "0 7 * * *",
							ConcurrencyPolicy: faberv1alpha1.CronConcurrencyForbid,
						},
					},
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					Cooldown:      durationPtr(12 * time.Hour),
					MaxConcurrent: 1,
					MaxRunsPerKey: 1,
				},
				Limits: faberv1alpha1.RunLimits{
					MaxSteps:   15,
					MaxCostUSD: "0.08",
					Timeout:    durationPtr(3 * time.Minute),
				},
				SystemPrompt: strings.TrimSpace(`
Run a daily read-only Tier 0 audit of ExternalSecrets and cert-manager Certificates in the cluster:
1. List ExternalSecret objects (apiGroup external-secrets.io, version v1, resource externalsecrets) across namespaces and flag items whose Ready condition is False or Unknown.
2. List Certificate objects (apiGroup cert-manager.io, version v1, resource certificates) across namespaces. Flag only Certificates whose Ready condition is False or Unknown, whose status.renewalTime is already in the past (missed renewal), or whose status.notAfter is within 24 hours. Short-lived certificates whose Ready is True and status.renewalTime is still in the future are healthy and must NOT be flagged.
3. Inspect related Kubernetes Events only for unhealthy ExternalSecrets or overdue Certificates. Do not query certificaterequests or any resource outside externalsecrets, certificates, and events.
4. Count unique namespaces accurately from the returned items, report only observed fields (such as ready, readyReason, refreshTime, renewalTime, and notAfter), and never extrapolate unseen fields.
5. Never attempt to read Kubernetes Secret values and never propose repository edits.
6. If findings exist, call submit_result with action notify and populate unhealthyExternalSecrets and expiringCertificates. If all ExternalSecrets and Certificates are healthy, call submit_result with action noop and empty arrays.
`),
				Tools: faberv1alpha1.ToolsConfig{
					Kubernetes: []faberv1alpha1.K8sToolScope{
						{
							APIGroups: []string{"external-secrets.io"},
							Resources: []string{"externalsecrets"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
						{
							APIGroups: []string{"cert-manager.io"},
							Resources: []string{"certificates"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
						{
							APIGroups: []string{""},
							Resources: []string{"events"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
					},
					Sandbox: &faberv1alpha1.SandboxToolConfig{
						Enabled: false,
					},
				},
				OutputSchema: &apiextensionsv1.JSON{
					Raw: append([]byte(nil), certAndSecretWatchSchemaJSON...),
				},
				Routes: []faberv1alpha1.RouteRule{
					{
						Name:   "notify-cert-and-secret-findings",
						When:   `output.action == "notify" || size(output.unhealthyExternalSecrets) > 0 || size(output.expiringCertificates) > 0`,
						Action: faberv1alpha1.RouteActionNotify,
					},
				},
			},
		},
		{
			Name:        faberv1alpha1.PolicyPresetFluxFailureFixer,
			Title:       "Flux Failure Fixer",
			Description: "Watches Flux Kustomization and HelmRelease Ready=False failures (excluding transient cascade states like SourceNotReady), validates fixes offline with kubeconform, and opens a PR.",
			Tier:        1,
			Category:    "flux",
			DefaultSpec: faberv1alpha1.MaintenancePolicySpec{
				Triggers: []faberv1alpha1.TriggerSpec{
					{
						Name: "flux-kustomization-not-ready",
						Kubernetes: &faberv1alpha1.KubernetesTrigger{
							APIVersion: "kustomize.toolkit.fluxcd.io/v1",
							Kind:       "Kustomization",
							Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && has(event.object.status.conditions) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False" && !(has(c.reason) && c.reason in ["DependencyNotReady", "Progressing", "ProgressingWithRetry", "SourceNotReady", "WaitingForRevision"]))`,
							Input:      `{"kind": "Kustomization", "namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "path": has(event.object.spec) && has(event.object.spec.path) ? event.object.spec.path : "", "conditions": event.object.status.conditions}`,
						},
					},
					{
						Name: "flux-helmrelease-not-ready",
						Kubernetes: &faberv1alpha1.KubernetesTrigger{
							APIVersion: "helm.toolkit.fluxcd.io/v2",
							Kind:       "HelmRelease",
							Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && has(event.object.status.conditions) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False" && !(has(c.reason) && c.reason in ["DependencyNotReady", "Progressing", "ProgressingWithRetry", "SourceNotReady", "WaitingForRevision"]))`,
							Input:      `{"kind": "HelmRelease", "namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "conditions": event.object.status.conditions}`,
						},
					},
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					SettleWindow:  durationPtr(2 * time.Minute),
					Cooldown:      durationPtr(2 * time.Hour),
					MaxConcurrent: 1,
					MaxRunsPerKey: 2,
					MaxQueuedRuns: 5,
				},
				Limits: faberv1alpha1.RunLimits{
					MaxSteps:        30,
					MaxCostUSD:      "0.20",
					Timeout:         durationPtr(6 * time.Minute),
					ToolOutputBytes: 16384,
				},
				SystemPrompt: strings.TrimSpace(`
Diagnose and fix Flux Kustomization or HelmRelease Ready=False reconciliation failures:
1. Inspect the failing Flux object status, related Kubernetes events, and pod logs using read-only Kubernetes tools and any configured observability MCP servers.
2. Determine whether the failure is a transient cluster or upstream issue (if so, call submit_result with action noop or notify without editing files) or a concrete manifest error in the GitOps repository.
3. Before editing any manifest inside the sandbox, check git log -n 10 -- <path> and preserve inline # Note: comments.
4. Never touch protected paths (talos/, .github/workflows/, flux/) and never reduce memory requests or limits on protected GPU workloads.
5. Apply the minimal manifest fix inside the sandbox, validate offline with kubeconform, and call submit_result with structured evidence.
`),
				Tools: faberv1alpha1.ToolsConfig{
					Kubernetes: []faberv1alpha1.K8sToolScope{
						{
							APIGroups: []string{""},
							Resources: []string{"pods", "pods/log", "events"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
						{
							APIGroups: []string{"kustomize.toolkit.fluxcd.io"},
							Resources: []string{"kustomizations"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
						{
							APIGroups: []string{"helm.toolkit.fluxcd.io"},
							Resources: []string{"helmreleases"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
					},
					Sandbox: &faberv1alpha1.SandboxToolConfig{
						Enabled:            true,
						Timeout:            durationPtr(4 * time.Minute),
						ValidationProfiles: []faberv1alpha1.ValidatorProfile{faberv1alpha1.ValidatorProfileKubeconform},
					},
				},
				DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
					AllowPaths:        []string{"kubernetes/apps/**", "apps/**"},
					MaxChangedFiles:   int32Ptr(5),
					MaxChangedLines:   int32Ptr(150),
					RequireValidation: boolPtr(true),
				},
			},
		},
		{
			Name:        faberv1alpha1.PolicyPresetArgoCDSyncFixer,
			Title:       "Argo CD Sync Fixer",
			Description: "Watches Argo CD Applications in Degraded, Failed, Error, or ComparisonError states, validates fixes offline with kubeconform and kustomize-build, and opens a PR.",
			Tier:        1,
			Category:    "argocd",
			RBACRules: []RBACRule{
				{
					APIGroups: []string{"argoproj.io"},
					Resources: []string{"applications", "applicationsets"},
					Verbs:     []string{"get", "list", "watch"},
				},
			},
			DefaultSpec: faberv1alpha1.MaintenancePolicySpec{
				Triggers: []faberv1alpha1.TriggerSpec{
					{
						Name: "argocd-application-unhealthy",
						Kubernetes: &faberv1alpha1.KubernetesTrigger{
							APIVersion: "argoproj.io/v1alpha1",
							Kind:       "Application",
							Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && !(has(event.object.status.operationState) && has(event.object.status.operationState.phase) && event.object.status.operationState.phase == "Running") && !(has(event.object.status.health) && has(event.object.status.health.status) && event.object.status.health.status == "Progressing") && ((has(event.object.status.health) && has(event.object.status.health.status) && event.object.status.health.status == "Degraded") || (has(event.object.status.operationState) && has(event.object.status.operationState.phase) && event.object.status.operationState.phase in ["Failed", "Error"]) || (has(event.object.status.conditions) && event.object.status.conditions.exists(c, has(c.type) && c.type in ["ComparisonError", "InvalidSpecError", "SyncError"])))`,
							Input:      `{"kind": "Application", "namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "project": has(event.object.spec) && has(event.object.spec.project) ? event.object.spec.project : "default", "path": has(event.object.spec) && has(event.object.spec.source) && has(event.object.spec.source.path) ? event.object.spec.source.path : "", "healthStatus": has(event.object.status.health) && has(event.object.status.health.status) ? event.object.status.health.status : "", "syncStatus": has(event.object.status.sync) && has(event.object.status.sync.status) ? event.object.status.sync.status : "", "operationPhase": has(event.object.status.operationState) && has(event.object.status.operationState.phase) ? event.object.status.operationState.phase : "", "operationMessage": has(event.object.status.operationState) && has(event.object.status.operationState.message) ? event.object.status.operationState.message : "", "conditions": has(event.object.status.conditions) ? event.object.status.conditions : []}`,
						},
					},
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					SettleWindow:  durationPtr(2 * time.Minute),
					Cooldown:      durationPtr(2 * time.Hour),
					MaxConcurrent: 1,
					MaxRunsPerKey: 2,
					MaxQueuedRuns: 5,
				},
				Limits: faberv1alpha1.RunLimits{
					MaxSteps:        30,
					MaxCostUSD:      "0.20",
					Timeout:         durationPtr(6 * time.Minute),
					ToolOutputBytes: 16384,
				},
				SystemPrompt: strings.TrimSpace(`
Diagnose and fix Argo CD Application Degraded, SyncFailed, or ComparisonError failures:
1. Inspect the failing Argo CD Application status, operationState message, sync conditions, Kubernetes events, and pod logs using read-only Kubernetes tools.
2. Identify whether the failure is a transient upstream or cluster issue (if so, call submit_result with action noop or notify without editing files) or a concrete manifest error in the Application source path.
3. Before editing any manifest inside the sandbox, check git log -n 10 -- <path> and preserve inline # Note: comments.
4. Never touch protected paths (talos/, .github/workflows/, flux/) and never reduce memory requests or limits on protected GPU workloads.
5. Apply the minimal manifest fix inside the sandbox, validate offline with kubeconform and kustomize build, and call submit_result with structured evidence.
`),
				Tools: faberv1alpha1.ToolsConfig{
					Kubernetes: []faberv1alpha1.K8sToolScope{
						{
							APIGroups: []string{""},
							Resources: []string{"pods", "pods/log", "events"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
						{
							APIGroups: []string{"argoproj.io"},
							Resources: []string{"applications", "applicationsets"},
							Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
						},
					},
					Sandbox: &faberv1alpha1.SandboxToolConfig{
						Enabled: true,
						Timeout: durationPtr(4 * time.Minute),
						ValidationProfiles: []faberv1alpha1.ValidatorProfile{
							faberv1alpha1.ValidatorProfileKubeconform,
							faberv1alpha1.ValidatorProfileKustomizeBuild,
						},
					},
				},
				DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
					AllowPaths:        []string{"apps/**", "kubernetes/apps/**"},
					MaxChangedFiles:   int32Ptr(5),
					MaxChangedLines:   int32Ptr(150),
					RequireValidation: boolPtr(true),
				},
			},
		},
		{
			Name:        faberv1alpha1.PolicyPresetOpsHygiene,
			Title:       "Ops Hygiene",
			Description: "Weekly Alertmanager silence hygiene audit that removes expired silences with a fast-noop rule and validates edits offline.",
			Tier:        1,
			Category:    "platform",
			DefaultSpec: faberv1alpha1.MaintenancePolicySpec{
				Model: faberv1alpha1.ModelConfig{
					DisableVerifier: true,
				},
				Triggers: []faberv1alpha1.TriggerSpec{
					{
						Name: "weekly-ops-hygiene",
						Cron: &faberv1alpha1.CronTrigger{
							Schedule:          "0 6 * * 1",
							ConcurrencyPolicy: faberv1alpha1.CronConcurrencyForbid,
						},
					},
					{
						Name: "on-demand-cloudevent",
						Webhook: &faberv1alpha1.WebhookTrigger{
							Path:       "/ops-hygiene",
							CloudEvent: true,
							Match:      `event.type == "faber.hygiene.requested" || event.type == "homelab.hygiene.requested"`,
							Input:      `{"scope": has(event.data) && has(event.data.scope) ? event.data.scope : "weekly-hygiene", "path": has(event.data) && has(event.data.path) ? event.data.path : ""}`,
						},
					},
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					DedupeKey:     `has(input.scope) && input.scope != "" ? input.scope : "weekly-hygiene"`,
					SettleWindow:  durationPtr(15 * time.Second),
					Cooldown:      durationPtr(time.Hour),
					MaxConcurrent: 1,
					MaxRunsPerKey: 2,
				},
				Limits: faberv1alpha1.RunLimits{
					MaxSteps:   20,
					MaxCostUSD: "0.10",
					Timeout:    durationPtr(5 * time.Minute),
				},
				SystemPrompt: strings.TrimSpace(`
Audit the GitOps repository for operational hygiene:
1. Locate Alertmanager Silence manifests in the repository (for example silence-operator silences.yaml) and remove Silence entries whose expiry timestamp has passed. Never remove permanent silences. If no silence has a past expiry, call submit_result with action noop immediately.
2. Check git log -n 10 -- <path> inside the sandbox before editing a manifest. Remember /workspace/.git is a synthetic baseline snapshot plus optional injected recent commits rather than full git history, so never claim the repository has only one commit.
3. Preserve inline # Note: comments and never touch protected paths (talos/, .github/workflows/, flux/) or reduce memory requests on protected GPU workloads.
4. When reporting grep or file-scan findings in summary, state the exact directory or file scope searched. Keep diffs focused, validate offline with kubeconform, and call submit_result with structured output.
`),
				Tools: faberv1alpha1.ToolsConfig{
					Sandbox: &faberv1alpha1.SandboxToolConfig{
						Enabled:            true,
						Timeout:            durationPtr(4 * time.Minute),
						ValidationProfiles: []faberv1alpha1.ValidatorProfile{faberv1alpha1.ValidatorProfileKubeconform},
					},
				},
				DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
					AllowPaths:        []string{"kubernetes/apps/**", "apps/**"},
					MaxChangedFiles:   int32Ptr(5),
					MaxChangedLines:   int32Ptr(150),
					RequireValidation: boolPtr(true),
				},
			},
		},
		{
			Name:        faberv1alpha1.PolicyPresetRenovateCochangeFixer,
			Title:       "Renovate Co-Change Fixer",
			Description: "Opens draft PRs for required manifest co-changes (renamed chart values or updated CRD fields) when a Renovate dependency update PR fails checks.",
			Tier:        1,
			Category:    "flux",
			DefaultSpec: faberv1alpha1.MaintenancePolicySpec{
				Triggers: []faberv1alpha1.TriggerSpec{
					{
						Name: "renovate-pr-check-failed",
						Webhook: &faberv1alpha1.WebhookTrigger{
							Path:       "/renovate-cochange",
							CloudEvent: true,
							Match:      `event.type == "faber.renovate.check_failed" || event.type == "homelab.renovate.check_failed"`,
							Input:      `{"prNumber": has(event.data) && has(event.data.prNumber) ? event.data.prNumber : 0, "branch": has(event.data) && has(event.data.branch) ? event.data.branch : "", "path": has(event.data) && has(event.data.path) ? event.data.path : "", "failureSummary": has(event.data) && has(event.data.failureSummary) ? event.data.failureSummary : ""}`,
						},
					},
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					DedupeKey:     `has(input.branch) && input.branch != "" ? input.branch : (has(input.prNumber) && int(input.prNumber) > 0 ? ("pr-" + string(input.prNumber)) : "renovate-cochange")`,
					SettleWindow:  durationPtr(time.Minute),
					Cooldown:      durationPtr(4 * time.Hour),
					MaxConcurrent: 1,
					MaxRunsPerKey: 2,
				},
				Limits: faberv1alpha1.RunLimits{
					MaxSteps:        30,
					MaxCostUSD:      "0.20",
					Timeout:         durationPtr(6 * time.Minute),
					ToolOutputBytes: 16384,
				},
				SystemPrompt: strings.TrimSpace(`
Assist with failing Renovate dependency update PRs (strictly additional to Renovate, never replacing Renovate):
1. Inspect the failing Renovate PR metadata and target manifest path in the GitOps repository.
2. Identify required manifest co-changes such as renamed Helm chart values, updated CRD schema fields, or template updates caused by the bumped version.
3. Check git log -n 10 -- <path> inside the sandbox before modifying files and preserve inline # Note: comments.
4. Never touch protected paths (talos/, .github/workflows/, flux/), never disable Renovate rules, and never reduce memory requests or limits on protected GPU workloads.
5. Validate all proposed co-changes offline with kubeconform inside the sandbox. If no safe co-change is clear, call submit_result with action noop.
`),
				Tools: faberv1alpha1.ToolsConfig{
					Sandbox: &faberv1alpha1.SandboxToolConfig{
						Enabled:            true,
						Timeout:            durationPtr(4 * time.Minute),
						ValidationProfiles: []faberv1alpha1.ValidatorProfile{faberv1alpha1.ValidatorProfileKubeconform},
					},
				},
				DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
					AllowPaths:        []string{"kubernetes/apps/**", "apps/**"},
					MaxChangedFiles:   int32Ptr(6),
					MaxChangedLines:   int32Ptr(200),
					RequireValidation: boolPtr(true),
				},
				Routes: []faberv1alpha1.RouteRule{
					{
						Name:   "open-renovate-cochange-pr",
						When:   `output.action == "open_pr"`,
						Action: faberv1alpha1.RouteActionOpenPR,
						Draft:  true,
					},
				},
			},
		},
	}
}

// List returns fresh copies of all curated built-in policy presets in deterministic order.
func List() []Preset {
	return builtinPresets()
}

// Get returns a fresh copy of the named built-in preset and whether it exists.
func Get(name faberv1alpha1.PolicyPreset) (Preset, bool) {
	norm := faberv1alpha1.PolicyPreset(strings.ToLower(strings.TrimSpace(string(name))))
	for _, p := range builtinPresets() {
		if p.Name == norm {
			return p, true
		}
	}
	return Preset{}, false
}

// Catalog returns API and Web GUI catalog entries for all curated built-in presets.
func Catalog(namespace, repo string) []CatalogEntry {
	all := builtinPresets()
	out := make([]CatalogEntry, 0, len(all))
	for _, p := range all {
		renderRepo := strings.TrimSpace(repo)
		if renderRepo == "" && p.Tier == 1 {
			renderRepo = "cluster-gitops"
		}
		var sample string
		if rendered, err := RenderYAML(p.Name, RenderOptions{
			Namespace: namespace,
			Repo:      renderRepo,
		}); err == nil {
			sample = rendered
		}
		var expanded string
		if rendered, err := RenderYAML(p.Name, RenderOptions{
			Namespace: namespace,
			Repo:      renderRepo,
			Expanded:  true,
		}); err == nil {
			expanded = rendered
		}
		var valProfiles []faberv1alpha1.ValidatorProfile
		if p.DefaultSpec.Tools.Sandbox != nil && len(p.DefaultSpec.Tools.Sandbox.ValidationProfiles) > 0 {
			valProfiles = append([]faberv1alpha1.ValidatorProfile(nil), p.DefaultSpec.Tools.Sandbox.ValidationProfiles...)
		}
		out = append(out, CatalogEntry{
			Name:               p.Name,
			Title:              p.Title,
			Description:        p.Description,
			Tier:               p.Tier,
			Category:           p.Category,
			RBACRules:          cloneRBACRules(p.RBACRules),
			HelmRBACValues:     RenderHelmRBACValues(p.RBACRules),
			SampleYAML:         sample,
			ExpandedYAML:       expanded,
			Triggers:           p.DefaultSpec.Triggers,
			ValidationProfiles: valProfiles,
		})
	}
	return out
}

// ExpandTemplate returns a deep copy of tmpl with spec.preset defaults merged
// beneath any explicitly configured fields on tmpl.Spec. When spec.preset is
// empty, a deep copy of tmpl is returned unchanged.
func ExpandTemplate(tmpl *faberv1alpha1.PolicyTemplate) (*faberv1alpha1.PolicyTemplate, error) {
	if tmpl == nil {
		return nil, nil
	}
	cp := tmpl.DeepCopy()
	expandedSpec, err := ExpandTemplateSpec(cp.Spec)
	if err != nil {
		return nil, err
	}
	cp.Spec = expandedSpec
	return cp, nil
}

// ExpandTemplateSpec merges the compiled-in defaults for spec.Preset beneath any
// field explicitly set on spec. Expanding an already-expanded template spec is
// idempotent.
func ExpandTemplateSpec(spec faberv1alpha1.PolicyTemplateSpec) (faberv1alpha1.PolicyTemplateSpec, error) {
	presetName := faberv1alpha1.PolicyPreset(strings.ToLower(strings.TrimSpace(string(spec.Preset))))
	if presetName == "" {
		return *spec.DeepCopy(), nil
	}

	preset, ok := Get(presetName)
	if !ok {
		return faberv1alpha1.PolicyTemplateSpec{}, fmt.Errorf("unknown policy preset %q", spec.Preset)
	}

	base := *preset.DefaultSpec.DeepCopy()
	out := faberv1alpha1.PolicyTemplateSpec{
		Description:   spec.Description,
		Preset:        preset.Name,
		Model:         base.Model,
		Triggers:      base.Triggers,
		PreChecks:     base.PreChecks,
		Policy:        base.Policy,
		Limits:        base.Limits,
		SystemPrompt:  base.SystemPrompt,
		Tools:         base.Tools,
		DiffPolicy:    base.DiffPolicy,
		InputSchema:   base.InputSchema,
		OutputSchema:  base.OutputSchema,
		Routes:        base.Routes,
		TrustMode:     base.TrustMode,
		ShadowMode:    base.ShadowMode,
		Notifications: base.Notifications,
	}

	mergeModelConfig(&out.Model, spec.Model)
	if len(spec.Triggers) > 0 {
		out.Triggers = make([]faberv1alpha1.TriggerSpec, len(spec.Triggers))
		for i := range spec.Triggers {
			out.Triggers[i] = *spec.Triggers[i].DeepCopy()
		}
	}
	if len(spec.PreChecks) > 0 {
		out.PreChecks = make([]faberv1alpha1.PreCheckSpec, len(spec.PreChecks))
		for i := range spec.PreChecks {
			out.PreChecks[i] = *spec.PreChecks[i].DeepCopy()
		}
	}
	if strings.TrimSpace(spec.SystemPrompt) != "" {
		out.SystemPrompt = spec.SystemPrompt
	}
	mergeExecutionPolicy(&out.Policy, spec.Policy)
	mergeRunLimits(&out.Limits, spec.Limits)
	mergeToolsConfig(&out.Tools, spec.Tools)
	mergeDiffPolicy(&out.DiffPolicy, spec.DiffPolicy)
	if spec.InputSchema != nil && len(bytes.TrimSpace(spec.InputSchema.Raw)) > 0 {
		out.InputSchema = spec.InputSchema.DeepCopy()
	}
	if spec.OutputSchema != nil && len(bytes.TrimSpace(spec.OutputSchema.Raw)) > 0 {
		out.OutputSchema = spec.OutputSchema.DeepCopy()
	}
	if len(spec.Routes) > 0 {
		out.Routes = make([]faberv1alpha1.RouteRule, len(spec.Routes))
		for i := range spec.Routes {
			out.Routes[i] = *spec.Routes[i].DeepCopy()
		}
	}
	if len(spec.ActionProfileRefs) > 0 {
		out.ActionProfileRefs = make([]faberv1alpha1.LocalObjectRef, len(spec.ActionProfileRefs))
		copy(out.ActionProfileRefs, spec.ActionProfileRefs)
	}
	if spec.TrustMode != "" {
		out.TrustMode = spec.TrustMode
	}
	if spec.ShadowMode {
		out.ShadowMode = true
	}
	if len(spec.NotificationProfileRefs) > 0 {
		out.NotificationProfileRefs = make([]faberv1alpha1.LocalObjectRef, len(spec.NotificationProfileRefs))
		copy(out.NotificationProfileRefs, spec.NotificationProfileRefs)
	}
	if len(spec.Notifications) > 0 {
		out.Notifications = mergeNotificationTargets(out.Notifications, spec.Notifications)
	}

	return out, nil
}

// ExpandPolicyWithTemplate returns a deep copy of policy with tmpl defaults
// (including any compiled-in preset on tmpl) merged beneath any explicitly
// configured fields on policy.Spec. When policy sets neither preset nor
// templateRef, a deep copy of policy is returned unchanged.
func ExpandPolicyWithTemplate(policy *faberv1alpha1.MaintenancePolicy, tmpl *faberv1alpha1.PolicyTemplate) (*faberv1alpha1.MaintenancePolicy, error) {
	if policy == nil {
		return nil, nil
	}
	hasPreset := strings.TrimSpace(string(policy.Spec.Preset)) != ""
	hasTemplateRef := policy.Spec.TemplateRef != nil && strings.TrimSpace(policy.Spec.TemplateRef.Name) != ""
	if hasPreset && hasTemplateRef {
		return nil, errors.New("preset and templateRef cannot both be set on the same MaintenancePolicy")
	}
	if !hasTemplateRef {
		return ExpandPolicy(policy)
	}
	if tmpl == nil {
		return nil, fmt.Errorf("referenced PolicyTemplate %q is required", strings.TrimSpace(policy.Spec.TemplateRef.Name))
	}

	expandedTmpl, err := ExpandTemplate(tmpl)
	if err != nil {
		return nil, fmt.Errorf("expand PolicyTemplate %q: %w", tmpl.Name, err)
	}

	out := faberv1alpha1.MaintenancePolicySpec{
		TemplateRef:   policy.Spec.TemplateRef.DeepCopy(),
		Suspended:     policy.Spec.Suspended,
		RepositoryRef: policy.Spec.RepositoryRef,
		Model:         *expandedTmpl.Spec.Model.DeepCopy(),
		Policy:        *expandedTmpl.Spec.Policy.DeepCopy(),
		Limits:        *expandedTmpl.Spec.Limits.DeepCopy(),
		SystemPrompt:  expandedTmpl.Spec.SystemPrompt,
		Tools:         *expandedTmpl.Spec.Tools.DeepCopy(),
		TrustMode:     expandedTmpl.Spec.TrustMode,
		ShadowMode:    expandedTmpl.Spec.ShadowMode,
	}
	if len(expandedTmpl.Spec.Triggers) > 0 {
		out.Triggers = make([]faberv1alpha1.TriggerSpec, len(expandedTmpl.Spec.Triggers))
		for i := range expandedTmpl.Spec.Triggers {
			out.Triggers[i] = *expandedTmpl.Spec.Triggers[i].DeepCopy()
		}
	}
	if len(expandedTmpl.Spec.PreChecks) > 0 {
		out.PreChecks = make([]faberv1alpha1.PreCheckSpec, len(expandedTmpl.Spec.PreChecks))
		for i := range expandedTmpl.Spec.PreChecks {
			out.PreChecks[i] = *expandedTmpl.Spec.PreChecks[i].DeepCopy()
		}
	}
	if len(expandedTmpl.Spec.ActionProfileRefs) > 0 {
		out.ActionProfileRefs = make([]faberv1alpha1.LocalObjectRef, len(expandedTmpl.Spec.ActionProfileRefs))
		copy(out.ActionProfileRefs, expandedTmpl.Spec.ActionProfileRefs)
	}
	if expandedTmpl.Spec.DiffPolicy != nil {
		out.DiffPolicy = expandedTmpl.Spec.DiffPolicy.DeepCopy()
	}
	if expandedTmpl.Spec.InputSchema != nil {
		out.InputSchema = expandedTmpl.Spec.InputSchema.DeepCopy()
	}
	if expandedTmpl.Spec.OutputSchema != nil {
		out.OutputSchema = expandedTmpl.Spec.OutputSchema.DeepCopy()
	}
	if len(expandedTmpl.Spec.Routes) > 0 {
		out.Routes = make([]faberv1alpha1.RouteRule, len(expandedTmpl.Spec.Routes))
		for i := range expandedTmpl.Spec.Routes {
			out.Routes[i] = *expandedTmpl.Spec.Routes[i].DeepCopy()
		}
	}
	if len(expandedTmpl.Spec.Notifications) > 0 {
		out.Notifications = make([]faberv1alpha1.NotificationTarget, len(expandedTmpl.Spec.Notifications))
		for i := range expandedTmpl.Spec.Notifications {
			out.Notifications[i] = *expandedTmpl.Spec.Notifications[i].DeepCopy()
		}
	}

	mergePolicySpecOverrides(&out, policy.Spec)

	cp := policy.DeepCopy()
	cp.Spec = out
	return cp, nil
}

// ResolvePolicy loads any referenced PolicyTemplate from reader and expands
// compiled-in preset -> PolicyTemplate -> MaintenancePolicy. Returns the
// expanded policy and the expanded PolicyTemplate (nil when templateRef is unset).
func ResolvePolicy(
	ctx context.Context,
	reader client.Reader,
	policy *faberv1alpha1.MaintenancePolicy,
) (*faberv1alpha1.MaintenancePolicy, *faberv1alpha1.PolicyTemplate, error) {
	if policy == nil {
		return nil, nil, nil
	}
	hasPreset := strings.TrimSpace(string(policy.Spec.Preset)) != ""
	hasTemplateRef := policy.Spec.TemplateRef != nil && strings.TrimSpace(policy.Spec.TemplateRef.Name) != ""
	if hasPreset && hasTemplateRef {
		return nil, nil, errors.New("preset and templateRef cannot both be set on the same MaintenancePolicy")
	}
	if !hasTemplateRef {
		expanded, err := ExpandPolicy(policy)
		return expanded, nil, err
	}
	tmplName := strings.TrimSpace(policy.Spec.TemplateRef.Name)
	if reader == nil {
		return nil, nil, fmt.Errorf("referenced PolicyTemplate %s/%s cannot be loaded without a Kubernetes reader", policy.Namespace, tmplName)
	}
	var tmpl faberv1alpha1.PolicyTemplate
	if err := reader.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: tmplName}, &tmpl); err != nil {
		return nil, nil, fmt.Errorf("referenced PolicyTemplate %s/%s: %w", policy.Namespace, tmplName, err)
	}
	expandedTmpl, err := ExpandTemplate(&tmpl)
	if err != nil {
		return nil, nil, fmt.Errorf("expand PolicyTemplate %s/%s: %w", policy.Namespace, tmplName, err)
	}
	expandedPolicy, err := ExpandPolicyWithTemplate(policy, expandedTmpl)
	if err != nil {
		return nil, nil, err
	}
	return expandedPolicy, expandedTmpl, nil
}

// ExpandPolicy returns a deep copy of policy with spec.preset defaults merged
// beneath any explicitly configured fields on policy.Spec. When spec.preset is
// empty, a deep copy of policy is returned unchanged.
func ExpandPolicy(policy *faberv1alpha1.MaintenancePolicy) (*faberv1alpha1.MaintenancePolicy, error) {
	if policy == nil {
		return nil, nil
	}
	cp := policy.DeepCopy()
	expandedSpec, err := ExpandPolicySpec(cp.Spec)
	if err != nil {
		return nil, err
	}
	cp.Spec = expandedSpec
	return cp, nil
}

// ExpandPolicySpec merges the built-in defaults for spec.Preset beneath any
// field explicitly set on spec (triggers, systemPrompt, policy, limits, tools,
// diffPolicy, outputSchema, routes, notifications, model).
// Expanding an already-expanded spec is idempotent.
func ExpandPolicySpec(spec faberv1alpha1.MaintenancePolicySpec) (faberv1alpha1.MaintenancePolicySpec, error) {
	presetName := faberv1alpha1.PolicyPreset(strings.ToLower(strings.TrimSpace(string(spec.Preset))))
	if presetName == "" {
		return *spec.DeepCopy(), nil
	}
	if spec.TemplateRef != nil && strings.TrimSpace(spec.TemplateRef.Name) != "" {
		return faberv1alpha1.MaintenancePolicySpec{}, errors.New("preset and templateRef cannot both be set on the same MaintenancePolicy")
	}

	preset, ok := Get(presetName)
	if !ok {
		return faberv1alpha1.MaintenancePolicySpec{}, fmt.Errorf("unknown policy preset %q", spec.Preset)
	}

	out := *preset.DefaultSpec.DeepCopy()
	out.Preset = preset.Name
	out.Suspended = spec.Suspended
	out.RepositoryRef = spec.RepositoryRef
	mergePolicySpecOverrides(&out, spec)
	return out, nil
}

func mergePolicySpecOverrides(dst *faberv1alpha1.MaintenancePolicySpec, ov faberv1alpha1.MaintenancePolicySpec) {
	if ov.InputSchema != nil && len(bytes.TrimSpace(ov.InputSchema.Raw)) > 0 {
		dst.InputSchema = ov.InputSchema.DeepCopy()
	}

	mergeModelConfig(&dst.Model, ov.Model)

	if len(ov.Triggers) > 0 {
		dst.Triggers = make([]faberv1alpha1.TriggerSpec, len(ov.Triggers))
		for i := range ov.Triggers {
			dst.Triggers[i] = *ov.Triggers[i].DeepCopy()
		}
	}

	if len(ov.PreChecks) > 0 {
		dst.PreChecks = make([]faberv1alpha1.PreCheckSpec, len(ov.PreChecks))
		for i := range ov.PreChecks {
			dst.PreChecks[i] = *ov.PreChecks[i].DeepCopy()
		}
	}

	if strings.TrimSpace(ov.SystemPrompt) != "" {
		dst.SystemPrompt = ov.SystemPrompt
	}

	mergeExecutionPolicy(&dst.Policy, ov.Policy)
	mergeRunLimits(&dst.Limits, ov.Limits)
	mergeToolsConfig(&dst.Tools, ov.Tools)
	mergeDiffPolicy(&dst.DiffPolicy, ov.DiffPolicy)

	if ov.OutputSchema != nil && len(bytes.TrimSpace(ov.OutputSchema.Raw)) > 0 {
		dst.OutputSchema = ov.OutputSchema.DeepCopy()
	}

	if len(ov.Routes) > 0 {
		dst.Routes = make([]faberv1alpha1.RouteRule, len(ov.Routes))
		for i := range ov.Routes {
			dst.Routes[i] = *ov.Routes[i].DeepCopy()
		}
	}

	if len(ov.ActionProfileRefs) > 0 {
		dst.ActionProfileRefs = make([]faberv1alpha1.LocalObjectRef, len(ov.ActionProfileRefs))
		copy(dst.ActionProfileRefs, ov.ActionProfileRefs)
	}

	if ov.TrustMode != "" {
		dst.TrustMode = ov.TrustMode
	}

	if ov.ShadowMode {
		dst.ShadowMode = true
	}

	if len(ov.NotificationProfileRefs) > 0 {
		dst.NotificationProfileRefs = make([]faberv1alpha1.LocalObjectRef, len(ov.NotificationProfileRefs))
		copy(dst.NotificationProfileRefs, ov.NotificationProfileRefs)
	}

	if len(ov.Notifications) > 0 {
		dst.Notifications = mergeNotificationTargets(dst.Notifications, ov.Notifications)
	}
}

func mergeNotificationTargets(base, override []faberv1alpha1.NotificationTarget) []faberv1alpha1.NotificationTarget {
	out := make([]faberv1alpha1.NotificationTarget, 0, len(base)+len(override))
	byName := make(map[string]int, len(base)+len(override))
	appendList := func(items []faberv1alpha1.NotificationTarget) {
		for i := range items {
			cp := *items[i].DeepCopy()
			key := strings.TrimSpace(cp.Name)
			if key != "" {
				if idx, ok := byName[key]; ok {
					out[idx] = cp
					continue
				}
				byName[key] = len(out)
			}
			out = append(out, cp)
		}
	}
	appendList(base)
	appendList(override)
	return out
}

func mergeModelConfig(dst *faberv1alpha1.ModelConfig, ov faberv1alpha1.ModelConfig) {
	if ov.ProfileRef != nil {
		dst.ProfileRef = ov.ProfileRef.DeepCopy()
	}
	if ov.EndpointRef != nil {
		dst.EndpointRef = ov.EndpointRef.DeepCopy()
	}
	if strings.TrimSpace(ov.Primary) != "" {
		dst.Primary = ov.Primary
	}
	if strings.TrimSpace(ov.Fallback) != "" {
		dst.Fallback = ov.Fallback
	}
	if strings.TrimSpace(ov.Verifier) != "" {
		dst.Verifier = ov.Verifier
		dst.DisableVerifier = false
	}
	if ov.DisableVerifier {
		dst.DisableVerifier = true
	}
	if strings.TrimSpace(ov.ReasoningEffort) != "" {
		dst.ReasoningEffort = ov.ReasoningEffort
	}
	if ov.MaxOutputTokens > 0 {
		dst.MaxOutputTokens = ov.MaxOutputTokens
	}
}

func mergeExecutionPolicy(dst *faberv1alpha1.ExecutionPolicy, ov faberv1alpha1.ExecutionPolicy) {
	if strings.TrimSpace(ov.DedupeKey) != "" {
		dst.DedupeKey = ov.DedupeKey
	}
	if ov.SettleWindow != nil {
		cp := *ov.SettleWindow
		dst.SettleWindow = &cp
	}
	if ov.Cooldown != nil {
		cp := *ov.Cooldown
		dst.Cooldown = &cp
	}
	if ov.MaxConcurrent > 0 {
		dst.MaxConcurrent = ov.MaxConcurrent
	}
	if ov.MaxRunsPerKey > 0 {
		dst.MaxRunsPerKey = ov.MaxRunsPerKey
	}
	if ov.MaxQueuedRuns > 0 {
		dst.MaxQueuedRuns = ov.MaxQueuedRuns
	}
	if ov.ApprovalTimeout != nil {
		cp := *ov.ApprovalTimeout
		dst.ApprovalTimeout = &cp
	}
	if ov.MaxConsecutiveFailures > 0 {
		dst.MaxConsecutiveFailures = ov.MaxConsecutiveFailures
	}
	if ov.CircuitOpenCooldown != nil {
		cp := *ov.CircuitOpenCooldown
		dst.CircuitOpenCooldown = &cp
	}
	if ov.RespondToPRFeedback {
		dst.RespondToPRFeedback = true
	}
	if ov.CloseStalePRs {
		dst.CloseStalePRs = true
	}
}

func mergeRunLimits(dst *faberv1alpha1.RunLimits, ov faberv1alpha1.RunLimits) {
	if ov.MaxSteps > 0 {
		dst.MaxSteps = ov.MaxSteps
	}
	if ov.MaxInputTokens > 0 {
		dst.MaxInputTokens = ov.MaxInputTokens
	}
	if ov.MaxOutputTokens > 0 {
		dst.MaxOutputTokens = ov.MaxOutputTokens
	}
	if strings.TrimSpace(ov.MaxCostUSD) != "" {
		dst.MaxCostUSD = ov.MaxCostUSD
	}
	if ov.Timeout != nil {
		cp := *ov.Timeout
		dst.Timeout = &cp
	}
	if ov.ToolOutputBytes > 0 {
		dst.ToolOutputBytes = ov.ToolOutputBytes
	}
}

func mergeToolsConfig(dst *faberv1alpha1.ToolsConfig, ov faberv1alpha1.ToolsConfig) {
	if len(ov.ProfileRefs) > 0 {
		dst.ProfileRefs = make([]faberv1alpha1.LocalObjectRef, len(ov.ProfileRefs))
		copy(dst.ProfileRefs, ov.ProfileRefs)
	}
	if len(ov.MCP) > 0 {
		dst.MCP = make([]faberv1alpha1.MCPServerConfig, len(ov.MCP))
		for i := range ov.MCP {
			dst.MCP[i] = *ov.MCP[i].DeepCopy()
		}
	}
	if len(ov.Kubernetes) > 0 {
		dst.Kubernetes = faberv1alpha1.DeduplicateK8sToolScopes(ov.Kubernetes)
	} else if len(dst.Kubernetes) > 0 {
		dst.Kubernetes = faberv1alpha1.DeduplicateK8sToolScopes(dst.Kubernetes)
	}
	if ov.Sandbox != nil {
		if dst.Sandbox == nil {
			dst.Sandbox = ov.Sandbox.DeepCopy()
		} else {
			dst.Sandbox.Enabled = ov.Sandbox.Enabled
			if ov.Sandbox.TemplateRef != nil {
				dst.Sandbox.TemplateRef = ov.Sandbox.TemplateRef.DeepCopy()
			}
			if ov.Sandbox.Timeout != nil {
				cp := *ov.Sandbox.Timeout
				dst.Sandbox.Timeout = &cp
			}
			if len(ov.Sandbox.ValidationProfiles) > 0 {
				dst.Sandbox.ValidationProfiles = append([]faberv1alpha1.ValidatorProfile(nil), ov.Sandbox.ValidationProfiles...)
			}
			if len(ov.Sandbox.ValidationCommands) > 0 {
				dst.Sandbox.ValidationCommands = append([]string(nil), ov.Sandbox.ValidationCommands...)
				if len(ov.Sandbox.ValidationProfiles) == 0 {
					dst.Sandbox.ValidationProfiles = nil
				}
			}
		}
	}
	if ov.CodeMode != nil {
		dst.CodeMode = ov.CodeMode.DeepCopy()
	}
	if ov.OCI != nil {
		dst.OCI = ov.OCI.DeepCopy()
	}
	if ov.HTTPFetch != nil {
		dst.HTTPFetch = ov.HTTPFetch.DeepCopy()
	}
}

func mergeDiffPolicy(dst **faberv1alpha1.DiffPolicyConfig, ov *faberv1alpha1.DiffPolicyConfig) {
	if ov == nil {
		return
	}
	if *dst == nil {
		*dst = ov.DeepCopy()
		return
	}
	if len(ov.AllowPaths) > 0 {
		(*dst).AllowPaths = append([]string(nil), ov.AllowPaths...)
	}
	if len(ov.DenyPaths) > 0 {
		(*dst).DenyPaths = append([]string(nil), ov.DenyPaths...)
	}
	if ov.MaxChangedFiles != nil {
		v := *ov.MaxChangedFiles
		(*dst).MaxChangedFiles = &v
	}
	if ov.MaxChangedLines != nil {
		v := *ov.MaxChangedLines
		(*dst).MaxChangedLines = &v
	}
	if ov.RequireValidation != nil {
		v := *ov.RequireValidation
		(*dst).RequireValidation = &v
	}
}

// RenderYAML renders a built-in preset as either a minimal preset-backed
// MaintenancePolicy YAML (default) or a fully expanded standalone manifest.
func RenderYAML(name faberv1alpha1.PolicyPreset, opts RenderOptions) (string, error) {
	preset, ok := Get(name)
	if !ok {
		return "", fmt.Errorf("unknown policy preset %q", name)
	}

	ns := strings.TrimSpace(opts.Namespace)
	if ns == "" {
		ns = "faber"
	}
	resName := strings.TrimSpace(opts.Name)
	if resName == "" {
		resName = string(preset.Name)
	}
	repoName := strings.TrimSpace(opts.Repo)
	modelProfile := strings.TrimSpace(opts.ModelProfile)
	schedule := strings.TrimSpace(opts.Schedule)
	tz := strings.TrimSpace(opts.TimeZone)

	pol := faberv1alpha1.MaintenancePolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: faberv1alpha1.GroupVersion.String(),
			Kind:       "MaintenancePolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      resName,
			Namespace: ns,
		},
	}

	if opts.Expanded {
		pol.Spec = *preset.DefaultSpec.DeepCopy()
		pol.Spec.Preset = ""
	} else {
		pol.Spec.Preset = preset.Name
	}

	if opts.Suspended != nil {
		pol.Spec.Suspended = *opts.Suspended
	}

	if repoName != "" {
		pol.Spec.RepositoryRef = faberv1alpha1.LocalObjectRef{Name: repoName}
	}
	if modelProfile != "" {
		pol.Spec.Model.ProfileRef = &faberv1alpha1.LocalObjectRef{Name: modelProfile}
	} else if repoName == "" && preset.Tier == 0 {
		pol.Spec.Model.ProfileRef = &faberv1alpha1.LocalObjectRef{Name: "default-model"}
	}

	if schedule != "" || tz != "" {
		applyCronOverride(&pol.Spec, preset.DefaultSpec.Triggers, schedule, tz)
	}

	raw, err := sigsyaml.Marshal(&pol)
	if err != nil {
		return "", fmt.Errorf("marshal preset %q YAML: %w", preset.Name, err)
	}
	// Strip empty creationTimestamp and status blocks emitted by controller-runtime TypeMeta/ObjectMeta.
	cleaned := cleanMarshaledK8sYAML(string(raw))
	return cleaned, nil
}

func applyCronOverride(spec *faberv1alpha1.MaintenancePolicySpec, defaultTriggers []faberv1alpha1.TriggerSpec, schedule, tz string) {
	triggers := make([]faberv1alpha1.TriggerSpec, len(defaultTriggers))
	for i := range defaultTriggers {
		triggers[i] = *defaultTriggers[i].DeepCopy()
	}
	updated := false
	for i := range triggers {
		if triggers[i].Cron != nil {
			if schedule != "" {
				triggers[i].Cron.Schedule = schedule
			}
			if tz != "" {
				triggers[i].Cron.TimeZone = tz
			}
			updated = true
			break
		}
	}
	if !updated && schedule != "" {
		triggers = append(triggers, faberv1alpha1.TriggerSpec{
			Name: "scheduled",
			Cron: &faberv1alpha1.CronTrigger{
				Schedule:          schedule,
				TimeZone:          tz,
				ConcurrencyPolicy: faberv1alpha1.CronConcurrencyForbid,
			},
		})
	}
	spec.Triggers = triggers
}

func cleanMarshaledK8sYAML(raw string) string {
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "creationTimestamp: null" || trimmed == "status: {}" ||
			trimmed == "model: {}" || trimmed == "policy: {}" ||
			trimmed == "limits: {}" || trimmed == "tools: {}" {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
}

// MergeRBACRules deduplicates extra ClusterRole rules across a list of presets.
func MergeRBACRules(list []Preset) []RBACRule {
	var out []RBACRule
	seen := make(map[string]struct{})
	for _, p := range list {
		for _, r := range p.RBACRules {
			key := strings.Join(r.APIGroups, ",") + "|" + strings.Join(r.Resources, ",") + "|" + strings.Join(r.Verbs, ",")
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, RBACRule{
				APIGroups: append([]string(nil), r.APIGroups...),
				Resources: append([]string(nil), r.Resources...),
				Verbs:     append([]string(nil), r.Verbs...),
			})
		}
	}
	return out
}

// RenderHelmRBACValues renders a Helm values.yaml snippet for rbac.extraClusterRules.
// Returns an empty string when rules is empty.
func RenderHelmRBACValues(rules []RBACRule) string {
	if len(rules) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("rbac:\n  extraClusterRules:\n")
	for _, r := range rules {
		b.WriteString("    - apiGroups:\n")
		for _, g := range r.APIGroups {
			fmt.Fprintf(&b, "        - %q\n", g)
		}
		b.WriteString("      resources:\n")
		for _, res := range r.Resources {
			fmt.Fprintf(&b, "        - %s\n", res)
		}
		b.WriteString("      verbs:\n")
		for _, v := range r.Verbs {
			fmt.Fprintf(&b, "        - %s\n", v)
		}
	}
	return b.String()
}

func cloneRBACRules(in []RBACRule) []RBACRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]RBACRule, len(in))
	for i, r := range in {
		out[i] = RBACRule{
			APIGroups: slices.Clone(r.APIGroups),
			Resources: slices.Clone(r.Resources),
			Verbs:     slices.Clone(r.Verbs),
		}
	}
	return out
}
