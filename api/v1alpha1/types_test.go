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
		if len(internalCRD.Spec.Versions) > 0 && internalCRD.Spec.Versions[0].Schema != nil {
			schemaProps = internalCRD.Spec.Versions[0].Schema.OpenAPIV3Schema
		} else if internalCRD.Spec.Validation != nil {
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
	if len(validators) != 8 {
		t.Fatalf("expected 8 compiled CRD validators, got %d", len(validators))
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
