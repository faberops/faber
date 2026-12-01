package context_test

import (
	"context"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
)

func boolPtr(v bool) *bool { return &v }

func TestAssemblerAutoInjectsLearnedRulesAndBoundsSize(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Context: &faberv1alpha1.RepoContextConfig{
				Inline: "Always preserve HelmRelease values comments.",
			},
			Learning: &faberv1alpha1.LearningConfig{
				Enabled:   boolPtr(true),
				RulesFile: ".faber/custom-rules.md",
			},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "faber"},
		Spec:       faberv1alpha1.MaintenancePolicySpec{SystemPrompt: "Investigate."},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{TriggerSource: "manual"},
	}

	var requestedFile string
	asm := &gitopscontext.Assembler{
		LearningEnabled: true,
		RulesFetcher: func(_ context.Context, _ *faberv1alpha1.GitOpsRepository, rulesFile string) (string, error) {
			requestedFile = rulesFile
			return "# Faber Learned Rules\n\n- Never edit Flux kustomization patches directly\n", nil
		},
	}

	out, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Policy:     policy,
		Run:        run,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if requestedFile != ".faber/custom-rules.md" {
		t.Fatalf("requestedFile = %q, want .faber/custom-rules.md", requestedFile)
	}
	if !strings.Contains(out.RepoStandards, "Always preserve HelmRelease values comments.") {
		t.Fatalf("missing inline standards: %q", out.RepoStandards)
	}
	if !strings.Contains(out.RepoStandards, "Never edit Flux kustomization patches directly") {
		t.Fatalf("missing learned rules in Layer 1 RepoStandards: %q", out.RepoStandards)
	}

	// Oversized learned rules file is bounded to <= MaxLearnedRulesBytes (2048).
	var big strings.Builder
	big.WriteString("# Faber Learned Rules\n\n")
	for i := 0; i < 120; i++ {
		big.WriteString("- Keep pinned image digests immutable across all cluster manifests\n")
	}
	repoNoInline := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	outBounded, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository:       repoNoInline,
		Policy:           policy,
		Run:              run,
		RepoRulesContent: big.String(),
	})
	if err != nil {
		t.Fatalf("Assemble bounded: %v", err)
	}
	if len(outBounded.RepoStandards) > gitopscontext.MaxLearnedRulesBytes {
		t.Fatalf("RepoStandards len = %d, want <= %d", len(outBounded.RepoStandards), gitopscontext.MaxLearnedRulesBytes)
	}
	if len(outBounded.RepoStandards) == 0 {
		t.Fatal("expected non-empty bounded RepoStandards")
	}

	// Disabled learning skips RulesFetcher.
	fetchedWhenDisabled := false
	asmOff := &gitopscontext.Assembler{
		LearningEnabled: false,
		RulesFetcher: func(context.Context, *faberv1alpha1.GitOpsRepository, string) (string, error) {
			fetchedWhenDisabled = true
			return "- should not be fetched", nil
		},
	}
	if _, err := asmOff.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repoNoInline,
		Policy:     policy,
		Run:        run,
	}); err != nil {
		t.Fatalf("Assemble disabled: %v", err)
	}
	if fetchedWhenDisabled {
		t.Fatal("expected RulesFetcher not to be invoked when LearningEnabled=false")
	}
}

func TestAssemblerInjectsCorrelationContextIntoPrompt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "crash-triage", Namespace: "faber"},
	}

	// Case 1: Status.Correlation populated.
	runWithStatus := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-corr-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{TriggerSource: "kubernetes"},
		Status: faberv1alpha1.RemediationRunStatus{
			Correlation: &faberv1alpha1.CorrelationStatus{
				GroupID:           "grp-123",
				GroupBy:           "signature",
				AbsorbedCount:     4,
				AffectedWorkloads: []string{"prod/Pod/api-1", "prod/Pod/web-2"},
				Summary:           "5 workloads hit db-connection-refused",
			},
		},
	}

	asm := &gitopscontext.Assembler{}
	out, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{Policy: policy, Run: runWithStatus})
	if err != nil {
		t.Fatalf("Assemble status correlation: %v", err)
	}
	for _, want := range []string{
		"## Correlated Incident Context",
		"shared upstream root cause",
		"GroupID: grp-123",
		"GroupBy: signature",
		"AbsorbedEvents: 4",
		"prod/Pod/api-1, prod/Pod/web-2",
	} {
		if !strings.Contains(out.UserMessage, want) {
			t.Fatalf("UserMessage missing %q:\n%s", want, out.UserMessage)
		}
	}

	// Case 2: Fallback from Spec.Input JSON correlation object when Status.Correlation is nil.
	runWithInput := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-corr-2", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			TriggerSource: "webhook",
			Input: &apiextensionsv1.JSON{
				Raw: []byte(`{"signature":"dns-timeout","correlation":{"groupId":"grp-456","groupBy":"namespace","absorbedCount":2,"affectedWorkloads":["apps/Pod/a","apps/Pod/b"],"summary":"DNS timeout burst"}}`),
			},
		},
	}
	out2, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{Policy: policy, Run: runWithInput})
	if err != nil {
		t.Fatalf("Assemble input correlation: %v", err)
	}
	if !strings.Contains(out2.UserMessage, "GroupID: grp-456") || !strings.Contains(out2.UserMessage, "AbsorbedEvents: 2") {
		t.Fatalf("expected correlation block from Spec.Input:\n%s", out2.UserMessage)
	}
}
