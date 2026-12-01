package catalog

import (
	"context"
	"fmt"
	"strings"
)

const embeddedCoreVersion = "2.0.0"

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

// EmbeddedCoreCatalog returns the offline core catalog containing curated
// faberops.dev/v1beta1 starter recipes, inputs, tools, and outputs packs so
// catalog search, inspect, and render work offline without external registries.
func EmbeddedCoreCatalog() *Snapshot {
	var bundles []*PackBundle

	bundles = append(bundles, embeddedStarterRecipes()...)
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

type starterRecipeDef struct {
	name         string
	title        string
	description  string
	categoryTag  string
	tier         Tier
	defaultTrust string
	readRBAC     []RBACRule
	templateYAML string
	extraParams  []PackParameter
}

func embeddedStarterRecipes() []*PackBundle {
	defs := []starterRecipeDef{
		{
			name:         "cert-and-secret-watch",
			title:        "Certificate and ExternalSecret Watch",
			description:  "Daily read-only audit of ExternalSecrets and cert-manager Certificates without reading Kubernetes Secret values.",
			categoryTag:  "platform",
			tier:         TierReadOnly,
			defaultTrust: TrustModeObserve,
			readRBAC: []RBACRule{
				{APIGroups: []string{"external-secrets.io"}, Resources: []string{"externalsecrets", "clustersecretstores"}, Verbs: []string{"get", "list"}},
				{APIGroups: []string{"cert-manager.io"}, Resources: []string{"certificates", "certificaterequests", "clusterissuers"}, Verbs: []string{"get", "list"}},
				{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"get", "list"}},
			},
			extraParams: []PackParameter{
				{Name: "modelConnector", Description: "Name of the llm Connector used for analysis", Default: "default-llm"},
			},
			templateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Daily read-only audit of ExternalSecrets and cert-manager Certificates without reading Secret values.
  triggers:
    - name: daily-cert-and-secret-audit
      cron:
        schedule: "0 7 * * *"
        concurrencyPolicy: Forbid
  prompt: |
    Audit ExternalSecret and cert-manager Certificate status conditions without reading Secret payloads.
    Report failing syncs or certificates within 24 hours of expiry with concise operator fixes.
  actions:
    - name: notify-findings
      kind: notify
      ceiling: Observe
  routes:
    - name: notify-findings
      when: 'output.action == "notify"'
      action: notify-findings
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: ["external-secrets.io"]
        resources: ["externalsecrets", "clustersecretstores"]
        verbs: ["get", "list"]
      - apiGroups: ["cert-manager.io"]
        resources: ["certificates", "certificaterequests", "clusterissuers"]
        verbs: ["get", "list"]
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  playbookRef:
    name: {{ .name }}
  trust: Observe
  overrides:
    modelConnectorRef:
      name: {{ .modelConnector }}
`,
		},
		{
			name:         "flux-failure-fixer",
			title:        "Flux Failure Fixer",
			description:  "Watches Flux Kustomization and HelmRelease Ready=False failures, validates fixes offline with kubeconform, and opens a GitOps PR.",
			categoryTag:  "flux",
			tier:         TierGitOpsPR,
			defaultTrust: TrustModeHITL,
			readRBAC: []RBACRule{
				{APIGroups: []string{"kustomize.toolkit.fluxcd.io"}, Resources: []string{"kustomizations"}, Verbs: []string{"get", "list", "watch"}},
				{APIGroups: []string{"helm.toolkit.fluxcd.io"}, Resources: []string{"helmreleases"}, Verbs: []string{"get", "list", "watch"}},
				{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []string{"get", "list"}},
			},
			extraParams: []PackParameter{
				{Name: "repositoryRef", Description: "Name of the Repository resource to open PRs against", Required: true, Default: "cluster-gitops"},
			},
			templateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Watches Flux Kustomization and HelmRelease failures, validates fixes offline with kubeconform, and opens a GitOps PR.
  triggers:
    - name: flux-kustomization-not-ready
      kubernetes:
        apiVersion: kustomize.toolkit.fluxcd.io/v1
        kind: Kustomization
        match: 'has(object.status.conditions) && object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")'
    - name: flux-helmrelease-not-ready
      kubernetes:
        apiVersion: helm.toolkit.fluxcd.io/v2
        kind: HelmRelease
        match: 'has(object.status.conditions) && object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")'
  prompt: |
    Investigate the failing Flux Kustomization or HelmRelease, identify the manifest or chart root cause, validate the fix offline in the sandbox, and propose a minimal GitOps PR.
  actions:
    - name: open-flux-fix-pr
      kind: open_pr
      ceiling: HITL
      draft: true
      blastRadius:
        maxFiles: 10
        maxLines: 300
  routes:
    - name: open-flux-fix-pr
      when: 'output.action == "open_pr"'
      action: open-flux-fix-pr
  requires:
    connectors:
      - llm
    validator:
      required: true
      variant: base
      profiles:
        - kubeconform
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  playbookRef:
    name: {{ .name }}
  trust: HITL
  repositoryRefs:
    - name: {{ .repositoryRef }}
`,
		},
		{
			name:         "argocd-sync-fixer",
			title:        "Argo CD Sync Fixer",
			description:  "Watches Argo CD Applications in Degraded or OutOfSync states, validates fixes offline with kubeconform and kustomize-build, and opens a PR.",
			categoryTag:  "argocd",
			tier:         TierGitOpsPR,
			defaultTrust: TrustModeHITL,
			readRBAC: []RBACRule{
				{APIGroups: []string{"argoproj.io"}, Resources: []string{"applications"}, Verbs: []string{"get", "list", "watch"}},
				{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []string{"get", "list"}},
			},
			extraParams: []PackParameter{
				{Name: "repositoryRef", Description: "Name of the Repository resource to open PRs against", Required: true, Default: "cluster-gitops"},
			},
			templateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Watches Argo CD Applications in Degraded or OutOfSync states and opens validated GitOps PRs.
  triggers:
    - name: argocd-application-unhealthy
      kubernetes:
        apiVersion: argoproj.io/v1alpha1
        kind: Application
        match: '(has(object.status.health) && object.status.health.status == "Degraded") || (has(object.status.sync) && object.status.sync.status == "OutOfSync")'
  prompt: |
    Investigate the unhealthy or out-of-sync Argo CD Application, validate any manifest repair offline with kubeconform and kustomize-build, and open a minimal GitOps PR.
  actions:
    - name: open-argocd-fix-pr
      kind: open_pr
      ceiling: HITL
      draft: true
      blastRadius:
        maxFiles: 10
        maxLines: 300
  routes:
    - name: open-argocd-fix-pr
      when: 'output.action == "open_pr"'
      action: open-argocd-fix-pr
  requires:
    connectors:
      - llm
    validator:
      required: true
      variant: base
      profiles:
        - kubeconform
        - kustomize-build
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  playbookRef:
    name: {{ .name }}
  trust: HITL
  repositoryRefs:
    - name: {{ .repositoryRef }}
`,
		},
		{
			name:         "ops-hygiene",
			title:        "Ops Hygiene",
			description:  "Weekly Alertmanager silence hygiene audit that removes expired silences with a fast-noop rule and validates edits offline.",
			categoryTag:  "platform",
			tier:         TierGitOpsPR,
			defaultTrust: TrustModeHITL,
			readRBAC: []RBACRule{
				{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []string{"get", "list"}},
			},
			extraParams: []PackParameter{
				{Name: "repositoryRef", Description: "Name of the Repository resource to open PRs against", Required: true, Default: "cluster-gitops"},
			},
			templateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Weekly Alertmanager silence hygiene audit removing expired entries with offline validation.
  triggers:
    - name: weekly-ops-hygiene
      cron:
        schedule: "0 8 * * 1"
        concurrencyPolicy: Forbid
  prompt: |
    Audit repository alert silences and stale operational annotations. Return noop when clean, or open a validated cleanup PR removing expired items.
  actions:
    - name: open-hygiene-pr
      kind: open_pr
      ceiling: HITL
      draft: true
      blastRadius:
        maxFiles: 10
        maxLines: 200
  routes:
    - name: open-hygiene-pr
      when: 'output.action == "open_pr"'
      action: open-hygiene-pr
  requires:
    connectors:
      - llm
    validator:
      required: true
      variant: base
      profiles:
        - kubeconform
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  playbookRef:
    name: {{ .name }}
  trust: HITL
  repositoryRefs:
    - name: {{ .repositoryRef }}
`,
		},
		{
			name:         "renovate-cochange-fixer",
			title:        "Renovate Co-Change Fixer",
			description:  "Opens draft PRs for required manifest co-changes when a Renovate dependency update PR fails schema or rendering checks.",
			categoryTag:  "flux",
			tier:         TierGitOpsPR,
			defaultTrust: TrustModeHITL,
			readRBAC: []RBACRule{
				{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"get", "list"}},
			},
			extraParams: []PackParameter{
				{Name: "repositoryRef", Description: "Name of the Repository resource to open PRs against", Required: true, Default: "cluster-gitops"},
			},
			templateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Opens draft PRs for required manifest co-changes when a Renovate dependency update fails checks.
  triggers:
    - name: renovate-pr-check-failed
      webhook:
        path: /webhooks/renovate
  prompt: |
    Inspect the failing Renovate dependency update, identify renamed chart values or updated CRD fields, validate the co-change offline, and open a draft PR.
  actions:
    - name: open-cochange-pr
      kind: open_pr
      ceiling: HITL
      draft: true
      blastRadius:
        maxFiles: 12
        maxLines: 400
  routes:
    - name: open-cochange-pr
      when: 'output.action == "open_pr"'
      action: open-cochange-pr
  requires:
    connectors:
      - llm
    validator:
      required: true
      variant: base
      profiles:
        - kubeconform
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  playbookRef:
    name: {{ .name }}
  trust: HITL
  repositoryRefs:
    - name: {{ .repositoryRef }}
`,
		},
	}

	out := make([]*PackBundle, 0, len(defs))
	for _, d := range defs {
		params := []PackParameter{
			{
				Name:        "name",
				Description: "Playbook and Automation resource name",
				Default:     d.name,
			},
			{
				Name:        "namespace",
				Description: "Kubernetes namespace where Faber runs",
				Default:     "faber",
			},
		}
		params = append(params, d.extraParams...)

		tags := []string{"embedded", "starter", string(d.tier)}
		if catTag := strings.ToLower(strings.TrimSpace(d.categoryTag)); catTag != "" {
			tags = append(tags, strings.ReplaceAll(catTag, " ", "-"))
		}

		out = append(out, &PackBundle{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        d.name,
					Category:    CategoryRecipes,
					Version:     embeddedCoreVersion,
					Title:       d.title,
					Description: d.description,
					Tags:        tags,
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v2.0.0",
					Tier:             d.tier,
					DefaultTrustMode: d.defaultTrust,
					Parameters:       params,
					RequiredRBAC: PackRequiredRBAC{
						Read: d.readRBAC,
					},
				},
			},
			TemplateYAML: d.templateYAML,
			ReadmeMD: fmt.Sprintf(
				"# %s\n\n%s\n\nBuilt-in v1beta1 starter Playbook and Automation recipe.\n",
				d.title, d.description,
			),
		})
	}
	return out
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
					Description: "Watches workload logs using the curated db-pool-exhausted signature pack with a zero-cost Kubernetes readiness preCheck.",
					Tags:        []string{"embedded", "logs", "postgres", "pod-log", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v2.0.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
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
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: input-db-pool-logs
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Reusable log signature trigger and readiness preCheck for database connection pool exhaustion.
  triggers:
    - name: db-pool-exhausted-logs
      connector:
        connectorType: victorialogs
        query: 'namespace:{{ .targetNamespace }} app:{{ .appLabel }}'
        signaturePack: db-pool-exhausted
        window: 5m
        minMatches: 3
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
  prompt: Investigate database connection pool exhaustion signals detected by db-pool-logs and verify upstream database health before recommending action.
`,
			ReadmeMD: "# Database Connection Pool Exhaustion Logs\n\nReusable `Playbook` input fragment watching workload logs for `db-pool-exhausted` errors.\n",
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
					MinFaberVersion:  "v2.0.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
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
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: input-flux-v2-watch
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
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
  prompt: Investigate failing Flux Kustomization or HelmRelease resources and identify the exact manifest or chart root cause.
`,
			ReadmeMD: "# Flux v2 Reconciliation Failure Watch\n\nReusable `Playbook` input watching Flux Kustomization and HelmRelease Ready=False transitions.\n",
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
					MinFaberVersion:  "v2.0.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
						{Name: "argocdNamespace", Description: "Namespace containing Argo CD Application resources", Default: "argocd"},
					},
					RequiredRBAC: PackRequiredRBAC{
						Read: []RBACRule{
							{APIGroups: []string{"argoproj.io"}, Resources: []string{"applications"}, Verbs: []string{"get", "list", "watch"}},
						},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: input-argocd-watch
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Reusable Kubernetes watch trigger for Argo CD Application sync or health failures.
  triggers:
    - name: argocd-app-degraded
      kubernetes:
        apiVersion: argoproj.io/v1alpha1
        kind: Application
        namespaces:
          - {{ .argocdNamespace }}
        match: '(has(object.status.health) && object.status.health.status == "Degraded") || (has(object.status.sync) && object.status.sync.status == "OutOfSync")'
  prompt: Investigate degraded or out-of-sync Argo CD Application resources and trace the root cause in manifests or live workload events.
`,
			ReadmeMD: "# Argo CD Application Drift and Health Watch\n\nReusable `Playbook` input watching Argo CD Application health and sync status.\n",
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
					Title:       "VictoriaLogs and Prometheus Read-Only Connectors",
					Description: "Connects Faber to in-cluster VictoriaLogs and Prometheus MCP servers via typed Connectors.",
					Tags:        []string{"embedded", "observability", "mcp", "victoria-logs", "prometheus", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v2.0.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Connectors are installed", Default: "faber"},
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
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: victoria-logs-mcp
  namespace: {{ .namespace }}
spec:
  type: mcp
  url: {{ .victoriaLogsURL }}
  capabilities:
    - read
---
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: prometheus-mcp
  namespace: {{ .namespace }}
spec:
  type: mcp
  url: {{ .prometheusURL }}
  capabilities:
    - read
  allowedTools:
    - execute_query
    - execute_range_query
`,
			ReadmeMD: "# VictoriaLogs and Prometheus Read-Only Connectors\n\nReusable `Connector` definitions for VictoriaLogs MCP and Prometheus MCP.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "k8s-flux-readonly",
					Category:    CategoryTools,
					Version:     embeddedCoreVersion,
					Title:       "Kubernetes and Flux Read-Only Scope",
					Description: "Declares read-only Kubernetes inspection scopes across pods, events, Flux Kustomizations, and HelmReleases.",
					Tags:        []string{"embedded", "flux", "kubernetes", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v2.0.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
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
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: k8s-flux-readonly
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Read-only Kubernetes and Flux investigation scope.
  prompt: Inspect pods, events, Flux Kustomizations, and HelmReleases read-only and summarize any reconciliation blockers.
  requires:
    k8sReadScopes:
      - apiGroups: [""]
        resources: ["pods", "pods/log", "events"]
        verbs: ["get", "list"]
      - apiGroups: ["kustomize.toolkit.fluxcd.io"]
        resources: ["kustomizations"]
        verbs: ["get", "list"]
      - apiGroups: ["helm.toolkit.fluxcd.io"]
        resources: ["helmreleases"]
        verbs: ["get", "list"]
`,
			ReadmeMD: "# Kubernetes and Flux Read-Only Scope\n\nRead-only `Playbook` scoped to pods, events, Flux Kustomizations, and HelmReleases.\n",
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
					MinFaberVersion:  "v2.0.0",
					Tier:             TierGitOpsPR,
					DefaultTrustMode: TrustModeHITL,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
						{Name: "variant", Description: "Sandbox image variant", Default: "base", Enum: []string{"base", "security", "iac"}},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: sandbox-kubeconform
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Enables zero-egress sandbox validation with offline kubeconform schema checks.
  prompt: Validate all proposed manifest diffs offline with kubeconform in the isolated sandbox before proposing changes.
  requires:
    validator:
      required: true
      variant: {{ .variant }}
      profiles:
        - kubeconform
`,
			ReadmeMD: "# Offline Kubeconform Sandbox Validator\n\nReusable `Playbook` validator declaration enabling zero-egress sandbox validation with offline `kubeconform`.\n",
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
					Title:       "GitOps Draft Pull Request Action Contract",
					Description: "Opens draft pull requests under HITL governance with auto-merge disabled and deduplicated triage issues.",
					Tags:        []string{"embedded", "gitops", "pr", "hitl"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v2.0.0",
					Tier:             TierGitOpsPR,
					DefaultTrustMode: TrustModeHITL,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
					},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: gitops-draft-pr
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Reusable draft GitOps PR and triage issue action contract under HITL governance.
  prompt: Propose validated minimal GitOps pull requests as drafts or create a deduplicated triage issue when manual intervention is required.
  actions:
    - name: open-draft-pr
      kind: open_pr
      ceiling: HITL
      draft: true
      autoMerge: false
      blastRadius:
        maxFiles: 10
        maxLines: 300
    - name: triage-issue
      kind: create_issue
      ceiling: HITL
      dedupeByTitle: true
      labels:
        - faber-triage
`,
			ReadmeMD: "# GitOps Draft Pull Request Action Contract\n\nReusable `Playbook` action contract for draft GitOps PRs under `HITL` trust level.\n",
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
					MinFaberVersion:  "v2.0.0",
					Tier:             TierRW,
					DefaultTrustMode: TrustModeHITL,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Playbook is installed", Default: "faber"},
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
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: k8s-safe-restart
  namespace: {{ .namespace }}
spec:
  version: "2.0.0"
  description: Bounded rollout-restart action under HITL governance with automatic postCheck rollback and demotion.
  prompt: Verify workload health and upstream dependencies before proposing a single-target rollout-restart under HITL approval.
  actions:
    - name: rollout-restart
      kind: k8s_action
      ceiling: HITL
      k8sOperations:
        - rollout-restart
      blastRadius:
        namespaces:
          - {{ .targetNamespace }}
        kinds:
          - Deployment
          - StatefulSet
        maxObjects: 1
      rollback:
        snapshot: true
        postCheckDelay: 1m
        postCheckTimeout: 3m
        onFailure: rollback_and_demote
        postCheck:
          name: deployment-ready
          kubernetes:
            apiVersion: apps/v1
            kind: Deployment
            namespace: {{ .targetNamespace }}
            passWhen: 'items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
`,
			ReadmeMD: "# Bounded Kubernetes Rollout Restart (HITL)\n\nSafe-by-default `Playbook` starting in `HITL` mode with `postCheck` rollback and demotion.\n",
		},
		{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        "notify-webhook",
					Category:    CategoryOutputs,
					Version:     embeddedCoreVersion,
					Title:       "Signed Webhook Notification Connector",
					Description: "Delivers HMAC-signed webhook alerts for approvals, circuit breaker trips, PR openings, and notifications.",
					Tags:        []string{"embedded", "notifications", "webhook", "readonly"},
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion:  "v2.0.0",
					Tier:             TierReadOnly,
					DefaultTrustMode: TrustModeObserve,
					Parameters: []PackParameter{
						{Name: "namespace", Description: "Namespace where the Connector is installed", Default: "faber"},
						{Name: "webhookURL", Description: "HTTPS endpoint receiving Faber notifications", Required: true, Default: "https://alerts.example.com/faber"},
						{Name: "secretName", Description: "Kubernetes Secret holding the HMAC signing key", Default: "faber-notify-webhook"},
					},
					RequiredSecrets: []string{"faber-notify-webhook"},
				},
			},
			TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: ops-webhook
  namespace: {{ .namespace }}
spec:
  type: webhook
  url: {{ .webhookURL }}
  capabilities:
    - notify
  secretRef:
    name: {{ .secretName }}
    key: hmacSecret
  config:
    authMode: hmac
`,
			ReadmeMD: "# Signed Webhook Notification Connector\n\nReusable `Connector` delivering HMAC-authenticated alerts.\n",
		},
	}
}
