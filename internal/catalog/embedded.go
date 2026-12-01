package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/faberops/faber/internal/operator/presets"
)

const embeddedCoreVersion = "1.7.0"

// Snapshot holds an immutable set of loaded catalog packs and their index.
type Snapshot struct {
	Index   *Index        `json:"index"`
	Bundles []*PackBundle `json:"bundles"`
}

// Get returns a cloned PackBundle by "<category>/<name>" ID (or bare name if unique).
func (s *Snapshot) Get(id string) (*PackBundle, bool) {
	if s == nil {
		return nil, false
	}
	norm := NormalizePackID(id)
	for _, b := range s.Bundles {
		if b.Pack.ID() == norm {
			return b.Clone(), true
		}
	}
	// Allow bare pack name lookup when unambiguous.
	var match *PackBundle
	for _, b := range s.Bundles {
		if b.Pack.Metadata.Name == norm {
			if match != nil {
				return nil, false
			}
			match = b
		}
	}
	if match != nil {
		return match.Clone(), true
	}
	return nil, false
}

// GetPack implements PackSource for Snapshot.
func (s *Snapshot) GetPack(_ context.Context, packID string) (*PackBundle, error) {
	b, ok := s.Get(packID)
	if !ok {
		return nil, fmt.Errorf("catalog: pack %q not found", packID)
	}
	return b, nil
}

// EmbeddedCoreCatalog returns the offline core catalog wrapping the five built-in
// starter presets from internal/operator/presets plus built-in starter inputs,
// tools, and outputs packs so catalog search, inspect, and render work offline.
func EmbeddedCoreCatalog() *Snapshot {
	var bundles []*PackBundle

	// 1. Wrap the 5 flagship starter presets as recipe packs.
	for _, p := range presets.List() {
		bundles = append(bundles, presetToPackBundle(p))
	}

	// 2. Add curated offline starter inputs, tools, and outputs packs.
	bundles = append(bundles, embeddedStarterInputs()...)
	bundles = append(bundles, embeddedStarterTools()...)
	bundles = append(bundles, embeddedStarterOutputs()...)

	for _, b := range bundles {
		b.Source = EmbeddedSourceName
		b.Path = b.Pack.ID()
		b.SourceRef = fmt.Sprintf("%s/%s:%s", EmbeddedSourceRef, b.Pack.ID(), b.Pack.Metadata.Version)
		b.Digest = ComputePackDigest(b)
	}

	sortBundles(bundles)
	idx := BuildIndex("faberops-core", embeddedCoreVersion, bundles)
	for i := range idx.Packs {
		idx.Packs[i].Source = EmbeddedSourceName
	}

	return &Snapshot{
		Index:   idx,
		Bundles: bundles,
	}
}

func presetToPackBundle(p presets.Preset) *PackBundle {
	tier := TierReadOnly
	defaultTrust := TrustModeObserve
	if p.Tier >= 1 {
		tier = TierGitOpsPR
		defaultTrust = TrustModeHITL
	}

	params := []PackParameter{
		{
			Name:        "name",
			Description: "MaintenancePolicy resource name",
			Default:     string(p.Name),
		},
		{
			Name:        "namespace",
			Description: "Kubernetes namespace where Faber runs",
			Default:     "faber",
		},
	}

	var tmpl string
	if p.Tier >= 1 {
		params = append(params, PackParameter{
			Name:        "repositoryRef",
			Description: "Name of the GitOpsRepository resource to open PRs against",
			Required:    true,
			Default:     "cluster-gitops",
		})
		tmpl = fmt.Sprintf(`apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  preset: %s
  trustMode: %s
  repositoryRef:
    name: {{ .repositoryRef }}
`, p.Name, defaultTrust)
	} else {
		params = append(params, PackParameter{
			Name:        "modelProfile",
			Description: "Name of the ModelProfile resource used for analysis",
			Default:     "default-model",
		})
		tmpl = fmt.Sprintf(`apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  preset: %s
  trustMode: %s
  model:
    profileRef:
      name: {{ .modelProfile }}
`, p.Name, defaultTrust)
	}

	readRBAC := make([]RBACRule, 0, len(p.RBACRules))
	for _, r := range p.RBACRules {
		readRBAC = append(readRBAC, RBACRule{
			APIGroups: append([]string(nil), r.APIGroups...),
			Resources: append([]string(nil), r.Resources...),
			Verbs:     append([]string(nil), r.Verbs...),
		})
	}

	tags := []string{"embedded", "starter", string(tier)}
	if catTag := strings.ToLower(strings.TrimSpace(p.Category)); catTag != "" {
		tags = append(tags, strings.ReplaceAll(catTag, " ", "-"))
	}

	return &PackBundle{
		Pack: CatalogPack{
			APIVersion: CatalogAPIVersion,
			Kind:       CatalogPackKind,
			Metadata: PackMetadata{
				Name:        string(p.Name),
				Category:    CategoryRecipes,
				Version:     embeddedCoreVersion,
				Title:       p.Title,
				Description: p.Description,
				Tags:        tags,
				Maintainers: []string{"faberops"},
			},
			Spec: PackSpec{
				MinFaberVersion:  "v1.4.0",
				Tier:             tier,
				DefaultTrustMode: defaultTrust,
				Parameters:       params,
				RequiredRBAC: PackRequiredRBAC{
					Read: readRBAC,
				},
			},
		},
		TemplateYAML: tmpl,
		ReadmeMD: fmt.Sprintf(
			"# %s\n\n%s\n\nBuilt-in starter recipe wrapping the `%s` preset.\n",
			p.Title, p.Description, p.Name,
		),
	}
}

func embeddedStarterInputs() []*PackBundle {
	return []*PackBundle{
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "db-pool-logs",
					Category:    CategoryInputs,
					Version:     embeddedCoreVersion,
					Title:       "Database Connection Pool Exhaustion Logs",
					Description: "Watches workload pod logs using the curated db-pool-exhausted signature pack with a zero-cost Kubernetes readiness preCheck.",
					Tags:        []string{"embedded", "logs", "postgres", "pod-log", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the PolicyTemplate is installed", Default: "faber"},
						{Name: "targetNamespace", Description: "Namespace of the workload pods to watch", Required: true, Default: "default"},
						{Name: "appLabel", Description: "Value of the app label selector on target pods", Required: true, Default: "payments-api"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "events"}, Verbs: []string{"get", "list"}},
							{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: PolicyTemplate
metadata:
  name: input-db-pool-logs
  namespace: {{ .namespace }}
spec:
  description: Reusable podLog trigger and readiness preCheck for database connection pool exhaustion.
  triggers:
    - name: db-pool-exhausted-logs
      podLog:
        namespaces:
          - {{ .targetNamespace }}
        labelSelector:
          matchLabels:
            app: {{ .appLabel }}
        signaturePack: db-pool-exhausted
        window: 5m
        minMatches: 3
        maxPods: 10
  preChecks:
    - name: workload-ready
      kubernetes:
        apiVersion: apps/v1
        kind: Deployment
        namespace: {{ .targetNamespace }}
        labelSelector:
          matchLabels:
            app: {{ .appLabel }}
        passWhen: 'count > 0 && items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
  systemPrompt: Investigate database connection pool exhaustion signals detected by db-pool-logs and verify upstream database health before recommending action.
`,
			ReadmeMD: "# Database Connection Pool Exhaustion Logs\n\nReusable `PolicyTemplate` input fragment watching workload pod logs for `db-pool-exhausted` errors.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "flux-v2-watch",
					Category:    CategoryInputs,
					Version:     embeddedCoreVersion,
					Title:       "Flux v2 Reconciliation Failure Watch",
					Description: "Watches Flux Kustomization and HelmRelease objects transitioning to Ready=False.",
					Tags:        []string{"embedded", "flux", "gitops", "k8s-watch", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the PolicyTemplate is installed", Default: "faber"},
						{Name: "fluxNamespace", Description: "Namespace containing Flux Kustomizations and HelmReleases", Default: "flux-system"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{"kustomize.toolkit.fluxcd.io"}, Resources: []string{"kustomizations"}, Verbs: []string{"get", "list", "watch"}},
							{APIGroups: []string{"helm.toolkit.fluxcd.io"}, Resources: []string{"helmreleases"}, Verbs: []string{"get", "list", "watch"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: PolicyTemplate
metadata:
  name: input-flux-v2-watch
  namespace: {{ .namespace }}
spec:
  description: Reusable Kubernetes watch triggers for Flux Kustomization and HelmRelease failures.
  triggers:
    - name: flux-kustomization-failed
      kubernetes:
        apiVersion: kustomize.toolkit.fluxcd.io/v1
        kind: Kustomization
        namespaces:
          - {{ .fluxNamespace }}
        match: 'has(object.status.conditions) && object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")'
    - name: flux-helmrelease-failed
      kubernetes:
        apiVersion: helm.toolkit.fluxcd.io/v2
        kind: HelmRelease
        namespaces:
          - {{ .fluxNamespace }}
        match: 'has(object.status.conditions) && object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")'
  systemPrompt: Investigate failing Flux Kustomization or HelmRelease resources and identify the exact manifest or chart root cause.
`,
			ReadmeMD: "# Flux v2 Reconciliation Failure Watch\n\nReusable `PolicyTemplate` input watching Flux Kustomization and HelmRelease Ready=False transitions.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "argocd-watch",
					Category:    CategoryInputs,
					Version:     embeddedCoreVersion,
					Title:       "Argo CD Application Drift and Health Watch",
					Description: "Watches Argo CD Application resources with OutOfSync or Degraded status.",
					Tags:        []string{"embedded", "argocd", "gitops", "k8s-watch", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the PolicyTemplate is installed", Default: "faber"},
						{Name: "argocdNamespace", Description: "Namespace containing Argo CD Application resources", Default: "argocd"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{"argoproj.io"}, Resources: []string{"applications"}, Verbs: []string{"get", "list", "watch"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: PolicyTemplate
metadata:
  name: input-argocd-watch
  namespace: {{ .namespace }}
spec:
  description: Reusable Kubernetes watch trigger for Argo CD Application sync or health failures.
  triggers:
    - name: argocd-app-degraded
      kubernetes:
        apiVersion: argoproj.io/v1alpha1
        kind: Application
        namespaces:
          - {{ .argocdNamespace }}
        match: '(has(object.status.health) && object.status.health.status == "Degraded") || (has(object.status.sync) && object.status.sync.status == "OutOfSync")'
  systemPrompt: Investigate degraded or out-of-sync Argo CD Application resources and trace the root cause in manifests or live workload events.
`,
			ReadmeMD: "# Argo CD Application Drift and Health Watch\n\nReusable `PolicyTemplate` input watching Argo CD Application health and sync status.\n",
		},
	}
}

func embeddedStarterTools() []*PackBundle {
	return []*PackBundle{
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "observability-victoria",
					Category:    CategoryTools,
					Version:     embeddedCoreVersion,
					Title:       "VictoriaLogs and Prometheus Read-Only Tools",
					Description: "Connects Faber to in-cluster VictoriaLogs and Prometheus MCP servers alongside read-only pod and event inspection.",
					Tags:        []string{"embedded", "observability", "mcp", "victoria-logs", "prometheus", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the ToolProfile is installed", Default: "faber"},
						{Name: "victoriaLogsURL", Description: "Streamable HTTP MCP URL for VictoriaLogs", Default: "http://victoria-logs-mcp.ai.svc.cluster.local:8081/mcp"},
						{Name: "prometheusURL", Description: "Streamable HTTP MCP URL for Prometheus", Default: "http://prometheus-mcp.ai.svc.cluster.local:8080/mcp"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "events"}, Verbs: []string{"get", "list"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: ToolProfile
metadata:
  name: observability-victoria
  namespace: {{ .namespace }}
spec:
  mcp:
    - name: victoria-logs
      url: {{ .victoriaLogsURL }}
    - name: prometheus
      url: {{ .prometheusURL }}
      allowTools:
        - execute_query
        - execute_range_query
  kubernetes:
    - apiGroups:
        - ""
      resources:
        - pods
        - pods/log
        - events
      verbs:
        - get
        - list
`,
			ReadmeMD: "# VictoriaLogs and Prometheus Read-Only Tools\n\nReusable `ToolProfile` connecting VictoriaLogs MCP, Prometheus MCP, and read-only Kubernetes pod/event inspection.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "k8s-flux-readonly",
					Category:    CategoryTools,
					Version:     embeddedCoreVersion,
					Title:       "Kubernetes and Flux Read-Only Tool Profile",
					Description: "Grants read-only Kubernetes inspection across pods, events, Flux Kustomizations, and HelmReleases.",
					Tags:        []string{"embedded", "flux", "kubernetes", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the ToolProfile is installed", Default: "faber"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "events"}, Verbs: []string{"get", "list"}},
							{APIGroups: []string{"kustomize.toolkit.fluxcd.io"}, Resources: []string{"kustomizations"}, Verbs: []string{"get", "list"}},
							{APIGroups: []string{"helm.toolkit.fluxcd.io"}, Resources: []string{"helmreleases"}, Verbs: []string{"get", "list"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: ToolProfile
metadata:
  name: k8s-flux-readonly
  namespace: {{ .namespace }}
spec:
  kubernetes:
    - apiGroups:
        - ""
      resources:
        - pods
        - pods/log
        - events
      verbs:
        - get
        - list
    - apiGroups:
        - kustomize.toolkit.fluxcd.io
      resources:
        - kustomizations
      verbs:
        - get
        - list
    - apiGroups:
        - helm.toolkit.fluxcd.io
      resources:
        - helmreleases
      verbs:
        - get
        - list
`,
			ReadmeMD: "# Kubernetes and Flux Read-Only Tool Profile\n\nRead-only `ToolProfile` scoped to pods, events, Flux Kustomizations, and HelmReleases.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "sandbox-kubeconform",
					Category:    CategoryTools,
					Version:     embeddedCoreVersion,
					Title:       "Offline Kubeconform Sandbox Validator",
					Description: "Enables zero-egress gVisor sandbox validation with offline kubeconform schema checks for GitOps PR workflows.",
					Tags:        []string{"embedded", "sandbox", "kubeconform", "gitops-pr"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierGitOpsPR,
					DefaultTrustMode: TrustModeHITL,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the ToolProfile is installed", Default: "faber"},
						{Name: "variant", Description: "Sandbox image variant", Default: "base", Enum: []string{"base", "security", "iac"}},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: ToolProfile
metadata:
  name: sandbox-kubeconform
  namespace: {{ .namespace }}
spec:
  sandbox:
    variant: {{ .variant }}
`,
			ReadmeMD: "# Offline Kubeconform Sandbox Validator\n\nReusable `ToolProfile` enabling zero-egress sandbox validation with offline `kubeconform`.\n",
		},
	}
}

func embeddedStarterOutputs() []*PackBundle {
	return []*PackBundle{
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "gitops-draft-pr",
					Category:    CategoryOutputs,
					Version:     embeddedCoreVersion,
					Title:       "GitOps Draft Pull Request Action Profile",
					Description: "Opens draft pull requests under HITL governance with auto-merge disabled and PR comment summaries enabled.",
					Tags:        []string{"embedded", "gitops", "pr", "hitl"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierGitOpsPR,
					DefaultTrustMode: TrustModeHITL,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the ActionProfile is installed", Default: "faber"},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: ActionProfile
metadata:
  name: gitops-draft-pr
  namespace: {{ .namespace }}
spec:
  trustMode: HITL
  openPR:
    draft: true
    autoMerge: false
    commentOnPR: true
  createIssue:
    enabled: true
    labels:
      - faber-triage
    dedupeByTitle: true
`,
			ReadmeMD: "# GitOps Draft Pull Request Action Profile\n\nReusable `ActionProfile` for draft GitOps PRs under `HITL` trust mode.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "k8s-safe-restart",
					Category:    CategoryOutputs,
					Version:     embeddedCoreVersion,
					Title:       "Bounded Kubernetes Rollout Restart (HITL)",
					Description: "Executes bounded rollout-restart actions on allowed Deployments or StatefulSets under HITL approval with automatic postCheck rollback and demotion.",
					Tags:        []string{"embedded", "kubernetes", "self-healing", "hitl", "rw"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierRW,
					DefaultTrustMode: TrustModeHITL,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the ActionProfile is installed", Default: "faber"},
						{Name: "targetNamespace", Description: "Allowed namespace for bounded rollout-restart mutations", Required: true, Default: "default"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets"}, Verbs: []string{"get", "list"}},
						},
						Write: []RBACRule{
							{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets"}, Verbs: []string{"patch"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: ActionProfile
metadata:
  name: k8s-safe-restart
  namespace: {{ .namespace }}
spec:
  trustMode: HITL
  k8sAction:
    enabled: true
    allowedOperations:
      - rollout-restart
    allowedNamespaces:
      - {{ .targetNamespace }}
    allowedKinds:
      - Deployment
      - StatefulSet
    maxTargets: 1
    cooldown: 15m
  postCheck:
    enabled: true
    delay: 1m
    timeout: 3m
    onFailure: rollback_and_demote
    kubernetes:
      apiVersion: apps/v1
      kind: Deployment
      namespace: {{ .targetNamespace }}
      passWhen: 'items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
`,
			ReadmeMD: "# Bounded Kubernetes Rollout Restart (HITL)\n\nSafe-by-default `ActionProfile` starting in `HITL` mode with `postCheck` rollback and demotion.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "notify-webhook",
					Category:    CategoryOutputs,
					Version:     embeddedCoreVersion,
					Title:       "Signed Webhook Notification Profile",
					Description: "Delivers HMAC-signed webhook alerts for approvals, circuit breaker trips, PR openings, and notifications.",
					Tags:        []string{"embedded", "notifications", "webhook", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v1.4.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the NotificationProfile is installed", Default: "faber"},
						{Name: "webhookURL", Description: "HTTPS endpoint receiving Faber notifications", Required: true, Default: "https://alerts.example.com/faber"},
						{Name: "secretName", Description: "Kubernetes Secret holding the HMAC signing key", Default: "faber-notify-webhook"},
					},
					RequiredSecrets: []string{"faber-notify-webhook"},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1alpha1
kind: NotificationProfile
metadata:
  name: notify-webhook
  namespace: {{ .namespace }}
spec:
  targets:
    - name: ops-webhook
      type: webhook
      url: {{ .webhookURL }}
      authMode: hmac
      secretRef:
        name: {{ .secretName }}
        key: hmacSecret
      events:
        - waiting_approval
        - circuit_open
        - pr_opened
        - failed
        - notify
`,
			ReadmeMD: "# Signed Webhook Notification Profile\n\nReusable `NotificationProfile` delivering HMAC-authenticated alerts.\n",
		},
	}
}
