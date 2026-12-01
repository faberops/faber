package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func TestStalePRAutoCleanupOnNoopAndDryRunProtection(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check drift."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-stale"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Overrides:      &faberv1beta1.AutomationOverrides{CloseStalePRs: boolPtr(true)},
		},
	}

	prevFin := now.Add(-time.Hour)
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "prev-open-run",
		Namespace:  ns,
		Name:       "run-prev-open",
		PolicyName: auto.Name,
		RepoName:   repo.Name,
		DedupeKey:  "app-x",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		PRNumber:   88,
		PRURL:      "https://github.com/faberops/home-ops/pull/88",
		PRState:    string(faberv1beta1.PullRequestStateOpen),
		StartedAt:  prevFin.Add(-time.Minute),
		FinishedAt: &prevFin,
	}); err != nil {
		t.Fatalf("seed prev open run: %v", err)
	}

	// DryRun noop does NOT close stale PR.
	dryRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-dry-noop", UID: "uid-dn"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
			DedupeKey:     "app-x",
			DryRun:        true,
		},
	}
	// Real noop closes stale PR #88.
	realNoop := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-real-noop", UID: "uid-rn"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
			DedupeKey:     "app-x",
		},
	}

	fc := &fakeForgeClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, dryRun, realNoop)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: nil}},
		ForgeFactory:    func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"noop","summary":"already healthy"}`}},
		}),
		Now: fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: dryRun.Name}}); err != nil {
		t.Fatalf("reconcile dryRun: %v", err)
	}
	if len(fc.closedPRs) != 0 {
		t.Fatalf("expected dryRun NOT to close stale PR, closed=%v", fc.closedPRs)
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: realNoop.Name}}); err != nil {
		t.Fatalf("reconcile realNoop: %v", err)
	}
	if !slices.Equal(fc.closedPRs, []int{88}) {
		t.Fatalf("expected stale PR #88 closed on noop, got %v", fc.closedPRs)
	}
}

func TestExtractPRFeedbackBranchAndHistoryPaths(t *testing.T) {
	repo := makeTestRepository("ops", "home-ops")
	run := &faberv1beta1.AutomationRun{
		Spec: faberv1beta1.AutomationRunSpec{TriggerSource: faberv1beta1.TriggerSourcePRFeedback},
	}
	if got := extractPRFeedbackBranch(repo, run, []byte(`{"branch":"agent/fix/app-1"}`)); got != "agent/fix/app-1" {
		t.Fatalf("expected agent/fix/app-1, got %q", got)
	}
	if got := extractPRFeedbackBranch(repo, run, []byte(`{"branch":"main"}`)); got != "" {
		t.Fatalf("expected non-agent branch rejected, got %q", got)
	}
	paths := extractHistoryPaths([]byte(`{"targetPath":"kubernetes/apps/a.yaml","paths":["kubernetes/apps/a.yaml","kubernetes/apps/b.yaml"]}`))
	if !slices.Equal(paths, []string{"kubernetes/apps/a.yaml", "kubernetes/apps/b.yaml"}) {
		t.Fatalf("unexpected history paths: %v", paths)
	}
}
