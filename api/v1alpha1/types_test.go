package v1alpha1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/ext"
	"go.yaml.in/yaml/v3"
	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	celvalidator "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	schemadefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	schemapruning "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	sigsyaml "sigs.k8s.io/yaml"
)

func TestAddToScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme failed: %v", err)
	}

	for _, kind := range []string{
		"ActionProfile",
		"GitOpsRepository",
		"MaintenancePolicy",
		"ModelProfile",
		"NotificationProfile",
		"PolicyTemplate",
		"RemediationRun",
		"TargetCluster",
		"ToolProfile",
	} {
		gvk := GroupVersion.WithKind(kind)
		if !scheme.Recognizes(gvk) {
			t.Errorf("scheme does not recognize %s", gvk)
		}
	}
}

func TestEffectiveDenyPathsAlwaysIncludesHardBaseline(t *testing.T) {
	g := RepoGuardrails{
		DenyPaths: []string{"secrets/**", "flux/**"},
	}
	got := g.EffectiveDenyPaths()
	want := []string{"talos/**", ".github/workflows/**", "flux/**", "secrets/**"}
	if len(got) != len(want) {
		t.Fatalf("EffectiveDenyPaths() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("EffectiveDenyPaths()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestValidateStatusSize(t *testing.T) {
	small := &RemediationRunStatus{
		Phase:         RunPhaseSucceeded,
		Tier:          1,
		Steps:         4,
		TranscriptRef: "run:abc-123",
		Usage: &TokenUsage{
			InputTokens:  1200,
			CachedTokens: 800,
			OutputTokens: 300,
			CostUSD:      "0.012",
		},
	}
	if err := ValidateStatusSize(small); err != nil {
		t.Fatalf("expected small status to pass, got error: %v", err)
	}

	oversized := &RemediationRunStatus{
		Phase: RunPhaseSucceeded,
		Output: &apiextensionsv1.JSON{
			Raw: append([]byte(`{"blob":"`), append(bytes.Repeat([]byte("a"), MaxRemediationRunStatusBytes), []byte(`"}`)...)...),
		},
	}
	if err := ValidateStatusSize(oversized); err == nil {
		t.Fatalf("expected oversized status to fail validation")
	}
}

func TestDeepCopyIndependence(t *testing.T) {
	orig := &GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: GitOpsRepositorySpec{
			GitHub: &GitHubConfig{Owner: "janpuc", Repo: "home-ops", AppID: 1, InstallationID: 2},
			Forge: &ForgeConfig{
				Provider:       ForgeProviderGitLab,
				Owner:          "platform/team",
				Repo:           "infra",
				TokenSecretRef: &SecretKeyRef{Name: "gitlab-token", Key: "token"},
			},
			Guardrails: RepoGuardrails{
				DenyPaths: []string{"talos/**"},
			},
		},
	}
	copied := orig.DeepCopy()
	copied.Spec.Guardrails.DenyPaths[0] = "changed/**"
	copied.Spec.GitHub.Owner = "other"
	copied.Spec.Forge.TokenSecretRef.Name = "mutated"
	if orig.Spec.Guardrails.DenyPaths[0] != "talos/**" {
		t.Fatalf("DeepCopy mutated original DenyPaths")
	}
	if orig.Spec.GitHub.Owner != "janpuc" {
		t.Fatalf("DeepCopy mutated original GitHub.Owner")
	}
	if orig.Spec.Forge.TokenSecretRef.Name != "gitlab-token" {
		t.Fatalf("DeepCopy mutated original Forge.TokenSecretRef")
	}
}

func TestEffectiveForge(t *testing.T) {
	cases := []struct {
		name string
		spec GitOpsRepositorySpec
		want ResolvedForge
	}{
		{
			name: "legacy spec.github defaults",
			spec: GitOpsRepositorySpec{
				GitHub: &GitHubConfig{
					Owner:          "janpuc",
					Repo:           "home-ops",
					AppID:          10,
					InstallationID: 20,
				},
			},
			want: ResolvedForge{
				Provider:      ForgeProviderGitHub,
				WebURL:        "https://github.com/janpuc/home-ops",
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
			},
		},
		{
			name: "github enterprise apiBaseUrl",
			spec: GitOpsRepositorySpec{
				GitHub: &GitHubConfig{
					Owner:         "org",
					Repo:          "gitops",
					DefaultBranch: "prod",
					BranchPrefix:  "bot/",
					APIBaseURL:    "https://ghe.example.com/api/v3/",
				},
			},
			want: ResolvedForge{
				Provider:      ForgeProviderGitHub,
				BaseURL:       "https://ghe.example.com/api/v3",
				WebURL:        "https://ghe.example.com/org/gitops",
				Owner:         "org",
				Repo:          "gitops",
				DefaultBranch: "prod",
				BranchPrefix:  "bot/",
			},
		},
		{
			name: "gitlab default saas with nested group",
			spec: GitOpsRepositorySpec{
				Forge: &ForgeConfig{
					Provider:       ForgeProviderGitLab,
					Owner:          "platform/k8s",
					Repo:           "fleet",
					TokenSecretRef: &SecretKeyRef{Name: "gl-tok", Key: "token"},
				},
			},
			want: ResolvedForge{
				Provider:       ForgeProviderGitLab,
				WebURL:         "https://gitlab.com/platform/k8s/fleet",
				Owner:          "platform/k8s",
				Repo:           "fleet",
				DefaultBranch:  "main",
				BranchPrefix:   "agent/",
				TokenSecretRef: &SecretKeyRef{Name: "gl-tok", Key: "token"},
			},
		},
		{
			name: "self-hosted gitlab strips /api/v4 for web url",
			spec: GitOpsRepositorySpec{
				Forge: &ForgeConfig{
					Provider:       ForgeProviderGitLab,
					BaseURL:        "https://git.internal.example/api/v4/",
					Owner:          "ops",
					Repo:           "clusters",
					DefaultBranch:  "master",
					BranchPrefix:   "faber/",
					TokenSecretRef: &SecretKeyRef{Name: "gl-tok", Key: "token"},
				},
			},
			want: ResolvedForge{
				Provider:       ForgeProviderGitLab,
				BaseURL:        "https://git.internal.example/api/v4",
				WebURL:         "https://git.internal.example/ops/clusters",
				Owner:          "ops",
				Repo:           "clusters",
				DefaultBranch:  "master",
				BranchPrefix:   "faber/",
				TokenSecretRef: &SecretKeyRef{Name: "gl-tok", Key: "token"},
			},
		},
		{
			name: "forgejo self-hosted strips /api/v1 for web url",
			spec: GitOpsRepositorySpec{
				Forge: &ForgeConfig{
					Provider:       ForgeProviderForgejo,
					BaseURL:        "https://code.example.org/api/v1",
					Owner:          "infra",
					Repo:           "home-ops",
					TokenSecretRef: &SecretKeyRef{Name: "fj-tok", Key: "token"},
				},
			},
			want: ResolvedForge{
				Provider:       ForgeProviderForgejo,
				BaseURL:        "https://code.example.org/api/v1",
				WebURL:         "https://code.example.org/infra/home-ops",
				Owner:          "infra",
				Repo:           "home-ops",
				DefaultBranch:  "main",
				BranchPrefix:   "agent/",
				TokenSecretRef: &SecretKeyRef{Name: "fj-tok", Key: "token"},
			},
		},
		{
			name: "empty spec returns empty provider with default branch and prefix",
			spec: GitOpsRepositorySpec{},
			want: ResolvedForge{
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.spec.EffectiveForge()
			if got.Provider != tc.want.Provider ||
				got.BaseURL != tc.want.BaseURL ||
				got.WebURL != tc.want.WebURL ||
				got.Owner != tc.want.Owner ||
				got.Repo != tc.want.Repo ||
				got.DefaultBranch != tc.want.DefaultBranch ||
				got.BranchPrefix != tc.want.BranchPrefix {
				t.Fatalf("EffectiveForge() = %+v, want %+v", got, tc.want)
			}
			if (got.TokenSecretRef == nil) != (tc.want.TokenSecretRef == nil) {
				t.Fatalf("EffectiveForge().TokenSecretRef = %+v, want %+v", got.TokenSecretRef, tc.want.TokenSecretRef)
			}
			if got.TokenSecretRef != nil && *got.TokenSecretRef != *tc.want.TokenSecretRef {
				t.Fatalf("EffectiveForge().TokenSecretRef = %+v, want %+v", got.TokenSecretRef, tc.want.TokenSecretRef)
			}
		})
	}
}

func TestCRDCELValidationRules(t *testing.T) {
	loadCRD := func(filename string) *apiextensionsv1.CustomResourceDefinition {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", filename))
		if err != nil {
			t.Fatalf("read CRD %s: %v", filename, err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := sigsyaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("unmarshal CRD %s: %v", filename, err)
		}
		if len(crd.Spec.Versions) == 0 || crd.Spec.Versions[0].Schema == nil || crd.Spec.Versions[0].Schema.OpenAPIV3Schema == nil {
			t.Fatalf("CRD %s missing OpenAPI schema", filename)
		}
		return &crd
	}

	evalRules := func(rules []apiextensionsv1.ValidationRule, selfObj map[string]any) bool {
		t.Helper()
		env, err := cel.NewEnv(
			cel.Variable("self", cel.DynType),
			ext.Strings(),
		)
		if err != nil {
			t.Fatalf("cel.NewEnv: %v", err)
		}
		for _, r := range rules {
			ast, issues := env.Compile(r.Rule)
			if issues != nil && issues.Err() != nil {
				t.Fatalf("compile CEL rule %q: %v", r.Rule, issues.Err())
			}
			prg, err := env.Program(ast)
			if err != nil {
				t.Fatalf("program CEL rule %q: %v", r.Rule, err)
			}
			out, _, err := prg.Eval(map[string]any{"self": selfObj})
			if err != nil {
				t.Fatalf("eval CEL rule %q on %+v: %v", r.Rule, selfObj, err)
			}
			b, ok := out.Value().(bool)
			if !ok {
				t.Fatalf("CEL rule %q returned non-bool %T", r.Rule, out.Value())
			}
			if !b {
				return false
			}
		}
		return true
	}

	repoCRD := loadCRD("faberops.dev_gitopsrepositories.yaml")
	repoRules := repoCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].XValidations
	if len(repoRules) < 1 {
		t.Fatalf("expected x-kubernetes-validations on GitOpsRepository.spec")
	}
	if evalRules(repoRules, map[string]any{}) {
		t.Errorf("expected empty GitOpsRepository.spec to fail CEL validation")
	}
	if !evalRules(repoRules, map[string]any{"github": map[string]any{"owner": "janpuc", "repo": "home-ops"}}) {
		t.Errorf("expected github-only GitOpsRepository.spec to pass CEL validation")
	}
	if !evalRules(repoRules, map[string]any{"forge": map[string]any{"provider": "gitlab", "owner": "o", "repo": "r"}}) {
		t.Errorf("expected forge-only GitOpsRepository.spec to pass CEL validation")
	}

	policyCRD := loadCRD("faberops.dev_maintenancepolicies.yaml")
	policySpecSchema := policyCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	policyRules := policySpecSchema.XValidations
	if len(policyRules) < 1 {
		t.Fatalf("expected >= 1 x-kubernetes-validations on MaintenancePolicy.spec, got %d", len(policyRules))
	}
	triggersSchema := policySpecSchema.Properties["triggers"]
	if triggersSchema.MaxItems == nil || *triggersSchema.MaxItems <= 0 {
		t.Fatalf("expected maxItems bound on MaintenancePolicy.spec.triggers")
	}
	k8sTriggerSchema := triggersSchema.Items.Schema.Properties["kubernetes"]
	k8sTriggerRules := k8sTriggerSchema.XValidations
	if len(k8sTriggerRules) < 1 {
		t.Fatalf("expected x-kubernetes-validations on MaintenancePolicy.spec.triggers[].kubernetes")
	}

	// Secret trigger in core v1 or empty apiVersion must be rejected.
	if evalRules(k8sTriggerRules, map[string]any{"apiVersion": "v1", "kind": "Secret"}) {
		t.Errorf("expected core v1 Secret trigger to fail CEL validation")
	}
	if evalRules(k8sTriggerRules, map[string]any{"apiVersion": "", "kind": "secret"}) {
		t.Errorf("expected empty apiVersion secret trigger to fail CEL validation")
	}
	// Non-Secret or non-core Secret CRDs (e.g. external-secrets.io/v1 ExternalSecret) must pass.
	if !evalRules(k8sTriggerRules, map[string]any{"apiVersion": "external-secrets.io/v1", "kind": "ExternalSecret"}) {
		t.Errorf("expected non-Secret trigger to pass CEL validation")
	}

	// DiffPolicy bounds checks and systemPrompt/preset requirement.
	if !evalRules(policyRules, map[string]any{
		"systemPrompt": "Check cluster health",
		"diffPolicy":   map[string]any{"maxChangedFiles": int64(1000), "maxChangedLines": int64(50000)},
	}) {
		t.Errorf("expected boundary diffPolicy (1000/50000) to pass CEL validation")
	}
	if !evalRules(policyRules, map[string]any{
		"preset": "cert-and-secret-watch",
	}) {
		t.Errorf("expected preset-only MaintenancePolicy.spec to pass CEL validation")
	}
	if !evalRules(policyRules, map[string]any{
		"templateRef": map[string]any{"name": "org-template"},
	}) {
		t.Errorf("expected templateRef-only MaintenancePolicy.spec to pass CEL validation")
	}
	if evalRules(policyRules, map[string]any{
		"preset":      "cert-and-secret-watch",
		"templateRef": map[string]any{"name": "org-template"},
	}) {
		t.Errorf("expected MaintenancePolicy.spec with both preset and templateRef to fail CEL validation")
	}
	if evalRules(policyRules, map[string]any{}) {
		t.Errorf("expected MaintenancePolicy.spec with none of systemPrompt, preset, or templateRef to fail CEL validation")
	}
	if evalRules(policyRules, map[string]any{
		"systemPrompt": "",
		"preset":       "",
	}) {
		t.Errorf("expected MaintenancePolicy.spec with empty systemPrompt and empty preset to fail CEL validation")
	}
	if evalRules(policyRules, map[string]any{
		"systemPrompt": "Check cluster health",
		"diffPolicy":   map[string]any{"maxChangedFiles": int64(1001), "maxChangedLines": int64(500)},
	}) {
		t.Errorf("expected diffPolicy.maxChangedFiles=1001 to fail CEL validation")
	}
	if evalRules(policyRules, map[string]any{
		"systemPrompt": "Check cluster health",
		"diffPolicy":   map[string]any{"maxChangedFiles": int64(10), "maxChangedLines": int64(50001)},
	}) {
		t.Errorf("expected diffPolicy.maxChangedLines=50001 to fail CEL validation")
	}

	tmplCRD := loadCRD("faberops.dev_policytemplates.yaml")
	tmplSpecSchema := tmplCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	tmplRules := tmplSpecSchema.XValidations
	if len(tmplRules) < 2 {
		t.Fatalf("expected >= 2 x-kubernetes-validations on PolicyTemplate.spec, got %d", len(tmplRules))
	}
	if !evalRules(tmplRules, map[string]any{"systemPrompt": "Audit workloads"}) {
		t.Errorf("expected systemPrompt-only PolicyTemplate.spec to pass CEL validation")
	}
	if !evalRules(tmplRules, map[string]any{"preset": "flux-failure-fixer"}) {
		t.Errorf("expected preset-only PolicyTemplate.spec to pass CEL validation")
	}
	if evalRules(tmplRules, map[string]any{}) {
		t.Errorf("expected empty PolicyTemplate.spec to fail CEL validation")
	}
	if evalRules(tmplRules, map[string]any{
		"systemPrompt": "Audit workloads",
		"diffPolicy":   map[string]any{"maxChangedFiles": int64(1001)},
	}) {
		t.Errorf("expected PolicyTemplate diffPolicy.maxChangedFiles=1001 to fail CEL validation")
	}
	if evalRules(tmplRules, map[string]any{
		"systemPrompt": "Audit workloads",
		"diffPolicy":   map[string]any{"maxChangedLines": int64(50001)},
	}) {
		t.Errorf("expected PolicyTemplate diffPolicy.maxChangedLines=50001 to fail CEL validation")
	}
	tmplTriggersSchema := tmplSpecSchema.Properties["triggers"]
	if tmplTriggersSchema.MaxItems == nil || *tmplTriggersSchema.MaxItems != 32 {
		t.Fatalf("expected maxItems=32 on PolicyTemplate.spec.triggers")
	}
	if !slices.Contains(tmplCRD.Spec.Names.ShortNames, "fpt") {
		t.Errorf("expected PolicyTemplate shortName fpt, got %v", tmplCRD.Spec.Names.ShortNames)
	}

	notifCRD := loadCRD("faberops.dev_notificationprofiles.yaml")
	notifTargetsSchema := notifCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["targets"]
	if notifTargetsSchema.MinItems == nil || *notifTargetsSchema.MinItems != 1 {
		t.Fatalf("expected minItems=1 on NotificationProfile.spec.targets")
	}
	if notifTargetsSchema.MaxItems == nil || *notifTargetsSchema.MaxItems != 32 {
		t.Fatalf("expected maxItems=32 on NotificationProfile.spec.targets")
	}
	if !slices.Contains(notifCRD.Spec.Names.ShortNames, "fnp") {
		t.Errorf("expected NotificationProfile shortName fnp, got %v", notifCRD.Spec.Names.ShortNames)
	}

	// TriggerSpec requires at least one of the 7 trigger types.
	triggerItemRules := triggersSchema.Items.Schema.XValidations
	if len(triggerItemRules) < 1 {
		t.Fatalf("expected x-kubernetes-validations on MaintenancePolicy.spec.triggers[]")
	}
	if evalRules(triggerItemRules, map[string]any{"name": "empty"}) {
		t.Errorf("expected empty TriggerSpec to fail CEL validation")
	}
	for _, field := range []string{"cron", "webhook", "kubernetes", "logQuery", "podLog", "metricQuery", "httpPoll"} {
		if !evalRules(triggerItemRules, map[string]any{field: map[string]any{}}) {
			t.Errorf("expected TriggerSpec with %q set to pass CEL validation", field)
		}
	}

	logQueryRules := triggersSchema.Items.Schema.Properties["logQuery"].XValidations
	if evalRules(logQueryRules, map[string]any{"backend": "victorialogs", "url": "http://vl:9428"}) {
		t.Errorf("expected logQuery without query or signaturePack to fail CEL validation")
	}
	if !evalRules(logQueryRules, map[string]any{"backend": "victorialogs", "url": "http://vl:9428", "signaturePack": "db-pool-exhausted"}) {
		t.Errorf("expected logQuery with signaturePack to pass CEL validation")
	}

	podLogRules := triggersSchema.Items.Schema.Properties["podLog"].XValidations
	if evalRules(podLogRules, map[string]any{}) {
		t.Errorf("expected podLog without patterns or signaturePack to fail CEL validation")
	}
	if !evalRules(podLogRules, map[string]any{"patterns": []any{"SQLSTATE 08006"}}) {
		t.Errorf("expected podLog with patterns to pass CEL validation")
	}

	// PreCheckSpec requires exactly one backend and forbids core v1 Secret in kubernetes preCheck.
	preChecksSchema := policySpecSchema.Properties["preChecks"]
	preCheckRules := preChecksSchema.Items.Schema.XValidations
	if evalRules(preCheckRules, map[string]any{"name": "none"}) {
		t.Errorf("expected empty preCheck to fail CEL validation")
	}
	if evalRules(preCheckRules, map[string]any{"name": "both", "http": map[string]any{}, "prometheus": map[string]any{}}) {
		t.Errorf("expected preCheck with multiple backends to fail CEL validation")
	}
	if !evalRules(preCheckRules, map[string]any{"name": "prom", "prometheus": map[string]any{}}) {
		t.Errorf("expected preCheck with single backend to pass CEL validation")
	}
	k8sPreCheckRules := preChecksSchema.Items.Schema.Properties["kubernetes"].XValidations
	if evalRules(k8sPreCheckRules, map[string]any{"apiVersion": "v1", "kind": "Secret"}) {
		t.Errorf("expected core v1 Secret preCheck to fail CEL validation")
	}
	if !evalRules(k8sPreCheckRules, map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}) {
		t.Errorf("expected Deployment preCheck to pass CEL validation")
	}

	// OCI and HTTPFetch wildcard rejection on both MaintenancePolicy.spec.tools and ToolProfile.spec.
	toolCRD := loadCRD("faberops.dev_toolprofiles.yaml")
	toolSpecSchema := toolCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	for _, ociRules := range [][]apiextensionsv1.ValidationRule{
		policySpecSchema.Properties["tools"].Properties["oci"].XValidations,
		toolSpecSchema.Properties["oci"].XValidations,
	} {
		if len(ociRules) < 1 {
			t.Fatalf("expected x-kubernetes-validations on oci tool config")
		}
		if evalRules(ociRules, map[string]any{"enabled": true, "allowedRegistries": []any{"*"}}) {
			t.Errorf("expected wildcard '*' in oci.allowedRegistries to fail CEL validation")
		}
		if evalRules(ociRules, map[string]any{"enabled": true, "allowedRegistries": []any{"*.ghcr.io"}}) {
			t.Errorf("expected partial wildcard '*.ghcr.io' in oci.allowedRegistries to fail CEL validation")
		}
		if !evalRules(ociRules, map[string]any{"enabled": true, "allowedRegistries": []any{"ghcr.io", "registry.k8s.io"}}) {
			t.Errorf("expected explicit registries in oci.allowedRegistries to pass CEL validation")
		}
	}
	for _, httpRules := range [][]apiextensionsv1.ValidationRule{
		policySpecSchema.Properties["tools"].Properties["httpFetch"].XValidations,
		toolSpecSchema.Properties["httpFetch"].XValidations,
	} {
		if len(httpRules) < 1 {
			t.Fatalf("expected x-kubernetes-validations on httpFetch tool config")
		}
		if evalRules(httpRules, map[string]any{"enabled": true, "allowedHosts": []any{"*"}}) {
			t.Errorf("expected wildcard '*' in httpFetch.allowedHosts to fail CEL validation")
		}
		if evalRules(httpRules, map[string]any{"enabled": true, "allowedHosts": []any{"*.github.com"}}) {
			t.Errorf("expected partial wildcard '*.github.com' in httpFetch.allowedHosts to fail CEL validation")
		}
		if !evalRules(httpRules, map[string]any{"enabled": true, "allowedHosts": []any{"api.osv.dev"}}) {
			t.Errorf("expected explicit hosts in httpFetch.allowedHosts to pass CEL validation")
		}
	}

	// ActionProfile shortNames, K8sAction forbidden kinds, enabled constraints, and Auto + destructive op guard.
	apCRD := loadCRD("faberops.dev_actionprofiles.yaml")
	if !slices.Contains(apCRD.Spec.Names.ShortNames, "fap") || !slices.Contains(apCRD.Spec.Names.ShortNames, "aprof") {
		t.Errorf("expected ActionProfile shortNames fap and aprof, got %v", apCRD.Spec.Names.ShortNames)
	}
	apSpecSchema := apCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	apSpecRules := apSpecSchema.XValidations
	k8sActionRules := apSpecSchema.Properties["k8sAction"].XValidations
	if len(apSpecRules) < 1 || len(k8sActionRules) < 2 {
		t.Fatalf("expected ActionProfile spec and k8sAction CEL rules, got spec=%d k8sAction=%d", len(apSpecRules), len(k8sActionRules))
	}
	for _, forbiddenKind := range []string{
		"Secret", "secrets", "SECRET",
		"Role", "Roles",
		"ClusterRole", "clusterroles",
		"CustomResourceDefinition", "CustomResourceDefinitions",
		"PersistentVolumeClaim", "persistentvolumeclaims",
	} {
		if evalRules(k8sActionRules, map[string]any{
			"enabled":           true,
			"allowedOperations": []any{"annotate"},
			"allowedNamespaces": []any{"default"},
			"allowedKinds":      []any{"Deployment", forbiddenKind},
		}) {
			t.Errorf("expected forbidden kind %q in k8sAction.allowedKinds to fail CEL validation", forbiddenKind)
		}
	}
	if evalRules(k8sActionRules, map[string]any{"enabled": true, "allowedNamespaces": []any{"default"}}) {
		t.Errorf("expected enabled k8sAction without allowedOperations to fail CEL validation")
	}
	if evalRules(k8sActionRules, map[string]any{"enabled": true, "allowedOperations": []any{"rollout-restart"}}) {
		t.Errorf("expected enabled k8sAction without allowedNamespaces to fail CEL validation")
	}
	if !evalRules(k8sActionRules, map[string]any{
		"enabled":           true,
		"allowedOperations": []any{"rollout-restart", "scale"},
		"allowedNamespaces": []any{"default"},
		"allowedKinds":      []any{"Deployment", "StatefulSet"},
		"minReplicas":       int64(1),
		"maxReplicas":       int64(5),
	}) {
		t.Errorf("expected valid k8sAction to pass CEL validation")
	}
	if evalRules(k8sActionRules, map[string]any{
		"enabled":           true,
		"allowedOperations": []any{"scale"},
		"allowedNamespaces": []any{"default"},
		"minReplicas":       int64(5),
		"maxReplicas":       int64(2),
	}) {
		t.Errorf("expected minReplicas > maxReplicas to fail CEL validation")
	}

	// Auto trustMode with destructive delete-pod or cordon must be rejected.
	for _, destructiveOp := range []string{"delete-pod", "cordon"} {
		if evalRules(apSpecRules, map[string]any{
			"trustMode": "Auto",
			"k8sAction": map[string]any{
				"enabled":           true,
				"allowedOperations": []any{"rollout-restart", destructiveOp},
				"allowedNamespaces": []any{"default"},
			},
		}) {
			t.Errorf("expected trustMode Auto with %q to fail CEL validation", destructiveOp)
		}
		if !evalRules(apSpecRules, map[string]any{
			"trustMode": "AITL",
			"k8sAction": map[string]any{
				"enabled":           true,
				"allowedOperations": []any{destructiveOp},
				"allowedNamespaces": []any{"default"},
			},
		}) {
			t.Errorf("expected trustMode AITL with %q to pass CEL validation", destructiveOp)
		}
	}
	if !evalRules(apSpecRules, map[string]any{
		"trustMode": "Auto",
		"k8sAction": map[string]any{
			"enabled":           true,
			"allowedOperations": []any{"rollout-restart", "scale", "annotate"},
			"allowedNamespaces": []any{"default"},
		},
	}) {
		t.Errorf("expected trustMode Auto with non-destructive operations to pass CEL validation")
	}

	// v1.5.0 LearningConfig rulesFile CEL validation: reject leading slash and path traversal.
	learningRules := repoCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["learning"].XValidations
	if len(learningRules) < 1 {
		t.Fatalf("expected x-kubernetes-validations on GitOpsRepository.spec.learning")
	}
	for _, validPath := range []string{"", ".faber/rules.md", "docs/faber-rules.md", "rules.md"} {
		obj := map[string]any{}
		if validPath != "" {
			obj["rulesFile"] = validPath
		}
		if !evalRules(learningRules, obj) {
			t.Errorf("expected learning.rulesFile %q to pass CEL validation", validPath)
		}
	}
	for _, badPath := range []string{"/etc/passwd", "/.faber/rules.md", "..", "../rules.md", ".faber/../secret.md", "a/b/..", `..\secret.md`, `\etc\passwd`} {
		if evalRules(learningRules, map[string]any{"rulesFile": badPath}) {
			t.Errorf("expected learning.rulesFile %q to fail CEL validation", badPath)
		}
	}

	// v1.5.0 CorrelationConfig window CEL validation on both MaintenancePolicy and PolicyTemplate.
	for name, corrRules := range map[string][]apiextensionsv1.ValidationRule{
		"MaintenancePolicy": policySpecSchema.Properties["correlation"].XValidations,
		"PolicyTemplate":    tmplSpecSchema.Properties["correlation"].XValidations,
	} {
		if len(corrRules) < 1 {
			t.Fatalf("expected x-kubernetes-validations on %s.spec.correlation", name)
		}
		for _, validWin := range []string{"", "1s", "30s", "2m30s", "5m"} {
			obj := map[string]any{"enabled": true}
			if validWin != "" {
				obj["window"] = validWin
			}
			if !evalRules(corrRules, obj) {
				t.Errorf("%s: expected correlation.window %q to pass CEL validation", name, validWin)
			}
		}
		for _, badWin := range []string{"0s", "-10s", "5m1s", "10m"} {
			if evalRules(corrRules, map[string]any{"enabled": true, "window": badWin}) {
				t.Errorf("%s: expected correlation.window %q to fail CEL validation", name, badWin)
			}
		}
	}
	// v1.6.0 TargetCluster CEL validation rules: mutually exclusive kubeconfigSecretRef/endpoint,
	// endpoint.server scheme check, and required endpoint.bearerTokenSecretRef.
	tcCRD := loadCRD("faberops.dev_targetclusters.yaml")
	tcSpecSchema := tcCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	tcSpecRules := tcSpecSchema.XValidations
	if len(tcSpecRules) < 1 {
		t.Fatalf("expected x-kubernetes-validations on TargetCluster.spec")
	}
	if evalRules(tcSpecRules, map[string]any{}) {
		t.Errorf("expected TargetCluster.spec with neither kubeconfigSecretRef nor endpoint to fail CEL validation")
	}
	if evalRules(tcSpecRules, map[string]any{
		"kubeconfigSecretRef": map[string]any{"name": "kc", "key": "kubeconfig"},
		"endpoint": map[string]any{
			"server":               "https://k8s-dr.example.com:6443",
			"bearerTokenSecretRef": map[string]any{"name": "tok", "key": "token"},
		},
	}) {
		t.Errorf("expected TargetCluster.spec with both kubeconfigSecretRef and endpoint to fail CEL validation")
	}
	if !evalRules(tcSpecRules, map[string]any{
		"kubeconfigSecretRef": map[string]any{"name": "kc", "key": "kubeconfig"},
	}) {
		t.Errorf("expected TargetCluster.spec with kubeconfigSecretRef only to pass CEL validation")
	}
	if !evalRules(tcSpecRules, map[string]any{
		"endpoint": map[string]any{
			"server":               "https://k8s-dr.example.com:6443",
			"bearerTokenSecretRef": map[string]any{"name": "tok", "key": "token"},
		},
	}) {
		t.Errorf("expected TargetCluster.spec with endpoint only to pass CEL validation")
	}

	tcEndpointRules := tcSpecSchema.Properties["endpoint"].XValidations
	if len(tcEndpointRules) < 2 {
		t.Fatalf("expected >= 2 x-kubernetes-validations on TargetCluster.spec.endpoint, got %d", len(tcEndpointRules))
	}
	for _, validSrv := range []string{"https://k8s-dr.example.com:6443", "http://10.0.0.10:6443"} {
		if !evalRules(tcEndpointRules, map[string]any{
			"server":               validSrv,
			"bearerTokenSecretRef": map[string]any{"name": "tok", "key": "token"},
		}) {
			t.Errorf("expected endpoint server %q with bearerTokenSecretRef to pass CEL validation", validSrv)
		}
	}
	for _, badSrv := range []string{"ftp://k8s.example.com", "k8s.example.com:6443", "file:///etc/passwd", "ws://k8s.example.com"} {
		if evalRules(tcEndpointRules, map[string]any{
			"server":               badSrv,
			"bearerTokenSecretRef": map[string]any{"name": "tok", "key": "token"},
		}) {
			t.Errorf("expected endpoint server %q to fail CEL validation", badSrv)
		}
	}
	if evalRules(tcEndpointRules, map[string]any{
		"server": "https://k8s-dr.example.com:6443",
	}) {
		t.Errorf("expected endpoint without bearerTokenSecretRef to fail CEL validation")
	}
}

func TestCRDServerAdmissionAndCELCostBudget(t *testing.T) {
	crdFiles := []string{
		"faberops.dev_actionprofiles.yaml",
		"faberops.dev_gitopsrepositories.yaml",
		"faberops.dev_maintenancepolicies.yaml",
		"faberops.dev_modelprofiles.yaml",
		"faberops.dev_notificationprofiles.yaml",
		"faberops.dev_policytemplates.yaml",
		"faberops.dev_remediationruns.yaml",
		"faberops.dev_targetclusters.yaml",
		"faberops.dev_toolprofiles.yaml",
	}

	for _, filename := range crdFiles {
		t.Run(filename, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", filename))
			if err != nil {
				t.Fatalf("read CRD %s: %v", filename, err)
			}
			var v1CRD apiextensionsv1.CustomResourceDefinition
			if err := sigsyaml.Unmarshal(raw, &v1CRD); err != nil {
				t.Fatalf("unmarshal CRD %s: %v", filename, err)
			}
			apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(&v1CRD)

			var internalCRD apiextensionsinternal.CustomResourceDefinition
			if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1CRD, &internalCRD, nil); err != nil {
				t.Fatalf("convert CRD %s: %v", filename, err)
			}

			errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internalCRD)
			if len(errs) > 0 {
				t.Fatalf("Kubernetes API server CRD validation failed for %s: %v", filename, errs.ToAggregate())
			}
		})
	}
}

func TestCRDParityAcrossAllThreeLocations(t *testing.T) {
	crdFiles := []string{
		"faberops.dev_actionprofiles.yaml",
		"faberops.dev_gitopsrepositories.yaml",
		"faberops.dev_maintenancepolicies.yaml",
		"faberops.dev_modelprofiles.yaml",
		"faberops.dev_notificationprofiles.yaml",
		"faberops.dev_policytemplates.yaml",
		"faberops.dev_remediationruns.yaml",
		"faberops.dev_targetclusters.yaml",
		"faberops.dev_toolprofiles.yaml",
	}
	dirs := []string{
		filepath.Join("..", "..", "config", "crd", "bases"),
		filepath.Join("..", "..", "charts", "faber", "crds"),
		filepath.Join("..", "..", "deploy", "home-ops", "faber", "crds"),
	}
	for _, filename := range crdFiles {
		base, err := os.ReadFile(filepath.Join(dirs[0], filename))
		if err != nil {
			t.Fatalf("read %s in %s: %v", filename, dirs[0], err)
		}
		for _, dir := range dirs[1:] {
			other, err := os.ReadFile(filepath.Join(dir, filename))
			if err != nil {
				t.Fatalf("read %s in %s: %v", filename, dir, err)
			}
			if !bytes.Equal(base, other) {
				t.Fatalf("CRD %s differs between %s and %s", filename, dirs[0], dir)
			}
		}
	}
}

func TestResolveModelAndLimitsPrecedence(t *testing.T) {
	repoDefault := &ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-default", Namespace: "faber"},
		Spec: ModelProfileSpec{
			Endpoint: ModelEndpointConfig{
				BaseURL:         "http://litellm.ai:4000/v1",
				Protocol:        ModelProtocolOpenAI,
				APIKeySecretRef: SecretKeyRef{Name: "litellm", Key: "apiKey"},
			},
			Primary:         "deepseek-flash",
			Fallback:        "minimax-flash",
			Verifier:        "minimax-verifier",
			ReasoningEffort: "medium",
			MaxOutputTokens: 4096,
			DefaultLimits: &RunLimits{
				MaxSteps:        30,
				MaxCostUSD:      "0.20",
				Timeout:         &metav1.Duration{Duration: 6 * time.Minute},
				ToolOutputBytes: 16384,
			},
		},
	}
	policyProfile := &ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-pro", Namespace: "faber"},
		Spec: ModelProfileSpec{
			Endpoint: ModelEndpointConfig{
				BaseURL:         "https://anthropic.example/v1",
				Protocol:        ModelProtocolAnthropic,
				APIKeySecretRef: SecretKeyRef{Name: "anthropic", Key: "key"},
			},
			Primary:         "claude-sonnet",
			Verifier:        "claude-verifier",
			MaxOutputTokens: 8192,
			DefaultLimits: &RunLimits{
				MaxSteps:   40,
				MaxCostUSD: "0.50",
			},
		},
	}

	repo := &GitOpsRepository{
		Spec: GitOpsRepositorySpec{
			DefaultModelProfileRef: &LocalObjectRef{Name: "repo-default"},
		},
	}

	// 1. Minimal Tier 1 policy inherits repository defaultModelProfileRef (including verifier) and defaultLimits.
	minimal := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Tools: ToolsConfig{Sandbox: &SandboxToolConfig{Enabled: true}},
		},
	}
	if got := EffectiveModelProfileName(repo, minimal); got != "repo-default" {
		t.Fatalf("EffectiveModelProfileName = %q, want repo-default", got)
	}
	rm, err := ResolveModel(minimal, repoDefault)
	if err != nil {
		t.Fatalf("ResolveModel minimal: %v", err)
	}
	if rm.Primary != "deepseek-flash" || rm.Fallback != "minimax-flash" || rm.Verifier != "minimax-verifier" || rm.ProfileName != "repo-default" {
		t.Fatalf("unexpected resolved minimal model: %+v", rm)
	}
	rl := ResolveLimits(minimal, repoDefault)
	if rl.MaxSteps != 30 || rl.MaxCostUSD != "0.20" || rl.Timeout == nil || rl.Timeout.Duration != 6*time.Minute || rl.ToolOutputBytes != 16384 {
		t.Fatalf("unexpected resolved minimal limits: %+v", rl)
	}

	// 1b. Tier 0 policies (sandbox nil or disabled) automatically skip verifier without disableVerifier: true.
	for _, tier0Pol := range []*MaintenancePolicy{
		{},
		{Spec: MaintenancePolicySpec{Tools: ToolsConfig{Sandbox: &SandboxToolConfig{Enabled: false}}}},
	} {
		rmTier0, err := ResolveModel(tier0Pol, repoDefault)
		if err != nil {
			t.Fatalf("ResolveModel tier0: %v", err)
		}
		if rmTier0.Verifier != "" {
			t.Fatalf("expected Tier 0 verifier auto-skipped, got %q", rmTier0.Verifier)
		}
	}

	// 2. Policy profileRef overrides repo defaultModelProfileRef; inline fields override profileRef.
	//    Explicit disableVerifier: true continues to suppress verifier on Tier 1 policies.
	overridePol := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Model: ModelConfig{
				ProfileRef:      &LocalObjectRef{Name: "policy-pro"},
				Primary:         "custom-inline-model",
				DisableVerifier: true,
			},
			Limits: RunLimits{
				MaxCostUSD: "0.08",
			},
			Tools: ToolsConfig{Sandbox: &SandboxToolConfig{Enabled: true}},
		},
	}
	if got := EffectiveModelProfileName(repo, overridePol); got != "policy-pro" {
		t.Fatalf("EffectiveModelProfileName = %q, want policy-pro", got)
	}
	rm2, err := ResolveModel(overridePol, policyProfile)
	if err != nil {
		t.Fatalf("ResolveModel override: %v", err)
	}
	if rm2.Primary != "custom-inline-model" || rm2.Verifier != "" || rm2.Endpoint.Protocol != ModelProtocolAnthropic || rm2.MaxOutputTokens != 8192 {
		t.Fatalf("unexpected resolved override model: %+v", rm2)
	}
	rl2 := ResolveLimits(overridePol, policyProfile)
	if rl2.MaxSteps != 40 || rl2.MaxCostUSD != "0.08" {
		t.Fatalf("unexpected resolved override limits: %+v", rl2)
	}

	// 3. Legacy inline-only policy without any profile remains 100% backward compatible.
	legacyPol := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Model: ModelConfig{
				EndpointRef: &ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					APIKeySecretRef: SecretKeyRef{Name: "legacy-key", Key: "apiKey"},
				},
				Primary: "legacy-model",
			},
		},
	}
	rm3, err := ResolveModel(legacyPol, nil)
	if err != nil {
		t.Fatalf("ResolveModel legacy: %v", err)
	}
	if rm3.Primary != "legacy-model" || rm3.Endpoint.Protocol != ModelProtocolOpenAI || rm3.MaxOutputTokens != DefaultMaxOutputTokens {
		t.Fatalf("unexpected resolved legacy model: %+v", rm3)
	}

	// 4. Missing endpoint or primary fails clearly.
	if _, err := ResolveModel(&MaintenancePolicy{}, nil); err == nil {
		t.Fatal("expected error for missing model endpoint and primary")
	}
}

func TestResolveToolsCompositionAndSecretBlocking(t *testing.T) {
	repo := &GitOpsRepository{
		Spec: GitOpsRepositorySpec{
			DefaultToolProfileRefs: []LocalObjectRef{{Name: "base-obs"}, {Name: "extra"}},
		},
	}
	pol := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Tools: ToolsConfig{
				ProfileRefs: []LocalObjectRef{{Name: "policy-obs"}, {Name: "base-obs"}},
				MCP: []MCPServerConfig{
					{Name: "prometheus", URL: "http://prom-inline:8080/mcp", AllowTools: []string{"execute_query"}},
				},
				Kubernetes: []K8sToolScope{
					{APIGroups: []string{"external-secrets.io"}, Resources: []string{"externalsecrets"}, Verbs: []K8sReadVerb{K8sReadVerbGet, K8sReadVerbList}},
				},
			},
		},
	}

	names := EffectiveToolProfileNames(repo, pol)
	wantNames := []string{"extra", "policy-obs", "base-obs"}
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("EffectiveToolProfileNames = %v, want %v", names, wantNames)
	}

	tp1 := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "base-obs"},
		Spec: ToolProfileSpec{
			MCP: []MCPServerConfig{
				{Name: "prometheus", URL: "http://prom-base:8080/mcp"},
				{Name: "victoria-logs", URL: "http://vlogs-base:8081/mcp"},
			},
			Kubernetes: []K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []K8sReadVerb{K8sReadVerbGet, K8sReadVerbList}},
			},
		},
	}
	tp2 := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-obs"},
		Spec: ToolProfileSpec{
			MCP: []MCPServerConfig{
				{Name: "victoria-logs", URL: "http://vlogs-override:8081/mcp"},
			},
			Kubernetes: []K8sToolScope{
				{APIGroups: []string{"kustomize.toolkit.fluxcd.io"}, Resources: []string{"kustomizations"}, Verbs: []K8sReadVerb{K8sReadVerbGet}},
			},
		},
	}

	resolved, err := ResolveTools([]*ToolProfile{tp1, tp2}, pol.Spec.Tools)
	if err != nil {
		t.Fatalf("ResolveTools: %v", err)
	}
	if len(resolved.MCP) != 2 {
		t.Fatalf("resolved MCP len = %d, want 2: %+v", len(resolved.MCP), resolved.MCP)
	}
	if resolved.MCP[0].Name != "prometheus" || resolved.MCP[0].URL != "http://prom-inline:8080/mcp" {
		t.Fatalf("expected inline MCP override to win, got %+v", resolved.MCP[0])
	}
	if resolved.MCP[1].Name != "victoria-logs" || resolved.MCP[1].URL != "http://vlogs-override:8081/mcp" {
		t.Fatalf("expected later ToolProfile MCP override to win, got %+v", resolved.MCP[1])
	}
	if len(resolved.Kubernetes) != 3 {
		t.Fatalf("resolved Kubernetes scopes len = %d, want 3", len(resolved.Kubernetes))
	}

	// Core v1 Secret scope must be rejected unconditionally in profiles and inline.
	badProfiles := []*ToolProfile{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-secret"},
			Spec: ToolProfileSpec{
				Kubernetes: []K8sToolScope{
					{APIGroups: []string{""}, Resources: []string{"secrets"}},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-wildcard"},
			Spec: ToolProfileSpec{
				Kubernetes: []K8sToolScope{
					{APIGroups: []string{"*"}, Resources: []string{"*"}},
				},
			},
		},
	}
	for _, bp := range badProfiles {
		if _, err := ResolveTools([]*ToolProfile{bp}, ToolsConfig{}); err == nil {
			t.Fatalf("expected ResolveTools to reject forbidden secret scope in %s", bp.Name)
		}
	}
}

func TestResolveEffectiveOutputSchemaAndRoutes(t *testing.T) {
	// 1. Tier 1 policy with omitted schema and routes gets standard PR schema and default-open-pr route.
	tier1 := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Tools: ToolsConfig{Sandbox: &SandboxToolConfig{Enabled: true}},
		},
	}
	s1, r1 := ResolveEffectiveOutputSchemaAndRoutes(tier1)
	var parsed1 map[string]any
	if err := json.Unmarshal(s1, &parsed1); err != nil {
		t.Fatalf("unmarshal Tier 1 default schema: %v", err)
	}
	props1, ok := parsed1["properties"].(map[string]any)
	if !ok {
		t.Fatalf("Tier 1 default schema properties missing or wrong type: %T", parsed1["properties"])
	}
	for _, key := range []string{"action", "prTitle", "summary", "rootCause", "targetPath", "lesson", "suggestedRule"} {
		if _, ok := props1[key]; !ok {
			t.Errorf("Tier 1 default schema missing property %q", key)
		}
	}
	if len(r1) != 1 || r1[0].Name != "default-open-pr" || r1[0].Action != RouteActionOpenPR || r1[0].When != `output.action == "open_pr"` {
		t.Fatalf("unexpected Tier 1 default routes: %+v", r1)
	}

	// 2. Tier 0 policy with omitted schema and routes gets standard audit schema and default-notify route.
	tier0 := &MaintenancePolicy{}
	s0, r0 := ResolveEffectiveOutputSchemaAndRoutes(tier0)
	var parsed0 map[string]any
	if err := json.Unmarshal(s0, &parsed0); err != nil {
		t.Fatalf("unmarshal Tier 0 default schema: %v", err)
	}
	props0, ok := parsed0["properties"].(map[string]any)
	if !ok {
		t.Fatalf("Tier 0 default schema properties missing or wrong type: %T", parsed0["properties"])
	}
	for _, key := range []string{"action", "summary", "findings", "recommendedAction"} {
		if _, ok := props0[key]; !ok {
			t.Errorf("Tier 0 default schema missing property %q", key)
		}
	}
	if len(r0) != 1 || r0[0].Name != "default-notify" || r0[0].Action != RouteActionNotify || r0[0].When != `output.action == "notify"` {
		t.Fatalf("unexpected Tier 0 default routes: %+v", r0)
	}

	// 3. Explicit outputSchema with empty routes stays unchanged (no default route injected).
	explicitSchema := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)},
		},
	}
	se, re := ResolveEffectiveOutputSchemaAndRoutes(explicitSchema)
	if !bytes.Equal(se, explicitSchema.Spec.OutputSchema.Raw) {
		t.Fatalf("explicit outputSchema was altered: %s", string(se))
	}
	if len(re) != 0 {
		t.Fatalf("expected 0 routes when explicit outputSchema has no routes, got %+v", re)
	}

	// 4. Explicit routes with omitted outputSchema keeps explicit routes unchanged and uses built-in schema.
	explicitRoutes := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Tools: ToolsConfig{Sandbox: &SandboxToolConfig{Enabled: true}},
			Routes: []RouteRule{
				{Name: "custom-draft", When: `output.action == "open_pr"`, Action: RouteActionOpenPR, Draft: true},
			},
		},
	}
	sr, rr := ResolveEffectiveOutputSchemaAndRoutes(explicitRoutes)
	if len(sr) == 0 {
		t.Fatal("expected built-in Tier 1 outputSchema when omitted")
	}
	if len(rr) != 1 || rr[0].Name != "custom-draft" || !rr[0].Draft {
		t.Fatalf("expected explicit routes unchanged, got %+v", rr)
	}
}

func TestResolveNotificationsFiveLayerPrecedence(t *testing.T) {
	repoProf := &NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-default", Namespace: "faber"},
		Spec: NotificationProfileSpec{
			Targets: []NotificationTarget{
				{Name: "ops", Type: NotificationTargetWebhook, URL: "https://repo.example/ops", Events: []NotificationEvent{NotificationEventFailed}},
				{Name: "audit", Type: NotificationTargetWebhook, URL: "https://repo.example/audit", Events: []NotificationEvent{NotificationEventPROpened}},
			},
		},
	}
	tmplProf := &NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "tmpl-prof", Namespace: "faber"},
		Spec: NotificationProfileSpec{
			Targets: []NotificationTarget{
				{Name: "ops", Type: NotificationTargetWebhook, URL: "https://tmpl-prof.example/ops", Events: []NotificationEvent{NotificationEventWaitingApproval}},
				{Name: "sec", Type: NotificationTargetWebhook, URL: "https://tmpl-prof.example/sec", Events: []NotificationEvent{NotificationEventNotify}},
			},
		},
	}
	tmplInline := []NotificationTarget{
		{Name: "ops", Type: NotificationTargetWebhook, URL: "https://tmpl-inline.example/ops", Events: []NotificationEvent{NotificationEventCircuitOpen}},
		{Name: "tmpl-only", Type: NotificationTargetWebhook, URL: "https://tmpl-inline.example/only", Events: []NotificationEvent{NotificationEventNotify}},
	}
	policyProf := &NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-prof", Namespace: "faber"},
		Spec: NotificationProfileSpec{
			Targets: []NotificationTarget{
				{Name: "ops", Type: NotificationTargetWebhook, URL: "https://policy-prof.example/ops", Events: []NotificationEvent{NotificationEventFailed}},
			},
		},
	}
	policyInline := []NotificationTarget{
		{Name: "sec", Type: NotificationTargetWebhook, URL: "https://policy-inline.example/sec", Events: []NotificationEvent{NotificationEventNotify}},
		{Name: "policy-only", Type: NotificationTargetWebhook, URL: "https://policy-inline.example/only", Events: []NotificationEvent{NotificationEventPROpened}},
	}

	resolved, err := ResolveNotifications(
		[]*NotificationProfile{repoProf},
		[]*NotificationProfile{tmplProf},
		tmplInline,
		[]*NotificationProfile{policyProf},
		policyInline,
	)
	if err != nil {
		t.Fatalf("ResolveNotifications: %v", err)
	}

	wantProfiles := []string{"repo-default", "tmpl-prof", "policy-prof"}
	if !slices.Equal(resolved.ProfileNames, wantProfiles) {
		t.Fatalf("ProfileNames = %v, want %v", resolved.ProfileNames, wantProfiles)
	}

	gotByName := make(map[string]NotificationTarget, len(resolved.Targets))
	for _, target := range resolved.Targets {
		gotByName[target.Name] = target
	}
	wantURLs := map[string]string{
		"ops":         "https://policy-prof.example/ops",   // layer 4 overrides layer 3, 2, 1
		"audit":       "https://repo.example/audit",        // layer 1 preserved
		"sec":         "https://policy-inline.example/sec", // layer 5 overrides layer 2
		"tmpl-only":   "https://tmpl-inline.example/only",  // layer 3 preserved
		"policy-only": "https://policy-inline.example/only",
	}
	if len(gotByName) != len(wantURLs) {
		t.Fatalf("got %d targets (%+v), want %d", len(gotByName), resolved.Targets, len(wantURLs))
	}
	for name, wantURL := range wantURLs {
		if got := gotByName[name].URL; got != wantURL {
			t.Errorf("target %q URL = %q, want %q", name, got, wantURL)
		}
	}
}

func TestResolveToolsDeduplicatesEquivalentK8sScopes(t *testing.T) {
	obsReadOnly := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "observability-readonly"},
		Spec: ToolProfileSpec{
			Kubernetes: []K8sToolScope{
				{
					APIGroups: []string{""},
					Resources: []string{"pods", "pods/log", "events"},
					Verbs:     []K8sReadVerb{K8sReadVerbGet, K8sReadVerbList},
				},
				{
					APIGroups: []string{"kustomize.toolkit.fluxcd.io"},
					Resources: []string{"kustomizations"},
					Verbs:     []K8sReadVerb{K8sReadVerbGet, K8sReadVerbList},
				},
				{
					APIGroups: []string{"helm.toolkit.fluxcd.io"},
					Resources: []string{"helmreleases"},
					Verbs:     []K8sReadVerb{K8sReadVerbGet, K8sReadVerbList},
				},
			},
		},
	}

	// Simulate preset + inline rules with identical semantics in different orders,
	// omitted default verbs, omitted core group, plus one distinct additional rule.
	inline := ToolsConfig{
		Kubernetes: []K8sToolScope{
			{
				// Reordered resources and verbs on core group.
				APIGroups: nil,
				Resources: []string{"events", "pods/log", "pods"},
				Verbs:     []K8sReadVerb{K8sReadVerbList, K8sReadVerbGet},
			},
			{
				// Omitted verbs default to get+list, equivalent to explicit get+list.
				APIGroups: []string{"kustomize.toolkit.fluxcd.io"},
				Resources: []string{"kustomizations"},
			},
			{
				// Exact duplicate of helmreleases rule.
				APIGroups: []string{"helm.toolkit.fluxcd.io"},
				Resources: []string{"helmreleases"},
				Verbs:     []K8sReadVerb{K8sReadVerbGet, K8sReadVerbList},
			},
			{
				// Distinct namespace-scoped rule must be preserved.
				APIGroups:  []string{""},
				Resources:  []string{"pods"},
				Namespaces: []string{"team-b", "team-a"},
				Verbs:      []K8sReadVerb{K8sReadVerbGet},
			},
			{
				// Equivalent namespace-scoped rule with reordered namespaces must be deduplicated.
				APIGroups:  []string{""},
				Resources:  []string{"pods"},
				Namespaces: []string{"team-a", "team-b"},
				Verbs:      []K8sReadVerb{K8sReadVerbGet},
			},
		},
	}

	resolved, err := ResolveTools([]*ToolProfile{obsReadOnly}, inline)
	if err != nil {
		t.Fatalf("ResolveTools: %v", err)
	}
	if len(resolved.Kubernetes) != 4 {
		t.Fatalf("resolved Kubernetes scopes len = %d, want 4: %+v", len(resolved.Kubernetes), resolved.Kubernetes)
	}
	// Deterministic first-seen order: 3 scopes from ToolProfile followed by 1 distinct inline scope.
	if !slices.Equal(resolved.Kubernetes[0].Resources, []string{"pods", "pods/log", "events"}) {
		t.Fatalf("scope[0] = %+v, want pods/pods/log/events", resolved.Kubernetes[0])
	}
	if !slices.Equal(resolved.Kubernetes[1].APIGroups, []string{"kustomize.toolkit.fluxcd.io"}) {
		t.Fatalf("scope[1] = %+v, want kustomize.toolkit.fluxcd.io", resolved.Kubernetes[1])
	}
	if !slices.Equal(resolved.Kubernetes[2].APIGroups, []string{"helm.toolkit.fluxcd.io"}) {
		t.Fatalf("scope[2] = %+v, want helm.toolkit.fluxcd.io", resolved.Kubernetes[2])
	}
	if !slices.Equal(resolved.Kubernetes[3].Namespaces, []string{"team-b", "team-a"}) {
		t.Fatalf("scope[3] = %+v, want team-b/team-a scoped pods", resolved.Kubernetes[3])
	}
}

type compiledCRDValidator struct {
	schemaValidator apiservervalidation.SchemaValidator
	structural      *structuralschema.Structural
	celValidator    *celvalidator.Validator
}

func (v *compiledCRDValidator) validate(ctx context.Context, obj map[string]any) []string {
	var errs []string

	// Detect unknown fields before pruning, mirroring Kubernetes Strict field validation.
	pruned := runtime.DeepCopyJSON(obj)
	unknown := schemapruning.PruneWithOptions(pruned, v.structural, true, structuralschema.UnknownFieldPathOptions{
		TrackUnknownFieldPaths: true,
	})
	for _, path := range unknown {
		errs = append(errs, "unknown field: "+path)
	}

	// Apply CRD OpenAPI defaults before schema and CEL validation, matching kube-apiserver.
	defaulted := runtime.DeepCopyJSON(obj)
	schemadefaulting.Default(defaulted, v.structural)

	for _, ferr := range apiservervalidation.ValidateCustomResource(nil, defaulted, v.schemaValidator) {
		errs = append(errs, ferr.Error())
	}

	if v.celValidator != nil {
		celErrs, _ := v.celValidator.Validate(ctx, nil, v.structural, defaulted, nil, celconfig.RuntimeCELCostBudget)
		for _, ferr := range celErrs {
			errs = append(errs, ferr.Error())
		}
	}
	return errs
}

func loadCompiledCRDValidators(t *testing.T) map[string]*compiledCRDValidator {
	t.Helper()

	crdDir := filepath.Join("..", "..", "config", "crd", "bases")
	entries, err := os.ReadDir(crdDir)
	if err != nil {
		t.Fatalf("read CRD directory: %v", err)
	}

	validators := make(map[string]*compiledCRDValidator)
	for _, entry := range entries {
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".yaml") && !strings.HasSuffix(entry.Name(), ".yml")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(crdDir, entry.Name()))
		if err != nil {
			t.Fatalf("read CRD %s: %v", entry.Name(), err)
		}
		var v1CRD apiextensionsv1.CustomResourceDefinition
		if err := sigsyaml.Unmarshal(raw, &v1CRD); err != nil {
			t.Fatalf("unmarshal CRD %s: %v", entry.Name(), err)
		}
		apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(&v1CRD)

		var internalCRD apiextensionsinternal.CustomResourceDefinition
		if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1CRD, &internalCRD, nil); err != nil {
			t.Fatalf("convert CRD %s: %v", entry.Name(), err)
		}
		var schemaProps *apiextensionsinternal.JSONSchemaProps
		hasV1Alpha1 := false
		for i := range internalCRD.Spec.Versions {
			if internalCRD.Spec.Versions[i].Name == GroupVersion.Version {
				hasV1Alpha1 = true
				if internalCRD.Spec.Versions[i].Schema != nil {
					schemaProps = internalCRD.Spec.Versions[i].Schema.OpenAPIV3Schema
				}
				break
			}
		}
		if !hasV1Alpha1 {
			continue
		}
		if schemaProps == nil && internalCRD.Spec.Validation != nil {
			schemaProps = internalCRD.Spec.Validation.OpenAPIV3Schema
		}
		if schemaProps == nil {
			t.Fatalf("CRD %s missing OpenAPI schema", entry.Name())
		}
		sv, _, err := apiservervalidation.NewSchemaValidator(schemaProps)
		if err != nil {
			t.Fatalf("build OpenAPI validator for %s: %v", entry.Name(), err)
		}
		structural, err := structuralschema.NewStructural(schemaProps)
		if err != nil {
			t.Fatalf("build structural schema for %s: %v", entry.Name(), err)
		}
		cv := celvalidator.NewValidator(structural, true, celconfig.PerCallLimit)

		validators[v1CRD.Spec.Names.Kind] = &compiledCRDValidator{
			schemaValidator: sv,
			structural:      structural,
			celValidator:    cv,
		}
	}
	return validators
}

func decodeYAMLObjects(raw []byte) ([]map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var objs []map[string]any
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if node.Kind == 0 {
			continue
		}
		docBytes, err := yaml.Marshal(&node)
		if err != nil {
			return nil, err
		}
		jsonBytes, err := sigsyaml.YAMLToJSON(docBytes)
		if err != nil {
			return nil, err
		}
		trimmed := bytes.TrimSpace(jsonBytes)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		var u unstructured.Unstructured
		if err := u.UnmarshalJSON(trimmed); err != nil {
			return nil, err
		}
		objs = append(objs, u.Object)
	}
	return objs, nil
}

func TestConfigSamplesValidAgainstCRDSchemas(t *testing.T) {
	t.Parallel()

	validators := loadCompiledCRDValidators(t)
	if len(validators) != 9 {
		t.Fatalf("expected 9 compiled CRD validators, got %d", len(validators))
	}

	samplesDir := filepath.Join("..", "..", "config", "samples")
	entries, err := os.ReadDir(samplesDir)
	if err != nil {
		t.Fatalf("read config/samples: %v", err)
	}

	validated := 0
	for _, entry := range entries {
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".yaml") && !strings.HasSuffix(entry.Name(), ".yml")) {
			continue
		}
		filename := entry.Name()
		t.Run(filename, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(samplesDir, filename))
			if err != nil {
				t.Fatalf("read sample %s: %v", filename, err)
			}
			docs, err := decodeYAMLObjects(raw)
			if err != nil {
				t.Fatalf("decode YAML %s: %v", filename, err)
			}
			if len(docs) == 0 {
				t.Fatalf("sample %s contained zero YAML documents", filename)
			}
			for i, obj := range docs {
				apiVersion, ok := obj["apiVersion"].(string)
				if !ok || apiVersion != GroupVersion.String() {
					continue
				}
				kind, ok := obj["kind"].(string)
				if !ok || kind == "" {
					t.Fatalf("%s doc[%d]: missing string kind", filename, i)
				}
				v, ok := validators[kind]
				if !ok {
					t.Fatalf("%s doc[%d]: unknown faberops.dev/v1alpha1 kind %q", filename, i, kind)
				}
				if errs := v.validate(context.Background(), obj); len(errs) > 0 {
					t.Fatalf("%s doc[%d] (%s) failed CRD schema/CEL validation:\n  %s",
						filename, i, kind, strings.Join(errs, "\n  "))
				}
			}
		})
		validated++
	}

	if validated == 0 {
		t.Fatal("expected at least one YAML file under config/samples/")
	}

	// Negative sanity check proving OpenAPI schema, unknown-field detection, and CEL rules catch defects.
	t.Run("rejects_invalid_manifest", func(t *testing.T) {
		badPolicy := map[string]any{
			"apiVersion": "faberops.dev/v1alpha1",
			"kind":       "MaintenancePolicy",
			"metadata": map[string]any{
				"name":      "invalid-policy",
				"namespace": "faber",
			},
			"spec": map[string]any{
				"preset": "cert-and-secret-watch",
				"templateRef": map[string]any{
					"name": "conflict-template",
				},
				"triggers": []any{
					map[string]any{
						"kubernetes": map[string]any{
							"apiVersion": "v1",
							"kind":       "Secret",
						},
					},
				},
				"unknownField": true,
			},
		}
		errs := validators["MaintenancePolicy"].validate(context.Background(), badPolicy)
		if len(errs) < 3 {
			t.Fatalf("expected >= 3 validation errors for invalid policy (unknown field + preset/templateRef + Secret trigger), got %d: %v", len(errs), errs)
		}
	})

	t.Run("rejects_invalid_action_profile_and_wildcards", func(t *testing.T) {
		badAP := map[string]any{
			"apiVersion": "faberops.dev/v1alpha1",
			"kind":       "ActionProfile",
			"metadata": map[string]any{
				"name":      "unsafe-action-profile",
				"namespace": "faber",
			},
			"spec": map[string]any{
				"trustMode": "Auto",
				"k8sAction": map[string]any{
					"enabled":           true,
					"allowedOperations": []any{"delete-pod"},
					"allowedNamespaces": []any{"default"},
					"allowedKinds":      []any{"Secret"},
				},
			},
		}
		errs := validators["ActionProfile"].validate(context.Background(), badAP)
		if len(errs) < 2 {
			t.Fatalf("expected >= 2 validation errors for unsafe ActionProfile (Auto+delete-pod and Secret kind), got %d: %v", len(errs), errs)
		}

		badTP := map[string]any{
			"apiVersion": "faberops.dev/v1alpha1",
			"kind":       "ToolProfile",
			"metadata": map[string]any{
				"name":      "wildcard-tools",
				"namespace": "faber",
			},
			"spec": map[string]any{
				"oci": map[string]any{
					"enabled":           true,
					"allowedRegistries": []any{"*"},
				},
				"httpFetch": map[string]any{
					"enabled":      true,
					"allowedHosts": []any{"*"},
				},
			},
		}
		tpErrs := validators["ToolProfile"].validate(context.Background(), badTP)
		if len(tpErrs) < 2 {
			t.Fatalf("expected >= 2 validation errors for wildcard ToolProfile, got %d: %v", len(tpErrs), tpErrs)
		}
	})
}

func TestResolveToolsV140CodeModeOCIHTTPFetch(t *testing.T) {
	t.Parallel()

	hideTrue := true
	hideFalse := false
	prof1 := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "base-tools", Namespace: "faber"},
		Spec: ToolProfileSpec{
			CodeMode: &CodeModeToolConfig{
				Enabled:             true,
				HideWrappedTools:    &hideTrue,
				MaxSteps:            100000,
				MaxToolCalls:        25,
				MaxOutputBytes:      32768,
				MaxBatchConcurrency: 4,
				Timeout:             &metav1.Duration{Duration: 15 * time.Second},
			},
			OCI: &OCIToolConfig{
				Enabled:           true,
				AllowedRegistries: []string{"ghcr.io", "registry.k8s.io"},
				AuthSecretRef:     &SecretKeyRef{Name: "oci-creds", Key: "config.json"},
			},
			HTTPFetch: &HTTPFetchToolConfig{
				Enabled:      true,
				AllowedHosts: []string{"api.osv.dev"},
				MaxBytes:     65536,
				Timeout:      &metav1.Duration{Duration: 10 * time.Second},
			},
		},
	}

	inline := ToolsConfig{
		CodeMode: &CodeModeToolConfig{
			Enabled:          true,
			HideWrappedTools: &hideFalse,
			MaxSteps:         200000,
		},
		OCI: &OCIToolConfig{
			Enabled:           true,
			AllowedRegistries: []string{"registry.k8s.io", "docker.io"},
		},
		HTTPFetch: &HTTPFetchToolConfig{
			Enabled:      true,
			AllowedHosts: []string{"api.github.com", "api.osv.dev"},
			MaxBytes:     131072,
		},
	}

	resolved, err := ResolveTools([]*ToolProfile{prof1}, inline)
	if err != nil {
		t.Fatalf("ResolveTools failed: %v", err)
	}
	if resolved.CodeMode == nil || !resolved.CodeMode.Enabled {
		t.Fatalf("expected CodeMode enabled, got %+v", resolved.CodeMode)
	}
	if resolved.CodeMode.HideWrappedTools == nil || *resolved.CodeMode.HideWrappedTools {
		t.Errorf("expected inline hideWrappedTools=false to override profile")
	}
	if resolved.CodeMode.MaxSteps != 200000 || resolved.CodeMode.MaxToolCalls != 25 || resolved.CodeMode.MaxBatchConcurrency != 4 {
		t.Errorf("unexpected merged CodeMode limits: %+v", resolved.CodeMode)
	}
	if resolved.OCI == nil || !slices.Equal(resolved.OCI.AllowedRegistries, []string{"ghcr.io", "registry.k8s.io", "docker.io"}) {
		t.Errorf("unexpected merged OCI config: %+v", resolved.OCI)
	}
	if resolved.OCI.AuthSecretRef == nil || resolved.OCI.AuthSecretRef.Name != "oci-creds" {
		t.Errorf("expected inherited OCI authSecretRef, got %+v", resolved.OCI.AuthSecretRef)
	}
	if resolved.HTTPFetch == nil || !slices.Equal(resolved.HTTPFetch.AllowedHosts, []string{"api.osv.dev", "api.github.com"}) || resolved.HTTPFetch.MaxBytes != 131072 {
		t.Errorf("unexpected merged HTTPFetch config: %+v", resolved.HTTPFetch)
	}

	// Wildcards must be rejected in Go resolution as defense-in-depth.
	if _, err := ResolveTools(nil, ToolsConfig{OCI: &OCIToolConfig{Enabled: true, AllowedRegistries: []string{"*"}}}); err == nil {
		t.Error("expected wildcard OCI registry to fail ResolveTools")
	}
	if _, err := ResolveTools(nil, ToolsConfig{HTTPFetch: &HTTPFetchToolConfig{Enabled: true, AllowedHosts: []string{"*.example.com"}}}); err == nil {
		t.Error("expected wildcard HTTPFetch host to fail ResolveTools")
	}
}

func TestResolveActionProfileAndSafetyInvariants(t *testing.T) {
	t.Parallel()

	minRep := int32(1)
	maxRep := int32(4)

	tmpl := &PolicyTemplate{
		Spec: PolicyTemplateSpec{
			ActionProfileRefs: []LocalObjectRef{{Name: "base-actions"}, {Name: "shared"}},
		},
	}
	pol := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			ActionProfileRefs: []LocalObjectRef{{Name: "shared"}, {Name: "policy-actions"}},
			TrustMode:         TrustModeAITL,
		},
	}
	route := &RouteRule{
		Name:             "restart-app",
		Action:           RouteActionK8sAction,
		ActionProfileRef: &LocalObjectRef{Name: "route-actions"},
		Draft:            true,
	}

	names := EffectiveActionProfileNames(tmpl, pol, route)
	wantNames := []string{"base-actions", "shared", "policy-actions", "route-actions"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("EffectiveActionProfileNames = %v, want %v", names, wantNames)
	}

	baseAP := &ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "base-actions", Namespace: "faber"},
		Spec: ActionProfileSpec{
			TrustMode: TrustModeHITL,
			ChangeFreeze: &ChangeFreezeConfig{
				Windows: []ChangeFreezeWindow{{Name: "weekend", DaysOfWeek: []string{"Sat", "Sun"}, StartHour: 0, EndHour: 23, Mode: ChangeFreezeModeDowngradeToHITL}},
			},
			OpenPR: &OpenPRActionConfig{CommentOnPR: true, PushToPR: &PushToPRActionConfig{Enabled: true, AllowedAuthors: []string{"renovate[bot]"}}},
			K8sAction: &K8sActionConfig{
				Enabled:           true,
				AllowedOperations: []K8sActionOperation{K8sActionOperationRolloutRestart},
				AllowedNamespaces: []string{"apps"},
				AllowedKinds:      []string{"Deployment"},
				MaxTargets:        1,
				MinReplicas:       &minRep,
				MaxReplicas:       &maxRep,
			},
			PostCheck: &PostCheckConfig{
				Enabled:   true,
				Delay:     &metav1.Duration{Duration: time.Minute},
				OnFailure: PostCheckFailureRollbackAndDemote,
			},
		},
	}
	extraAP := &ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "route-actions", Namespace: "faber"},
		Spec: ActionProfileSpec{
			CreateIssue: &CreateIssueActionConfig{Enabled: true, Labels: []string{"ops"}, DedupeByTitle: true},
			Webhook:     &WebhookActionConfig{Enabled: true, URL: "https://hooks.example.com/faber", Headers: map[string]string{"X-Env": "prod"}},
			K8sAction: &K8sActionConfig{
				Enabled:           true,
				AllowedOperations: []K8sActionOperation{K8sActionOperationScale},
				AllowedNamespaces: []string{"payments"},
				AllowedKinds:      []string{"StatefulSet"},
				MaxTargets:        2,
			},
		},
	}

	resolved, err := ResolveActionProfile([]*ActionProfile{baseAP, extraAP}, pol, route)
	if err != nil {
		t.Fatalf("ResolveActionProfile failed: %v", err)
	}
	if resolved.TrustMode != TrustModeAITL {
		t.Errorf("TrustMode = %q, want %q", resolved.TrustMode, TrustModeAITL)
	}
	if resolved.OpenPR == nil || !resolved.OpenPR.Draft || !resolved.OpenPR.CommentOnPR {
		t.Errorf("unexpected OpenPR config: %+v", resolved.OpenPR)
	}
	if resolved.K8sAction == nil || resolved.K8sAction.MaxTargets != 2 || len(resolved.K8sAction.AllowedOperations) != 2 || len(resolved.K8sAction.AllowedNamespaces) != 2 {
		t.Errorf("unexpected merged K8sAction: %+v", resolved.K8sAction)
	}

	// ShadowMode forces Observe regardless of policy or route TrustMode.
	shadowPol := pol.DeepCopy()
	shadowPol.Spec.ShadowMode = true
	shadowRes, err := ResolveActionProfile([]*ActionProfile{baseAP}, shadowPol, &RouteRule{Name: "r", TrustMode: TrustModeAuto})
	if err != nil {
		t.Fatalf("shadow ResolveActionProfile failed: %v", err)
	}
	if !shadowRes.ShadowMode || shadowRes.TrustMode != TrustModeObserve {
		t.Errorf("expected ShadowMode to force Observe, got shadow=%v mode=%q", shadowRes.ShadowMode, shadowRes.TrustMode)
	}

	// Legacy route.RequireApproval downgrades Auto/AITL to HITL.
	hitlRes, err := ResolveActionProfile([]*ActionProfile{baseAP}, pol, &RouteRule{Name: "r", RequireApproval: true})
	if err != nil {
		t.Fatalf("requireApproval ResolveActionProfile failed: %v", err)
	}
	if hitlRes.TrustMode != TrustModeHITL {
		t.Errorf("expected requireApproval to downgrade to HITL, got %q", hitlRes.TrustMode)
	}

	// Auto + delete-pod must fail runtime validation.
	destructiveAP := &ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: "faber"},
		Spec: ActionProfileSpec{
			TrustMode: TrustModeAuto,
			K8sAction: &K8sActionConfig{
				Enabled:           true,
				AllowedOperations: []K8sActionOperation{K8sActionOperationDeletePod},
				AllowedNamespaces: []string{"default"},
			},
		},
	}
	if _, err := ResolveActionProfile([]*ActionProfile{destructiveAP}, nil, nil); err == nil {
		t.Error("expected Auto + delete-pod to fail ResolveActionProfile")
	}

	// Forbidden kind Secret must fail runtime validation.
	secretAP := &ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-secret", Namespace: "faber"},
		Spec: ActionProfileSpec{
			TrustMode: TrustModeHITL,
			K8sAction: &K8sActionConfig{
				Enabled:           true,
				AllowedOperations: []K8sActionOperation{K8sActionOperationAnnotate},
				AllowedNamespaces: []string{"default"},
				AllowedKinds:      []string{"Secrets"},
			},
		},
	}
	if _, err := ResolveActionProfile([]*ActionProfile{secretAP}, nil, nil); err == nil {
		t.Error("expected forbidden kind Secrets to fail ResolveActionProfile")
	}
}

func TestLearningConfigDefaultsAndValidation(t *testing.T) {
	t.Parallel()

	// Omitted spec.learning defaults to active learning enabled with baseline defaults.
	var emptyRepo GitOpsRepositorySpec
	got := emptyRepo.EffectiveLearning()
	if !got.Enabled || !got.Draft || got.RulesFile != DefaultLearningRulesFile || got.Cooldown != DefaultLearningCooldown || got.MinSignals != DefaultLearningMinSignals || got.MaxRules != DefaultLearningMaxRules {
		t.Fatalf("unexpected default EffectiveLearning for nil Learning: %+v", got)
	}

	// Empty LearningConfig struct still defaults nil Enabled and nil Draft to true.
	nilBools := GitOpsRepositorySpec{Learning: &LearningConfig{}}
	gotNilBools := nilBools.EffectiveLearning()
	if !gotNilBools.Enabled || !gotNilBools.Draft {
		t.Fatalf("expected nil Enabled and Draft to default to true, got %+v", gotNilBools)
	}

	// Explicit opt-out and overrides.
	f := false
	custom := GitOpsRepositorySpec{
		Learning: &LearningConfig{
			Enabled:    &f,
			RulesFile:  "docs/agent-rules.md",
			Cooldown:   &metav1.Duration{Duration: 12 * time.Hour},
			MinSignals: 5,
			MaxRules:   250,
			Draft:      &f,
			PRLabels:   []string{" faber-learning ", "ops", "ops"},
		},
	}
	gotCustom := custom.EffectiveLearning()
	if gotCustom.Enabled || gotCustom.Draft {
		t.Fatalf("expected explicit enabled=false and draft=false, got %+v", gotCustom)
	}
	if gotCustom.RulesFile != "docs/agent-rules.md" || gotCustom.Cooldown != 12*time.Hour || gotCustom.MinSignals != 5 || gotCustom.MaxRules != 250 {
		t.Fatalf("unexpected custom EffectiveLearning: %+v", gotCustom)
	}
	if !slices.Equal(gotCustom.PRLabels, []string{"faber-learning", "ops"}) {
		t.Fatalf("unexpected PRLabels: %v", gotCustom.PRLabels)
	}

	// Defense-in-depth validation in Go.
	if err := ValidateLearningConfig(custom.Learning); err != nil {
		t.Fatalf("expected valid LearningConfig, got %v", err)
	}
	for _, bad := range []*LearningConfig{
		{RulesFile: "/etc/passwd"},
		{RulesFile: "../rules.md"},
		{RulesFile: ".faber/../secret.md"},
		{RulesFile: `..\rules.md`},
		{Cooldown: &metav1.Duration{Duration: -time.Second}},
		{MinSignals: 101},
		{MaxRules: 501},
		{PRLabels: []string{"ok", ""}},
	} {
		if err := ValidateLearningConfig(bad); err == nil {
			t.Errorf("expected ValidateLearningConfig(%+v) to fail", bad)
		}
	}

	// DeepCopy independence.
	cp := custom.DeepCopy()
	cp.Learning.PRLabels[0] = "mutated"
	if custom.Learning.PRLabels[0] == "mutated" {
		t.Fatal("DeepCopy did not isolate LearningConfig.PRLabels")
	}
}

func TestResolveCorrelationTemplateAndPolicyPrecedence(t *testing.T) {
	t.Parallel()

	// Both nil -> disabled with defaults populated.
	res, err := ResolveCorrelation(nil, nil)
	if err != nil {
		t.Fatalf("ResolveCorrelation(nil, nil): %v", err)
	}
	if res.Enabled || res.Window != DefaultCorrelationWindow || res.GroupBy != DefaultCorrelationGroupBy || res.MaxGroupSize != DefaultCorrelationMaxGroupSize {
		t.Fatalf("unexpected default ResolvedCorrelation: %+v", res)
	}

	// Template enables correlation, policy omits it -> inherits template.
	tmpl := &PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "db-burst", Namespace: "faber"},
		Spec: PolicyTemplateSpec{
			Correlation: &CorrelationConfig{
				Enabled:      true,
				Window:       &metav1.Duration{Duration: 2 * time.Minute},
				GroupBy:      CorrelationGroupByOwner,
				MaxGroupSize: 15,
			},
		},
	}
	polInherit := &MaintenancePolicy{ObjectMeta: metav1.ObjectMeta{Name: "app-watch", Namespace: "faber"}}
	res, err = ResolveCorrelation(tmpl, polInherit)
	if err != nil {
		t.Fatalf("ResolveCorrelation inherit: %v", err)
	}
	if !res.Enabled || res.Window != 2*time.Minute || res.GroupBy != CorrelationGroupByOwner || res.MaxGroupSize != 15 {
		t.Fatalf("expected inherited template correlation, got %+v", res)
	}

	// Policy overrides partial fields while keeping inherited window and groupBy.
	polPartial := &MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "app-watch", Namespace: "faber"},
		Spec: MaintenancePolicySpec{
			Correlation: &CorrelationConfig{
				Enabled:      true,
				MaxGroupSize: 40,
			},
		},
	}
	res, err = ResolveCorrelation(tmpl, polPartial)
	if err != nil {
		t.Fatalf("ResolveCorrelation partial override: %v", err)
	}
	if !res.Enabled || res.Window != 2*time.Minute || res.GroupBy != CorrelationGroupByOwner || res.MaxGroupSize != 40 {
		t.Fatalf("unexpected merged correlation: %+v", res)
	}

	// Policy explicitly disables correlation inherited from template.
	polDisable := &MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "app-watch", Namespace: "faber"},
		Spec: MaintenancePolicySpec{
			Correlation: &CorrelationConfig{Enabled: false},
		},
	}
	res, err = ResolveCorrelation(tmpl, polDisable)
	if err != nil {
		t.Fatalf("ResolveCorrelation disable override: %v", err)
	}
	if res.Enabled {
		t.Fatalf("expected policy enabled=false to disable inherited template correlation, got %+v", res)
	}

	// Standalone policy with enabled=true gets runtime defaults (30s, signature, 20).
	polDefaults := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Correlation: &CorrelationConfig{Enabled: true},
		},
	}
	res, err = ResolveCorrelation(nil, polDefaults)
	if err != nil {
		t.Fatalf("ResolveCorrelation standalone defaults: %v", err)
	}
	if !res.Enabled || res.Window != 30*time.Second || res.GroupBy != CorrelationGroupBySignature || res.MaxGroupSize != 20 {
		t.Fatalf("unexpected standalone defaults: %+v", res)
	}

	// Validation errors for out-of-range window, groupBy, and maxGroupSize.
	for _, bad := range []*CorrelationConfig{
		{Enabled: true, Window: &metav1.Duration{Duration: 6 * time.Minute}},
		{Enabled: true, Window: &metav1.Duration{Duration: 0}},
		{Enabled: true, Window: &metav1.Duration{Duration: -5 * time.Second}},
		{Enabled: true, GroupBy: "cluster"},
		{Enabled: true, MaxGroupSize: 1},
		{Enabled: true, MaxGroupSize: 101},
	} {
		if _, err := ResolveCorrelation(nil, &MaintenancePolicy{Spec: MaintenancePolicySpec{Correlation: bad}}); err == nil {
			t.Errorf("expected ResolveCorrelation to reject %+v", bad)
		}
	}

	// Compact RemediationRunStatus.Correlation fits cleanly within etcd 64 KiB budget.
	now := metav1.Now()
	later := metav1.NewTime(now.Add(30 * time.Second))
	runStatus := &RemediationRunStatus{
		Phase: RunPhaseSucceeded,
		Correlation: &CorrelationStatus{
			GroupID:           "sig-sqlstate-08006-abc123",
			GroupBy:           CorrelationGroupBySignature,
			AbsorbedCount:     11,
			AffectedWorkloads: []string{"apps/api-1", "apps/api-2", "apps/worker"},
			Summary:           "12 workloads reported Postgres connection failure within 30s window",
			WindowStartedAt:   &now,
			WindowClosedAt:    &later,
		},
	}
	if err := ValidateStatusSize(runStatus); err != nil {
		t.Fatalf("expected CorrelationStatus within 64 KiB etcd budget, got %v", err)
	}
	statusCopy := runStatus.DeepCopy()
	statusCopy.Correlation.AffectedWorkloads[0] = "mutated"
	if runStatus.Correlation.AffectedWorkloads[0] == "mutated" {
		t.Fatal("DeepCopy did not isolate CorrelationStatus.AffectedWorkloads")
	}
}

func TestToolProfileSandboxVariantAndEffectiveSandbox(t *testing.T) {
	t.Parallel()

	variantCases := []struct {
		input string
		want  string
	}{
		{input: "base", want: "faber-validator"},
		{input: "security", want: "faber-validator-security"},
		{input: "iac", want: "faber-validator-iac"},
		{input: " Security ", want: "faber-validator-security"},
		{input: "", want: ""},
		{input: "custom", want: ""},
	}
	for _, tc := range variantCases {
		if got := DefaultSandboxTemplateForVariant(tc.input); got != tc.want {
			t.Errorf("DefaultSandboxTemplateForVariant(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	repo := &GitOpsRepository{
		Spec: GitOpsRepositorySpec{
			Validation: &ValidationConfig{
				SandboxTemplateRef: &ObjectRef{Name: "repo-default-sandbox", Namespace: "faber"},
			},
		},
	}
	profVariant := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "sec-tools", Namespace: "faber"},
		Spec: ToolProfileSpec{
			Sandbox: &SandboxVariantConfig{Variant: SandboxVariantSecurity},
		},
	}
	profExplicitRef := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-tools", Namespace: "faber"},
		Spec: ToolProfileSpec{
			Sandbox: &SandboxVariantConfig{
				Variant:     SandboxVariantIaC,
				TemplateRef: &ObjectRef{Name: "custom-iac-template", Namespace: "platform"},
			},
		},
	}
	polExplicit := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Tools: ToolsConfig{
				Sandbox: &SandboxToolConfig{
					Enabled:     true,
					TemplateRef: &ObjectRef{Name: "policy-override-template", Namespace: "team-a"},
				},
			},
		},
	}
	polImplicit := &MaintenancePolicy{
		Spec: MaintenancePolicySpec{
			Tools: ToolsConfig{
				Sandbox: &SandboxToolConfig{Enabled: true},
			},
		},
	}

	// 1. Explicit MaintenancePolicy.spec.tools.sandbox.templateRef wins over everything.
	got := EffectiveSandbox(polExplicit, []*ToolProfile{profVariant, profExplicitRef}, repo)
	if !got.Enabled || got.TemplateRef == nil || got.TemplateRef.Name != "policy-override-template" || got.TemplateRef.Namespace != "team-a" {
		t.Fatalf("expected policy templateRef to win, got %+v", got)
	}
	if got.Variant != SandboxVariantIaC {
		t.Fatalf("expected resolved variant %q from latest ToolProfile, got %q", SandboxVariantIaC, got.Variant)
	}

	// 2. ToolProfile.spec.sandbox.templateRef wins over variant and repo default.
	got = EffectiveSandbox(polImplicit, []*ToolProfile{profVariant, profExplicitRef}, repo)
	if !got.Enabled || got.TemplateRef == nil || got.TemplateRef.Name != "custom-iac-template" || got.TemplateRef.Namespace != "platform" {
		t.Fatalf("expected ToolProfile templateRef to win, got %+v", got)
	}

	// 3. ToolProfile.spec.sandbox.variant maps to DefaultSandboxTemplateForVariant and wins over repo default.
	got = EffectiveSandbox(polImplicit, []*ToolProfile{profVariant}, repo)
	if !got.Enabled || got.Variant != SandboxVariantSecurity || got.TemplateRef == nil || got.TemplateRef.Name != "faber-validator-security" || got.TemplateRef.Namespace != "" {
		t.Fatalf("expected variant template faber-validator-security, got %+v", got)
	}

	// Later ToolProfile with variant-only overrides earlier ToolProfile's explicit templateRef.
	profBase := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "base-tools", Namespace: "faber"},
		Spec: ToolProfileSpec{
			Sandbox: &SandboxVariantConfig{Variant: SandboxVariantBase},
		},
	}
	got = EffectiveSandbox(polImplicit, []*ToolProfile{profExplicitRef, profBase}, repo)
	if got.TemplateRef == nil || got.TemplateRef.Name != "faber-validator" || got.Variant != SandboxVariantBase {
		t.Fatalf("expected later variant-only profile to select faber-validator, got %+v", got)
	}

	// 4. Repo fallback when neither policy nor ToolProfile sets sandbox template or variant.
	got = EffectiveSandbox(polImplicit, []*ToolProfile{{ObjectMeta: metav1.ObjectMeta{Name: "empty"}}}, repo)
	if got.TemplateRef == nil || got.TemplateRef.Name != "repo-default-sandbox" || got.TemplateRef.Namespace != "faber" {
		t.Fatalf("expected repo validation sandboxTemplateRef fallback, got %+v", got)
	}

	// 5. Nothing configured -> nil TemplateRef.
	got = EffectiveSandbox(polImplicit, nil, nil)
	if got.TemplateRef != nil || got.Variant != "" {
		t.Fatalf("expected nil TemplateRef when unconfigured, got %+v", got)
	}

	// ResolveTools carries ToolProfile.Spec.Sandbox and validates unknown variants.
	resolvedTools, err := ResolveTools([]*ToolProfile{profVariant}, ToolsConfig{})
	if err != nil {
		t.Fatalf("ResolveTools with security variant: %v", err)
	}
	if resolvedTools.Sandbox == nil || resolvedTools.Sandbox.Variant != SandboxVariantSecurity {
		t.Fatalf("expected ResolvedTools.Sandbox variant security, got %+v", resolvedTools.Sandbox)
	}
	badProf := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-variant"},
		Spec:       ToolProfileSpec{Sandbox: &SandboxVariantConfig{Variant: "unknown"}},
	}
	if _, err := ResolveTools([]*ToolProfile{badProf}, ToolsConfig{}); err == nil {
		t.Fatal("expected ResolveTools to reject unknown sandbox.variant")
	}
}

func TestTargetClusterAdmissionAndHelpers(t *testing.T) {
	t.Parallel()

	validators := loadCompiledCRDValidators(t)
	tcValidator, ok := validators["TargetCluster"]
	if !ok {
		t.Fatal("TargetCluster CRD validator not found in config/crd/bases")
	}

	ctx := context.Background()
	makeObj := func(spec map[string]any) map[string]any {
		return map[string]any{
			"apiVersion": GroupVersion.String(),
			"kind":       "TargetCluster",
			"metadata": map[string]any{
				"name":      "eu-west-dr",
				"namespace": "faber",
			},
			"spec": spec,
		}
	}

	// Rejects neither auth method set.
	if errs := tcValidator.validate(ctx, makeObj(map[string]any{
		"defaultNamespace": "apps",
	})); len(errs) == 0 {
		t.Fatal("expected TargetCluster with neither kubeconfigSecretRef nor endpoint to be rejected")
	}

	// Rejects both auth methods set simultaneously.
	if errs := tcValidator.validate(ctx, makeObj(map[string]any{
		"kubeconfigSecretRef": map[string]any{"name": "kc-secret", "key": "kubeconfig"},
		"endpoint": map[string]any{
			"server":               "https://dr.example.com:6443",
			"bearerTokenSecretRef": map[string]any{"name": "tok-secret", "key": "token"},
		},
	})); len(errs) == 0 {
		t.Fatal("expected TargetCluster with both kubeconfigSecretRef and endpoint to be rejected")
	}

	// Rejects non-http/https server URL.
	if errs := tcValidator.validate(ctx, makeObj(map[string]any{
		"endpoint": map[string]any{
			"server":               "grpc://dr.example.com:6443",
			"bearerTokenSecretRef": map[string]any{"name": "tok-secret", "key": "token"},
		},
	})); len(errs) == 0 {
		t.Fatal("expected TargetCluster with non-http/https server to be rejected")
	}

	// Rejects endpoint missing bearerTokenSecretRef.
	if errs := tcValidator.validate(ctx, makeObj(map[string]any{
		"endpoint": map[string]any{
			"server": "https://dr.example.com:6443",
		},
	})); len(errs) == 0 {
		t.Fatal("expected TargetCluster with endpoint missing bearerTokenSecretRef to be rejected")
	}

	// Accepts valid kubeconfigSecretRef.
	if errs := tcValidator.validate(ctx, makeObj(map[string]any{
		"kubeconfigSecretRef": map[string]any{"name": "kc-secret", "key": "kubeconfig"},
		"defaultNamespace":    "apps",
		"allowedNamespaces":   []any{"apps", "observability"},
		"labels":              map[string]any{"region": "eu-west", "tier": "dr"},
	})); len(errs) > 0 {
		t.Fatalf("expected valid kubeconfigSecretRef TargetCluster to pass, got %v", errs)
	}

	// Accepts valid endpoint with CA secret and explicit readOnly=false.
	if errs := tcValidator.validate(ctx, makeObj(map[string]any{
		"endpoint": map[string]any{
			"server":                "https://dr.example.com:6443",
			"caSecretRef":           map[string]any{"name": "dr-ca", "key": "ca.crt"},
			"bearerTokenSecretRef":  map[string]any{"name": "dr-token", "key": "token"},
			"insecureSkipTLSVerify": false,
		},
		"readOnly": false,
	})); len(errs) > 0 {
		t.Fatalf("expected valid endpoint TargetCluster to pass, got %v", errs)
	}

	// EffectiveReadOnly defaults to true when nil and honors explicit true/false.
	var defaultSpec TargetClusterSpec
	if !defaultSpec.EffectiveReadOnly() {
		t.Fatal("expected nil ReadOnly to default to true")
	}
	if defaultSpec.EffectiveKubeconfigKey() != DefaultKubeconfigSecretKey {
		t.Fatalf("expected default kubeconfig key %q, got %q", DefaultKubeconfigSecretKey, defaultSpec.EffectiveKubeconfigKey())
	}
	f := false
	rwSpec := TargetClusterSpec{
		ReadOnly:            &f,
		KubeconfigSecretRef: &SecretKeyRef{Name: "kc", Key: " custom.yaml "},
	}
	if rwSpec.EffectiveReadOnly() {
		t.Fatal("expected explicit ReadOnly=false to return false")
	}
	if rwSpec.EffectiveKubeconfigKey() != "custom.yaml" {
		t.Fatalf("expected trimmed kubeconfig key custom.yaml, got %q", rwSpec.EffectiveKubeconfigKey())
	}

	// DeepCopy independence on TargetCluster.
	orig := &TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "dr", Namespace: "faber"},
		Spec: TargetClusterSpec{
			AllowedNamespaces: []string{"apps"},
			Labels:            map[string]string{"env": "prod"},
			Endpoint: &TargetClusterEndpoint{
				Server:               "https://dr.example.com:6443",
				BearerTokenSecretRef: &SecretKeyRef{Name: "tok", Key: "token"},
			},
		},
	}
	cp := orig.DeepCopy()
	cp.Spec.AllowedNamespaces[0] = "mutated"
	cp.Spec.Labels["env"] = "dev"
	cp.Spec.Endpoint.BearerTokenSecretRef.Name = "mutated"
	if orig.Spec.AllowedNamespaces[0] != "apps" || orig.Spec.Labels["env"] != "prod" || orig.Spec.Endpoint.BearerTokenSecretRef.Name != "tok" {
		t.Fatal("TargetCluster.DeepCopy did not isolate nested fields")
	}
}

func TestOwnerACLResolutionAndMultiApprovalStatus(t *testing.T) {
	t.Parallel()

	// 1. All nil -> unconfigured, default MinApprovals=1, allows any actor.
	empty := ResolveOwnerACL(nil, nil, nil)
	if empty.Configured || empty.HasSubjects() || empty.MinApprovals != 1 || empty.RequireDistinctApprover {
		t.Fatalf("unexpected empty ResolveOwnerACL result: %+v", empty)
	}
	if !empty.Allows("anyone", nil) {
		t.Fatal("expected unconfigured ACL to allow any actor")
	}

	tmpl := &PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "org-base", Namespace: "faber"},
		Spec: PolicyTemplateSpec{
			Owners: &OwnerACLConfig{
				Users:        []string{"alice@example.com"},
				Groups:       []string{"platform-sre"},
				MinApprovals: 2,
			},
		},
	}
	polExtend := &MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", Namespace: "faber"},
		Spec: MaintenancePolicySpec{
			Owners: &OwnerACLConfig{
				Users:  []string{" bob@example.com ", "alice@example.com"},
				Groups: []string{"payments-owners"},
			},
		},
	}

	// 2. Policy extends template users/groups and inherits template MinApprovals when omitted.
	merged := ResolveOwnerACL(polExtend, tmpl, nil)
	if !merged.Configured || merged.MinApprovals != 2 || merged.RequireDistinctApprover {
		t.Fatalf("expected inherited MinApprovals=2 without RequireDistinctApprover, got %+v", merged)
	}
	if !slices.Equal(merged.Users, []string{"alice@example.com", "bob@example.com"}) {
		t.Fatalf("unexpected merged Users: %v", merged.Users)
	}
	if !slices.Equal(merged.Groups, []string{"platform-sre", "payments-owners"}) {
		t.Fatalf("unexpected merged Groups: %v", merged.Groups)
	}
	if !merged.Allows("bob@example.com", nil) || !merged.Allows("charlie", []string{"platform-sre"}) {
		t.Fatal("expected merged ACL to allow matching user and group")
	}
	if merged.Allows("outsider@example.com", []string{"guests"}) {
		t.Fatal("expected merged ACL to reject unauthorized actor")
	}

	// 3. Policy explicitly overrides template MinApprovals and enables RequireDistinctApprover.
	polOverride := &MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "payments-strict", Namespace: "faber"},
		Spec: MaintenancePolicySpec{
			Owners: &OwnerACLConfig{
				Users:                   []string{"bob@example.com"},
				RequireDistinctApprover: true,
				MinApprovals:            3,
			},
		},
	}
	overridden := ResolveOwnerACL(polOverride, tmpl, nil)
	if overridden.MinApprovals != 3 || !overridden.RequireDistinctApprover {
		t.Fatalf("expected policy override MinApprovals=3 and RequireDistinctApprover=true, got %+v", overridden)
	}

	// 4. ActionProfile without users/groups inherits policy/template subjects while tightening approval controls.
	apControlsOnly := &ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "two-person", Namespace: "faber"},
		Spec: ActionProfileSpec{
			Approvers: &OwnerACLConfig{
				RequireDistinctApprover: true,
				MinApprovals:            2,
			},
		},
	}
	withControls := ResolveOwnerACL(polExtend, tmpl, apControlsOnly)
	if !slices.Equal(withControls.Users, []string{"alice@example.com", "bob@example.com"}) ||
		!slices.Equal(withControls.Groups, []string{"platform-sre", "payments-owners"}) {
		t.Fatalf("expected ActionProfile without subjects to inherit policy/template subjects, got %+v", withControls)
	}
	if !withControls.RequireDistinctApprover || withControls.MinApprovals != 2 {
		t.Fatalf("expected ActionProfile controls applied, got %+v", withControls)
	}

	// 5. ActionProfile with explicit subjects scopes approvers and never weakens stricter policy MinApprovals.
	apScoped := &ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-k8s", Namespace: "faber"},
		Spec: ActionProfileSpec{
			Approvers: &OwnerACLConfig{
				Groups:       []string{"prod-approvers"},
				MinApprovals: 2,
			},
		},
	}
	scoped := ResolveOwnerACL(polOverride, tmpl, apScoped)
	if len(scoped.Users) != 0 || !slices.Equal(scoped.Groups, []string{"prod-approvers"}) {
		t.Fatalf("expected explicit ActionProfile approvers to scope subjects, got %+v", scoped)
	}
	if scoped.Allows("bob@example.com", []string{"payments-owners"}) {
		t.Fatal("expected policy-only owner to be denied when ActionProfile restricts approvers")
	}
	if !scoped.Allows("dave@example.com", []string{"prod-approvers"}) {
		t.Fatal("expected ActionProfile approver group member to be allowed")
	}
	if scoped.MinApprovals != 3 || !scoped.RequireDistinctApprover {
		t.Fatalf("expected stricter policy MinApprovals=3 and RequireDistinctApprover=true preserved, got %+v", scoped)
	}

	// 6. ResolveActionProfile merges Approvers across ActionProfiles.
	resolvedAP, err := ResolveActionProfile([]*ActionProfile{apControlsOnly, apScoped}, polExtend, nil)
	if err != nil {
		t.Fatalf("ResolveActionProfile failed: %v", err)
	}
	if resolvedAP.Approvers == nil || !resolvedAP.Approvers.RequireDistinctApprover || resolvedAP.Approvers.MinApprovals != 2 || !slices.Equal(resolvedAP.Approvers.Groups, []string{"prod-approvers"}) {
		t.Fatalf("unexpected ResolvedActionProfile.Approvers: %+v", resolvedAP.Approvers)
	}

	// 7. CRD OpenAPI validation on OwnerACLConfig bounds (minApprovals 1..5).
	validators := loadCompiledCRDValidators(t)
	apVal := validators["ActionProfile"]
	if errs := apVal.validate(context.Background(), map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "ActionProfile",
		"metadata":   map[string]any{"name": "bad-ap", "namespace": "faber"},
		"spec": map[string]any{
			"approvers": map[string]any{"minApprovals": int64(6)},
		},
	}); len(errs) == 0 {
		t.Fatal("expected ActionProfile approvers.minApprovals=6 to be rejected by CRD schema")
	}
	if errs := apVal.validate(context.Background(), map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "ActionProfile",
		"metadata":   map[string]any{"name": "ok-ap", "namespace": "faber"},
		"spec": map[string]any{
			"approvers": map[string]any{
				"users":                   []any{"alice@example.com"},
				"groups":                  []any{"prod-approvers"},
				"requireDistinctApprover": true,
				"minApprovals":            int64(2),
			},
		},
	}); len(errs) > 0 {
		t.Fatalf("expected valid ActionProfile with approvers to pass, got %v", errs)
	}

	// 8. Multi-approval ApprovalStatus fits within 64 KiB etcd budget and DeepCopy isolates records.
	now := metav1.Now()
	status := &RemediationRunStatus{
		Phase: RunPhaseWaitingApproval,
		Approval: &ApprovalStatus{
			Required:          true,
			State:             ApprovalStatePending,
			RequiredApprovals: 2,
			Approvals: []ApprovalRecord{
				{Actor: "alice@example.com", DecidedAt: &now, Comment: "verified diff"},
			},
		},
	}
	if err := ValidateStatusSize(status); err != nil {
		t.Fatalf("expected multi-approval status within 64 KiB budget, got %v", err)
	}
	statusCopy := status.DeepCopy()
	statusCopy.Approval.Approvals[0].Actor = "mutated"
	if status.Approval.Approvals[0].Actor != "alice@example.com" {
		t.Fatal("DeepCopy did not isolate ApprovalStatus.Approvals")
	}
}

func TestEffectiveTargetClustersAndClusterScopedK8sTools(t *testing.T) {
	t.Parallel()

	tp1 := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "mesh-read", Namespace: "faber"},
		Spec: ToolProfileSpec{
			TargetClusterRefs: []ObjectRef{
				{Name: "eu-west-dr"},
				{Name: "us-east-prod", Namespace: "platform"},
				{Name: "   "},
			},
			Kubernetes: []K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"pods"}, Namespaces: []string{"apps"}},
				{APIGroups: []string{""}, Resources: []string{"pods"}, Namespaces: []string{"apps"}, Cluster: "eu-west-dr"},
			},
		},
	}
	tp2 := &ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "extra-read", Namespace: "faber"},
		Spec: ToolProfileSpec{
			TargetClusterRefs: []ObjectRef{
				{Name: "eu-west-dr", Namespace: "faber"}, // duplicate of omitted-ns ref in faber
				{Name: "eu-west-dr", Namespace: "other"}, // distinct namespace
			},
			Kubernetes: []K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"pods"}, Namespaces: []string{"apps"}, Cluster: "eu-west-dr"}, // duplicate
			},
		},
	}
	pol := &MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mesh-policy", Namespace: "faber"},
		Spec: MaintenancePolicySpec{
			TargetClusterRefs: []ObjectRef{
				{Name: "us-east-prod", Namespace: "platform"}, // duplicate
				{Name: "ap-south-edge"},
			},
		},
	}

	got := EffectiveTargetClusters(pol, []*ToolProfile{nil, tp1, tp2})
	want := []ObjectRef{
		{Name: "eu-west-dr"},
		{Name: "us-east-prod", Namespace: "platform"},
		{Name: "eu-west-dr", Namespace: "other"},
		{Name: "ap-south-edge"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("EffectiveTargetClusters() = %+v, want %+v", got, want)
	}

	// Nil inputs return nil cleanly.
	if gotNil := EffectiveTargetClusters(nil, nil); gotNil != nil {
		t.Fatalf("expected nil from EffectiveTargetClusters(nil, nil), got %+v", gotNil)
	}

	// ResolveTools keeps local and remote cluster scopes distinct while deduplicating identical remote scopes.
	resolved, err := ResolveTools([]*ToolProfile{tp1, tp2}, ToolsConfig{
		Kubernetes: []K8sToolScope{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Namespaces: []string{"apps"}, Cluster: "ap-south-edge"},
		},
	})
	if err != nil {
		t.Fatalf("ResolveTools failed: %v", err)
	}
	if len(resolved.Kubernetes) != 3 {
		t.Fatalf("expected 3 distinct cluster-scoped K8sToolScopes (local, eu-west-dr, ap-south-edge), got %d: %+v", len(resolved.Kubernetes), resolved.Kubernetes)
	}
	if resolved.Kubernetes[0].Cluster != "" || resolved.Kubernetes[1].Cluster != "eu-west-dr" || resolved.Kubernetes[2].Cluster != "ap-south-edge" {
		t.Fatalf("unexpected scope cluster ordering: %+v", resolved.Kubernetes)
	}
	wantProfileRefs := []ObjectRef{
		{Name: "eu-west-dr"},
		{Name: "us-east-prod", Namespace: "platform"},
		{Name: "eu-west-dr", Namespace: "other"},
	}
	if !slices.Equal(resolved.TargetClusterRefs, wantProfileRefs) {
		t.Fatalf("ResolvedTools.TargetClusterRefs = %+v, want %+v", resolved.TargetClusterRefs, wantProfileRefs)
	}
}
