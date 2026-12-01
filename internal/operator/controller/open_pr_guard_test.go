package controller

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

func TestOpenPRGuard(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Fix."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-openpr"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
		},
	}

	// Seed an existing run with an open PR for dedupeKey "app-foo".
	fin := now.Add(-10 * time.Minute)
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "open-pr-run",
		Namespace:  ns,
		Name:       "run-prev",
		PolicyName: auto.Name,
		RepoName:   repo.Name,
		DedupeKey:  "app-foo",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		PRNumber:   55,
		PRURL:      "https://github.com/faberops/home-ops/pull/55",
		PRState:    string(faberv1beta1.PullRequestStateOpen),
		StartedAt:  fin.Add(-time.Minute),
		FinishedAt: &fin,
	}); err != nil {
		t.Fatalf("seed open PR run: %v", err)
	}

	dupRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-dup", UID: "uid-dup"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "kubernetes",
			DedupeKey:     "app-foo",
		},
	}

	llmClient := &scriptLLMClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, dupRun)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: dupRun.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if llmClient.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls when open PR already exists, got %d", llmClient.CallCount())
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: dupRun.Name}, &got); err != nil {
		t.Fatalf("get dupRun: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if got.Status.Phase != faberv1beta1.RunPhaseSkipped || cond == nil || cond.Reason != "OpenPRExists" {
		t.Fatalf("expected Skipped/OpenPRExists, got phase=%s cond=%+v", got.Status.Phase, cond)
	}
}
