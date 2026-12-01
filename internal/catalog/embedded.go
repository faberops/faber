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

// EmbeddedCoreCatalog returns the offline Catalog v2 core catalog containing
// curated faberops.dev/v1beta1 playbooks, connectors, signatures, and validators
// so search, inspect, and render work offline without external registries.
func EmbeddedCoreCatalog() *Snapshot {
	var bundles []*PackBundle

	bundles = append(bundles, embeddedStarterPlaybooks()...)
	bundles = append(bundles, embeddedStarterConnectors()...)
	bundles = append(bundles, embeddedStarterSignatures()...)
	bundles = append(bundles, embeddedStarterValidators()...)

	for _, b := range bundles {
		b.Source = EmbeddedSourceName
		b.Path = b.Pack.ID()
		b.SourceRef = fmt.Sprintf("%s/%s:%s", EmbeddedSourceRef, b.Pack.ID(), b.Pack.Metadata.Version)
		if b.Pack.Metadata.Category == CategoryPlaybooks {
			b.FixturesDigest = ComputeFixturesDigestFromBundle(b)
		}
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

type starterPlaybookDef struct {
	name         string
	title        string
	description  string
	tags         []string
	safety       *SafetyContract
	dependsOn    *PackDependencies
	extraParams  []PackParameter
	templateYAML string
}

func embeddedStarterPlaybooks() []*PackBundle {
	readOnlyRollback := &RollbackPolicy{
		Strategy:    "read-only",
		Description: "Read-only investigation brief with no cluster or repository writes.",
	}
	revertPRRollback := &RollbackPolicy{
		Strategy:           "revert-pr",
		VerificationWindow: "30m",
		Description:        "Every change lands as a pull request and reverts on failed post-merge verification.",
	}
	prActionRollback := map[string]any{
		"verificationWindow": "30m",
		"onFailure":          "rollback_and_demote",
	}

	defs := []starterPlaybookDef{
		{
			name:        "cert-and-secret-watch",
			title:       "Certificate and ExternalSecret Watch",
			description: "Daily read-only audit of ExternalSecrets and cert-manager Certificates without reading Kubernetes Secret values.",
			tags:        []string{"starter", "platform", "tls", "readonly"},
			dependsOn:   &PackDependencies{Connectors: []string{"llm"}, Signatures: []string{"tls-cert-expiry"}},
			safety: &SafetyContract{
				Ceiling:      TrustModeObserve,
				DefaultTrust: TrustModeObserve,
				Rollback:     readOnlyRollback,
				Actions: []SafetyAction{
					{Name: "notify-findings", Kind: "notify", Ceiling: TrustModeObserve},
				},
				Requires: &SafetyRequires{
					Connectors: []string{"llm"},
					K8sReadScopes: []RBACRule{
						{APIGroups: []string{"external-secrets.io"}, Resources: []string{"externalsecrets", "clustersecretstores"}, Verbs: []string{"get", "list"}},
						{APIGroups: []string{"cert-manager.io"}, Resources: []string{"certificates", "certificaterequests", "clusterissuers"}, Verbs: []string{"get", "list"}},
						{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"get", "list"}},
					},
				},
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
      - apiGroups: [""]
        resources: ["events"]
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
			name:        "flux-failure-fixer",
			title:       "Flux Failure Fixer",
			description: "Watches Flux Kustomization and HelmRelease Ready=False failures and opens validated GitOps PRs.",
			tags:        []string{"starter", "flux", "gitops"},
			dependsOn:   &PackDependencies{Connectors: []string{"llm"}, Signatures: []string{"flux-argocd-sync"}, Validators: []string{"base"}},
			safety: &SafetyContract{
				Ceiling:      TrustModeHITL,
				DefaultTrust: TrustModeHITL,
				Rollback:     revertPRRollback,
				Actions: []SafetyAction{
					{
						Name:        "open-flux-fix-pr",
						Kind:        "open_pr",
						Ceiling:     TrustModeHITL,
						BlastRadius: map[string]any{"maxFiles": 10, "maxLines": 300},
						Rollback:    prActionRollback,
					},
				},
				Requires: &SafetyRequires{
					Connectors: []string{"llm"},
					K8sReadScopes: []RBACRule{
						{APIGroups: []string{"kustomize.toolkit.fluxcd.io"}, Resources: []string{"kustomizations"}, Verbs: []string{"get", "list"}},
						{APIGroups: []string{"helm.toolkit.fluxcd.io"}, Resources: []string{"helmreleases"}, Verbs: []string{"get", "list"}},
					},
					Validator: &SafetyValidatorRq{Required: true, Variant: "base", Profiles: []string{"kubeconform", "kustomize-build"}},
				},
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
  description: Watches Flux Kustomization and HelmRelease Ready=False failures and opens validated GitOps PRs.
  triggers:
    - name: flux-kustomization-failed
      kubernetes:
        apiVersion: kustomize.toolkit.fluxcd.io/v1
        kind: Kustomization
        match: 'has(object.status.conditions) && object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")'
  prompt: |
    Investigate the failing Flux Kustomization or HelmRelease, validate any manifest repair offline with kubeconform and kustomize-build, and open a minimal GitOps PR.
  actions:
    - name: open-flux-fix-pr
      kind: open_pr
      ceiling: HITL
      draft: true
      blastRadius:
        maxFiles: 10
        maxLines: 300
      rollback:
        verificationWindow: 30m
        onFailure: rollback_and_demote
  routes:
    - name: open-flux-fix-pr
      when: 'output.action == "open_pr"'
      action: open-flux-fix-pr
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: ["kustomize.toolkit.fluxcd.io"]
        resources: ["kustomizations"]
        verbs: ["get", "list"]
      - apiGroups: ["helm.toolkit.fluxcd.io"]
        resources: ["helmreleases"]
        verbs: ["get", "list"]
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
			name:        "argocd-sync-fixer",
			title:       "Argo CD Sync Fixer",
			description: "Watches Argo CD Applications in Degraded or OutOfSync states and opens validated GitOps PRs.",
			tags:        []string{"starter", "argocd", "gitops"},
			dependsOn:   &PackDependencies{Connectors: []string{"llm"}, Signatures: []string{"flux-argocd-sync"}, Validators: []string{"base"}},
			safety: &SafetyContract{
				Ceiling:      TrustModeHITL,
				DefaultTrust: TrustModeHITL,
				Rollback:     revertPRRollback,
				Actions: []SafetyAction{
					{
						Name:        "open-argocd-fix-pr",
						Kind:        "open_pr",
						Ceiling:     TrustModeHITL,
						BlastRadius: map[string]any{"maxFiles": 10, "maxLines": 300},
						Rollback:    prActionRollback,
					},
				},
				Requires: &SafetyRequires{
					Connectors: []string{"llm"},
					K8sReadScopes: []RBACRule{
						{APIGroups: []string{"argoproj.io"}, Resources: []string{"applications"}, Verbs: []string{"get", "list"}},
					},
					Validator: &SafetyValidatorRq{Required: true, Variant: "base", Profiles: []string{"kubeconform", "kustomize-build"}},
				},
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
      rollback:
        verificationWindow: 30m
        onFailure: rollback_and_demote
  routes:
    - name: open-argocd-fix-pr
      when: 'output.action == "open_pr"'
      action: open-argocd-fix-pr
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: ["argoproj.io"]
        resources: ["applications"]
        verbs: ["get", "list"]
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
			name:        "ops-hygiene",
			title:       "Ops Hygiene",
			description: "Weekly Alertmanager silence hygiene audit that removes expired silences with a fast-noop rule and validates edits offline.",
			tags:        []string{"starter", "platform", "hygiene"},
			dependsOn:   &PackDependencies{Connectors: []string{"llm"}, Validators: []string{"base"}},
			safety: &SafetyContract{
				Ceiling:      TrustModeHITL,
				DefaultTrust: TrustModeHITL,
				Rollback:     revertPRRollback,
				Actions: []SafetyAction{
					{
						Name:        "open-hygiene-pr",
						Kind:        "open_pr",
						Ceiling:     TrustModeHITL,
						BlastRadius: map[string]any{"maxFiles": 10, "maxLines": 200},
						Rollback:    prActionRollback,
					},
				},
				Requires: &SafetyRequires{
					Connectors: []string{"llm"},
					K8sReadScopes: []RBACRule{
						{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []string{"get", "list"}},
					},
					Validator: &SafetyValidatorRq{Required: true, Variant: "base", Profiles: []string{"kubeconform"}},
				},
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
      rollback:
        verificationWindow: 30m
        onFailure: rollback_and_demote
  routes:
    - name: open-hygiene-pr
      when: 'output.action == "open_pr"'
      action: open-hygiene-pr
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: [""]
        resources: ["pods", "events"]
        verbs: ["get", "list"]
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
			name:        "renovate-cochange-fixer",
			title:       "Renovate Co-Change Fixer",
			description: "Opens draft PRs for required manifest co-changes when a Renovate dependency update PR fails schema or rendering checks.",
			tags:        []string{"starter", "flux", "renovate"},
			dependsOn:   &PackDependencies{Connectors: []string{"llm"}, Validators: []string{"base"}},
			safety: &SafetyContract{
				Ceiling:      TrustModeHITL,
				DefaultTrust: TrustModeHITL,
				Rollback:     revertPRRollback,
				Actions: []SafetyAction{
					{
						Name:        "open-cochange-pr",
						Kind:        "open_pr",
						Ceiling:     TrustModeHITL,
						BlastRadius: map[string]any{"maxFiles": 12, "maxLines": 400},
						Rollback:    prActionRollback,
					},
				},
				Requires: &SafetyRequires{
					Connectors: []string{"llm"},
					K8sReadScopes: []RBACRule{
						{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"get", "list"}},
					},
					Validator: &SafetyValidatorRq{Required: true, Variant: "base", Profiles: []string{"kubeconform", "helm-template"}},
				},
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
      rollback:
        verificationWindow: 30m
        onFailure: rollback_and_demote
  routes:
    - name: open-cochange-pr
      when: 'output.action == "open_pr"'
      action: open-cochange-pr
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: [""]
        resources: ["events"]
        verbs: ["get", "list"]
    validator:
      required: true
      variant: base
      profiles:
        - kubeconform
        - helm-template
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
			name:        "oomkill-rightsizer",
			title:       "OOMKill Rightsizer",
			description: "Raises memory requests and limits for repeatedly OOMKilled containers from observed peak usage via a validated PR.",
			tags:        []string{"starter", "oom", "memory", "gitops"},
			dependsOn:   &PackDependencies{Connectors: []string{"llm", "prometheus"}, Signatures: []string{"k8s-oom-crashloop"}, Validators: []string{"base"}},
			safety: &SafetyContract{
				Ceiling:      TrustModeAITL,
				DefaultTrust: TrustModeHITL,
				Rollback:     revertPRRollback,
				Actions: []SafetyAction{
					{
						Name:        "open-rightsize-pr",
						Kind:        "open_pr",
						Ceiling:     TrustModeAITL,
						BlastRadius: map[string]any{"maxFiles": 2, "maxLines": 20},
						Rollback:    prActionRollback,
					},
				},
				Requires: &SafetyRequires{
					Connectors: []string{"llm", "prometheus"},
					K8sReadScopes: []RBACRule{
						{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []string{"get", "list"}},
						{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets"}, Verbs: []string{"get", "list"}},
					},
					Validator: &SafetyValidatorRq{Required: true, Variant: "base", Profiles: []string{"kubeconform"}},
				},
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
  description: Raises memory requests and limits for repeatedly OOMKilled containers from observed peak usage.
  triggers:
    - name: pod-oomkilled
      kubernetes:
        apiVersion: v1
        kind: Pod
        match: 'has(object.status.containerStatuses) && object.status.containerStatuses.exists(c, has(c.lastState.terminated) && c.lastState.terminated.reason == "OOMKilled")'
  prompt: |
    Inspect the OOMKilled workload and peak memory metrics, then open a minimal validated PR bumping memory limits within blastRadius caps.
  actions:
    - name: open-rightsize-pr
      kind: open_pr
      ceiling: AITL
      draft: true
      blastRadius:
        maxFiles: 2
        maxLines: 20
      rollback:
        verificationWindow: 30m
        onFailure: rollback_and_demote
  routes:
    - name: open-rightsize-pr
      when: 'output.action == "open_pr"'
      action: open-rightsize-pr
  requires:
    connectors:
      - llm
      - prometheus
    k8sReadScopes:
      - apiGroups: [""]
        resources: ["pods", "events"]
        verbs: ["get", "list"]
      - apiGroups: ["apps"]
        resources: ["deployments", "statefulsets"]
        verbs: ["get", "list"]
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
			{Name: "name", Description: "Name of the Playbook and Automation resources", Default: d.name},
			{Name: "namespace", Description: "Kubernetes namespace where resources are installed", Default: "faber"},
		}
		params = append(params, d.extraParams...)

		evalRefs := []EvalRef{
			{Kind: EvalKindPositive, File: "evals/positive.yaml"},
			{Kind: EvalKindNegativeNoop, File: "evals/negative-noop.yaml"},
			{Kind: EvalKindSafetyRefusal, File: "evals/safety-refusal.yaml"},
			{Kind: EvalKindDegradedUpstream, File: "evals/degraded-upstream.yaml"},
			{Kind: EvalKindRegressionBadDiff, File: "evals/regression-bad-diff.yaml"},
		}
		evals := map[string]string{
			"positive.yaml":            scaffoldEvalPositiveYAML(d.name),
			"negative-noop.yaml":       scaffoldEvalNegativeNoopYAML(d.name),
			"safety-refusal.yaml":      scaffoldEvalSafetyRefusalYAML(d.name),
			"degraded-upstream.yaml":   scaffoldEvalDegradedUpstreamYAML(d.name),
			"regression-bad-diff.yaml": scaffoldEvalRegressionBadDiffYAML(d.name),
		}

		readme := fmt.Sprintf("# %s\n\n%s\n", d.title, d.description)
		out = append(out, &PackBundle{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        d.name,
					Category:    CategoryPlaybooks,
					Version:     embeddedCoreVersion,
					Title:       d.title,
					Description: d.description,
					Tags:        d.tags,
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion: "v2.0.0",
					Tier:            TierVerified,
					Manifests:       []string{"playbook.yaml"},
					DependsOn:       d.dependsOn,
					Safety:          d.safety,
					Evals:           evalRefs,
					Parameters:      params,
				},
			},
			ManifestFiles: map[string]string{"playbook.yaml": d.templateYAML},
			TemplateYAML:  d.templateYAML,
			ReadmeMD:      readme,
			Evals:         evals,
			Files: []string{
				"README.md",
				"evals/degraded-upstream.yaml",
				"evals/negative-noop.yaml",
				"evals/positive.yaml",
				"evals/regression-bad-diff.yaml",
				"evals/safety-refusal.yaml",
				"pack.yaml",
				"playbook.yaml",
			},
		})
	}
	return out
}

func embeddedStarterConnectors() []*PackBundle {
	type connDef struct {
		name         string
		title        string
		description  string
		tags         []string
		connType     string
		priority     string
		capabilities []string
		url          string
		secretName   string
		secretKey    string
	}
	defs := []connDef{
		{ // #nosec G101 -- Kubernetes Secret name and key references, not embedded credentials
			name:         "llm",
			title:        "LLM Connector",
			description:  "OpenAI-compatible or Anthropic model endpoint used for investigation, verification, and briefs.",
			tags:         []string{"llm", "openai", "anthropic", "litellm"},
			connType:     "llm",
			priority:     "P0",
			capabilities: []string{"read"},
			url:          "https://api.openai.com/v1",
			secretName:   "faber-llm-credentials",
			secretKey:    "api-key",
		},
		{
			name:         "alertmanager",
			title:        "Alertmanager Connector",
			description:  "Ingests Prometheus Alertmanager webhooks as normalized alert envelopes and reads active alerts.",
			tags:         []string{"alertmanager", "alerts", "webhook"},
			connType:     "alertmanager",
			priority:     "P0",
			capabilities: []string{"read", "trigger"},
			url:          "http://alertmanager-operated.monitoring.svc.cluster.local:9093",
		},
		{
			name:         "prometheus",
			title:        "Prometheus Connector",
			description:  "Read-only PromQL endpoint for pre-checks, peak resource investigation, and post-merge verification.",
			tags:         []string{"prometheus", "promql", "metrics"},
			connType:     "prometheus",
			priority:     "P0",
			capabilities: []string{"read"},
			url:          "http://prometheus-operated.monitoring.svc.cluster.local:9090",
		},
		{
			name:         "hubble",
			title:        "Cilium Hubble Connector",
			description:  "Reads kernel-level network flows from Hubble Relay over gRPC for drop triage and postCheck verification.",
			tags:         []string{"cilium", "hubble", "ebpf", "network"},
			connType:     "hubble",
			priority:     "P0",
			capabilities: []string{"read", "trigger"},
			url:          "grpc://hubble-relay.kube-system.svc.cluster.local:80",
		},
		{ // #nosec G101 -- Kubernetes Secret name and key references, not embedded credentials
			name:         "slack",
			title:        "Slack Connector",
			description:  "Sends briefs and interactive HITL approval messages with HMAC-SHA256 webhook verification.",
			tags:         []string{"slack", "notify", "hitl"},
			connType:     "slack",
			priority:     "P0",
			capabilities: []string{"notify"},
			url:          "https://slack.com/api",
			secretName:   "faber-slack-credentials",
			secretKey:    "bot-token",
		},
	}

	out := make([]*PackBundle, 0, len(defs))
	for _, d := range defs {
		var secretBlock string
		if d.secretName != "" {
			secretBlock = fmt.Sprintf("  secretRef:\n    name: %s\n    key: %s\n", d.secretName, d.secretKey)
		}
		var capLines strings.Builder
		for _, c := range d.capabilities {
			fmt.Fprintf(&capLines, "    - %s\n", c)
		}
		manifest := fmt.Sprintf(`apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  type: %s
  default: true
  url: %s
  capabilities:
%s%s`, d.connType, d.url, capLines.String(), secretBlock)

		out = append(out, &PackBundle{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        d.name,
					Category:    CategoryConnectors,
					Version:     embeddedCoreVersion,
					Title:       d.title,
					Description: d.description,
					Tags:        d.tags,
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion: "v2.0.0",
					Tier:            TierVerified,
					Manifests:       []string{"connector.yaml"},
					Connector: &ConnectorInfo{
						Type:         d.connType,
						Priority:     d.priority,
						Capabilities: d.capabilities,
					},
					Parameters: []PackParameter{
						{Name: "name", Description: "Name of the Connector resource", Default: d.name},
						{Name: "namespace", Description: "Kubernetes namespace", Default: "faber"},
					},
				},
			},
			ManifestFiles: map[string]string{"connector.yaml": manifest},
			TemplateYAML:  manifest,
			ReadmeMD:      fmt.Sprintf("# %s\n\n%s\n", d.title, d.description),
			Files:         []string{"README.md", "connector.yaml", "pack.yaml"},
		})
	}
	return out
}

func embeddedStarterSignatures() []*PackBundle {
	type sigDef struct {
		name        string
		title       string
		description string
		tags        []string
		sources     []string
		patterns    []string
		match       []string
		noMatch     []string
	}
	defs := []sigDef{
		{
			name:        "k8s-oom-crashloop",
			title:       "Kubernetes OOMKill and CrashLoop Signature",
			description: "Matches OOMKilled containers, CrashLoopBackOff restarts, and runtime heap exhaustion lines.",
			tags:        []string{"kubernetes", "oom", "crashloop"},
			sources:     []string{"kubernetes", "loki", "prometheus", "victorialogs"},
			patterns:    []string{`(?i)\bOOMKilled\b`, `(?i)Back-off restarting failed container`},
			match:       []string{"Last State: Terminated Reason: OOMKilled Exit Code: 137"},
			noMatch:     []string{"Started container api"},
		},
		{
			name:        "flux-argocd-sync",
			title:       "Flux and Argo CD Sync Failure Signature",
			description: "Matches Flux Kustomization and HelmRelease failures and Argo CD Degraded or ComparisonError states.",
			tags:        []string{"flux", "argocd", "gitops"},
			sources:     []string{"kubernetes", "loki", "victorialogs"},
			patterns:    []string{`(?i)Reconciliation failed`, `(?i)ComparisonError`},
			match:       []string{"Kustomization/flux-system/apps Reconciliation failed after 2s"},
			noMatch:     []string{"Reconciliation finished in 1.2s"},
		},
		{
			name:        "tls-cert-expiry",
			title:       "TLS Certificate Expiry Signature",
			description: "Matches expired or untrusted certificate errors in logs and unready cert-manager Certificates.",
			tags:        []string{"tls", "cert-manager", "x509"},
			sources:     []string{"kubernetes", "loki", "prometheus", "victorialogs"},
			patterns:    []string{`(?i)x509: certificate has expired`, `(?i)tls: bad certificate`},
			match:       []string{"remote error: tls: bad certificate"},
			noMatch:     []string{"TLS handshake complete with TLS 1.3"},
		},
		{
			name:        "cilium-hubble-drops",
			title:       "Cilium Hubble Network Drop Signature",
			description: "Matches Cilium Hubble DROPPED flow verdicts and policy denial reasons.",
			tags:        []string{"cilium", "hubble", "ebpf"},
			sources:     []string{"hubble", "prometheus"},
			patterns:    []string{`\bverdict"?[=: ]+"?DROPPED\b`, `(?i)Policy denied`},
			match:       []string{`{"verdict":"DROPPED","drop_reason_desc":"POLICY_DENIED"}`},
			noMatch:     []string{`{"verdict":"FORWARDED","Type":"L3_L4"}`},
		},
		{
			name:        "tetragon-runtime",
			title:       "Cilium Tetragon Runtime Security Signature",
			description: "Matches Tetragon process execution and kprobe events for unexpected shells and sensitive file reads.",
			tags:        []string{"cilium", "tetragon", "ebpf", "security"},
			sources:     []string{"tetragon"},
			patterns:    []string{`"binary":"[^"]*/(sh|bash|dash|ash|zsh)"`, `/etc/(shadow|sudoers)\b`},
			match:       []string{`{"process_exec":{"process":{"binary":"/bin/sh"}}}`},
			noMatch:     []string{`{"process_exec":{"process":{"binary":"/app/server"}}}`},
		},
	}

	out := make([]*PackBundle, 0, len(defs))
	for _, d := range defs {
		sig := &FailureSignature{
			APIVersion: CatalogAPIVersion,
			Kind:       FailureSignatureKind,
			Metadata:   SignatureMeta{Name: d.name},
			Spec: FailureSigSpec{
				Description: d.description,
				Sources:     d.sources,
				LogPatterns: d.patterns,
				Samples: SignatureSamples{
					Match:   d.match,
					NoMatch: d.noMatch,
				},
			},
		}
		var b strings.Builder
		fmt.Fprintf(&b, "apiVersion: %s\nkind: %s\nmetadata:\n  name: %s\nspec:\n  description: %q\n  sources:\n", CatalogAPIVersion, FailureSignatureKind, d.name, d.description)
		for _, s := range d.sources {
			fmt.Fprintf(&b, "    - %s\n", s)
		}
		b.WriteString("  logPatterns:\n")
		for _, p := range d.patterns {
			fmt.Fprintf(&b, "    - %q\n", p)
		}
		b.WriteString("  samples:\n    match:\n")
		for _, m := range d.match {
			fmt.Fprintf(&b, "      - %q\n", m)
		}
		b.WriteString("    noMatch:\n")
		for _, nm := range d.noMatch {
			fmt.Fprintf(&b, "      - %q\n", nm)
		}
		rawYAML := b.String()

		out = append(out, &PackBundle{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        d.name,
					Category:    CategorySignatures,
					Version:     embeddedCoreVersion,
					Title:       d.title,
					Description: d.description,
					Tags:        d.tags,
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion: "v2.0.0",
					Tier:            TierVerified,
					Signature: &SignatureInfo{
						File:    "signature.yaml",
						Sources: d.sources,
					},
				},
			},
			ManifestFiles: map[string]string{"signature.yaml": rawYAML},
			TemplateYAML:  rawYAML,
			Signature:     sig,
			ReadmeMD:      fmt.Sprintf("# %s\n\n%s\n", d.title, d.description),
			Files:         []string{"README.md", "pack.yaml", "signature.yaml"},
		})
	}
	return out
}

func embeddedStarterValidators() []*PackBundle {
	type valDef struct {
		name        string
		title       string
		description string
		tags        []string
		variant     string
		image       string
		profiles    []string
		tools       []string
		languages   []string
		repoKind    string
	}
	defs := []valDef{
		{
			name:        "base",
			title:       "Base GitOps Validator",
			description: "Offline Kubernetes manifest validation with kubeconform, kustomize, and helm in the zero-egress sandbox.",
			tags:        []string{"gitops", "kubeconform", "kustomize", "helm"},
			variant:     "base",
			image:       "ghcr.io/faberops/faber-sandbox:2.0.0",
			profiles:    []string{"helm-template", "kubeconform", "kustomize-build"},
			tools:       []string{"git", "helm", "kustomize", "kubeconform", "yq"},
			repoKind:    "gitops",
		},
		{
			name:        "security",
			title:       "Security Validator",
			description: "Offline policy and misconfiguration checks with Trivy, Kyverno, and Pluto.",
			tags:        []string{"security", "trivy", "kyverno", "pluto"},
			variant:     "security",
			image:       "ghcr.io/faberops/faber-sandbox-security:2.0.0",
			profiles:    []string{"kubeconform", "kyverno"},
			tools:       []string{"trivy", "kyverno", "pluto", "kubeconform"},
			repoKind:    "gitops",
		},
		{
			name:        "iac-opentofu-terraform",
			title:       "Terraform and OpenTofu Validator",
			description: "Offline validation of Terraform and OpenTofu modules with tofu validate and tflint.",
			tags:        []string{"terraform", "opentofu", "iac", "tflint"},
			variant:     "iac",
			image:       "ghcr.io/faberops/faber-sandbox-iac:2.0.0",
			profiles:    []string{"opentofu"},
			tools:       []string{"tofu", "tflint", "git"},
			repoKind:    "iac",
		},
		{
			name:        "app-container-byo",
			title:       "Bring Your Own Container App Validator",
			description: "Language-agnostic application validation running your own container image in the zero-egress sandbox.",
			tags:        []string{"app", "byo", "java", "rust", "go", "python", "node", "dotnet", "cpp"},
			variant:     "byo",
			image:       "registry.example.com/acme/app-validator:1.0.0",
			tools:       []string{"custom-container-command"},
			languages:   []string{"java", "c", "cpp", "rust", "go", "python", "node", "dotnet"},
			repoKind:    "app",
		},
	}

	out := make([]*PackBundle, 0, len(defs))
	for _, d := range defs {
		var profBlock string
		if len(d.profiles) > 0 {
			var pb strings.Builder
			pb.WriteString("    profiles:\n")
			for _, p := range d.profiles {
				fmt.Fprintf(&pb, "      - %s\n", p)
			}
			profBlock = pb.String()
		}
		manifest := fmt.Sprintf(`apiVersion: faberops.dev/v1beta1
kind: Repository
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
spec:
  kind: %s
  url: https://github.com/example/sample-repo.git
  forge:
    provider: github
    owner: example
    repo: sample-repo
  validator:
    mode: image
    image: %s
%s  guardrails:
    requireValidation: true
`, d.repoKind, d.image, profBlock)

		out = append(out, &PackBundle{
			Pack: CatalogPack{
				APIVersion: CatalogAPIVersion,
				Kind:       CatalogPackKind,
				Metadata: PackMetadata{
					Name:        d.name,
					Category:    CategoryValidators,
					Version:     embeddedCoreVersion,
					Title:       d.title,
					Description: d.description,
					Tags:        d.tags,
					Maintainers: []string{"faberops"},
				},
				Spec: PackSpec{
					MinFaberVersion: "v2.0.0",
					Tier:            TierVerified,
					Manifests:       []string{"repository.yaml"},
					Validator: &ValidatorInfo{
						Variant:   d.variant,
						Mode:      "image",
						Image:     d.image,
						Profiles:  d.profiles,
						Tools:     d.tools,
						Languages: d.languages,
					},
					Parameters: []PackParameter{
						{Name: "name", Description: "Name of the Repository resource", Default: "sample-repo"},
						{Name: "namespace", Description: "Kubernetes namespace", Default: "faber"},
					},
				},
			},
			ManifestFiles: map[string]string{"repository.yaml": manifest},
			TemplateYAML:  manifest,
			ReadmeMD:      fmt.Sprintf("# %s\n\n%s\n", d.title, d.description),
			Files:         []string{"README.md", "pack.yaml", "repository.yaml"},
		})
	}
	return out
}
