package v1alpha1

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/ext"
	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	sigsyaml "sigs.k8s.io/yaml"
)

func TestAddToScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme failed: %v", err)
	}

	for _, kind := range []string{"GitOpsRepository", "MaintenancePolicy", "RemediationRun"} {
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

	repoCRD := loadCRD("faber.janpuc.com_gitopsrepositories.yaml")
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

	policyCRD := loadCRD("faber.janpuc.com_maintenancepolicies.yaml")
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

	// DiffPolicy bounds checks.
	if !evalRules(policyRules, map[string]any{
		"diffPolicy": map[string]any{"maxChangedFiles": int64(1000), "maxChangedLines": int64(50000)},
	}) {
		t.Errorf("expected boundary diffPolicy (1000/50000) to pass CEL validation")
	}
	if evalRules(policyRules, map[string]any{
		"diffPolicy": map[string]any{"maxChangedFiles": int64(1001), "maxChangedLines": int64(500)},
	}) {
		t.Errorf("expected diffPolicy.maxChangedFiles=1001 to fail CEL validation")
	}
	if evalRules(policyRules, map[string]any{
		"diffPolicy": map[string]any{"maxChangedFiles": int64(10), "maxChangedLines": int64(50001)},
	}) {
		t.Errorf("expected diffPolicy.maxChangedLines=50001 to fail CEL validation")
	}
}

func TestCRDServerAdmissionAndCELCostBudget(t *testing.T) {
	crdFiles := []string{
		"faber.janpuc.com_gitopsrepositories.yaml",
		"faber.janpuc.com_maintenancepolicies.yaml",
		"faber.janpuc.com_remediationruns.yaml",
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
