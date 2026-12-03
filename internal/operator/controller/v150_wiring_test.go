package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/store"
)

func TestResolveTier1ConfigAndSuggestedRuleLearningCapture(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-learn"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Diagnose."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-learn"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
		},
	}

	cfg := resolveTier1Config(repo, auto, pb)
	if !cfg.enabled || cfg.templateName != "faber-sandbox" || cfg.templateNamespace != ns {
		t.Fatalf("unexpected resolved tier1 config: %+v", cfg)
	}
	notRequired := false
	pbNoSandbox := pb.DeepCopy()
	pbNoSandbox.Spec.Requires = &faberv1beta1.PlaybookRequirements{
		Validator: &faberv1beta1.PlaybookValidatorRequirement{Required: &notRequired},
	}
	if optOut := resolveTier1Config(repo, auto, pbNoSandbox); optOut.enabled {
		t.Fatalf("expected requires.validator.required=false to disable Tier 1 sandbox, got %+v", optOut)
	}
	repoGeneric := repo.DeepCopy()
	repoGeneric.Spec.Validator.SandboxTemplateRef = &faberv1beta1.ObjectRef{Name: "faber-validator"}
	pbSec := pb.DeepCopy()
	pbSec.Spec.Requires = &faberv1beta1.PlaybookRequirements{
		Validator: &faberv1beta1.PlaybookValidatorRequirement{Variant: "security"},
	}
	if secCfg := resolveTier1Config(repoGeneric, auto, pbSec); secCfg.templateName != "faber-validator-security" {
		t.Fatalf("expected specialized Playbook variant to override generic faber-validator, got %q", secCfg.templateName)
	}
	repoCustom := repo.DeepCopy()
	repoCustom.Spec.Validator.SandboxTemplateRef = &faberv1beta1.ObjectRef{Name: "custom-org-validator"}
	if customCfg := resolveTier1Config(repoCustom, auto, pbSec); customCfg.templateName != "custom-org-validator" {
		t.Fatalf("expected custom Repository templateRef to win over variant, got %q", customCfg.templateName)
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-learn", UID: "uid-learn"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		LearningEnabled: true,
		Assembler: &gitopscontext.Assembler{
			K8sReader:       cl,
			Store:           st,
			LearningEnabled: true,
			RulesFetcher:    func(context.Context, *faberv1beta1.Repository, string) (string, error) { return "", nil },
		},
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: nil}},
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{
				Content: `{"action":"noop","summary":"checked","suggestedRule":"Always keep GPU memory limits untouched"}`,
			}},
		}),
		Now: fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	sigs, err := st.ListLearningSignals(context.Background(), store.LearningSignalFilter{
		RepoNamespace: ns,
		RepoName:      repo.Name,
	})
	if err != nil {
		t.Fatalf("list learning signals: %v", err)
	}
	if len(sigs) != 1 || sigs[0].RuleCandidate != "Always keep GPU memory limits untouched" {
		t.Fatalf("expected 1 suggestedRule learning signal, got %+v", sigs)
	}
}
