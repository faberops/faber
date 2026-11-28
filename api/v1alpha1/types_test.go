package v1alpha1

import (
	"bytes"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
			GitHub: GitHubConfig{Owner: "janpuc", Repo: "home-ops", AppID: 1, InstallationID: 2},
			Guardrails: RepoGuardrails{
				DenyPaths: []string{"talos/**"},
			},
		},
	}
	copied := orig.DeepCopy()
	copied.Spec.Guardrails.DenyPaths[0] = "changed/**"
	if orig.Spec.Guardrails.DenyPaths[0] != "talos/**" {
		t.Fatalf("DeepCopy mutated original DenyPaths")
	}
}
