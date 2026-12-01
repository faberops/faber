package context_test

import (
	"context"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
)

func boolPtr(v bool) *bool { return &v }

func TestAssemblerAutoInjectsLearnedRulesAndBoundsSize(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Context: &faberv1beta1.RepoContextConfig{
				Inline: "Always preserve HelmRelease values comments.",
			},
			Learning: &faberv1beta1.RepositoryLearning{
				Enabled:   boolPtr(true),
				RulesFile: ".faber/custom-rules.md",
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "cert-watch"}},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "faber"},
		Spec:       faberv1beta1.PlaybookSpec{SystemPrompt: "Investigate."},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{TriggerSource: "manual"},
	}

	var requestedFile string
	asm := &gitopscontext.Assembler{
		LearningEnabled: true,
		RulesFetcher: func(_ context.Context, _ *faberv1beta1.Repository, rulesFile string) (string, error) {
			requestedFile = rulesFile
			return "# Faber Learned Rules\n\n- Never edit Flux kustomization patches directly\n", nil
		},
	}

	out, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Automation: auto,
		Playbook:   pb,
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
	repoNoInline := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	outBounded, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository:       repoNoInline,
		Automation:       auto,
		Playbook:         pb,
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
		RulesFetcher: func(context.Context, *faberv1beta1.Repository, string) (string, error) {
			fetchedWhenDisabled = true
			return "- should not be fetched", nil
		},
	}
	if _, err := asmOff.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repoNoInline,
		Automation: auto,
		Playbook:   pb,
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
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "crash-triage", Namespace: "faber"},
	}

	// Spec.Input JSON correlation object.
	runWithInput := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-corr-2", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			TriggerSource: "webhook",
			Input: &apiextensionsv1.JSON{
				Raw: []byte(`{"signature":"dns-timeout","correlation":{"groupId":"grp-456","groupBy":"namespace","absorbedCount":2,"affectedWorkloads":["apps/Pod/a","apps/Pod/b"],"summary":"DNS timeout burst"}}`),
			},
		},
	}
	asm := &gitopscontext.Assembler{}
	out2, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{Automation: auto, Run: runWithInput})
	if err != nil {
		t.Fatalf("Assemble input correlation: %v", err)
	}
	for _, want := range []string{
		"## Correlated Incident Context",
		"shared upstream root cause",
		"GroupID: grp-456",
		"GroupBy: namespace",
		"AbsorbedEvents: 2",
		"apps/Pod/a, apps/Pod/b",
	} {
		if !strings.Contains(out2.UserMessage, want) {
			t.Fatalf("UserMessage missing %q:\n%s", want, out2.UserMessage)
		}
	}
}
