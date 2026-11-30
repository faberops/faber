package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestOpenPRGuard(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

	seedPriorPR := func(t *testing.T, st *store.SQLiteStore, prState string) {
		t.Helper()
		finished := now.Add(-5 * time.Minute)
		if err := st.CreateRun(ctx, &store.Run{
			ID:            "prior-open-pr-run",
			Namespace:     "faber",
			Name:          "flux-failure-fixer-prior",
			PolicyName:    "flux-failure-fixer",
			RepoName:      "home-ops",
			DedupeKey:     "Kustomization/faber/faber-drill-2",
			TriggerSource: "kubernetes",
			Phase:         string(faberv1alpha1.RunPhaseSucceeded),
			Tier:          1,
			PRNumber:      1999,
			PRURL:         "https://github.com/janpuc/home-ops/pull/1999",
			PRBranch:      "agent/flux-failure-fixer/kustomization-faber-faber-drill-2",
			PRState:       prState,
			PRVerified:    true,
			StartedAt:     now.Add(-6 * time.Minute),
			FinishedAt:    &finished,
		}); err != nil {
			t.Fatalf("seed prior run: %v", err)
		}
	}

	makePolicy := func(closeStalePRs bool) *faberv1alpha1.MaintenancePolicy {
		p := newPostSettleTestPolicy()
		p.Spec.Policy.SettleWindow = nil
		p.Spec.Policy.Cooldown = &metav1.Duration{Duration: time.Hour}
		p.Spec.Policy.MaxRunsPerKey = 3
		p.Spec.Policy.CloseStalePRs = closeStalePRs
		return p
	}

	makeRun := func(name, triggerSource string, dryRun bool) *faberv1alpha1.RemediationRun {
		return &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "faber",
				CreationTimestamp: metav1.NewTime(now),
			},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-failure-fixer"},
				TriggerSource: triggerSource,
				DedupeKey:     "Kustomization/faber/faber-drill-2",
				DryRun:        dryRun,
			},
		}
	}

	t.Run("skips automatic watch trigger when open PR already exists", func(t *testing.T) {
		policy := makePolicy(false)
		run := makeRun("run-watch-dup", "kubernetes", false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateOpen))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`}}
		metrics := observability.NewMetrics()
		rec := &RemediationRunReconciler{
			Client:  k8sClient,
			Scheme:  k8sClient.Scheme(),
			Store:   st,
			Metrics: metrics,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}

		var got faberv1alpha1.RemediationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &got); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if got.Status.Phase != faberv1alpha1.RunPhaseSkipped {
			t.Fatalf("phase = %q, want Skipped", got.Status.Phase)
		}
		if len(got.Status.Conditions) == 0 || got.Status.Conditions[0].Reason != "OpenPRExists" || !strings.Contains(got.Status.Conditions[0].Message, "#1999") {
			t.Fatalf("conditions = %+v, want Reason=OpenPRExists referencing #1999", got.Status.Conditions)
		}
		stored, err := st.GetRunByNamespacedName(ctx, "faber", run.Name)
		if err != nil {
			t.Fatalf("GetRunByNamespacedName: %v", err)
		}
		if stored.Phase != string(faberv1alpha1.RunPhaseSkipped) || !strings.Contains(stored.Error, "#1999") {
			t.Fatalf("stored run = %+v, want Skipped with #1999 message", stored)
		}
		if llmStub.calls != 0 {
			t.Fatalf("llm calls = %d, want 0", llmStub.calls)
		}
		if gotDropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(policy.Name, observability.TriggerDropReasonOpenPRExists)); gotDropped != 1 {
			t.Fatalf("faber_triggers_dropped_total{open_pr_exists} = %v, want 1", gotDropped)
		}
	})

	t.Run("allows pr_feedback trigger when open PR exists", func(t *testing.T) {
		policy := makePolicy(false)
		run := makeRun("run-pr-feedback", faberv1alpha1.TriggerSourcePRFeedback, false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateOpen))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"addressed feedback"}`}}
		rec := &RemediationRunReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Store:  st,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if llmStub.calls == 0 {
			t.Fatalf("expected pr_feedback trigger to execute LLM, got 0 calls")
		}
	})

	t.Run("allows interactive gui trigger when open PR exists", func(t *testing.T) {
		policy := makePolicy(false)
		run := makeRun("run-gui-manual", "gui", false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateOpen))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"manual check"}`}}
		rec := &RemediationRunReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Store:  st,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if llmStub.calls == 0 {
			t.Fatalf("expected gui trigger to execute LLM, got 0 calls")
		}
	})

	t.Run("skips automatic webhook trigger when open PR already exists", func(t *testing.T) {
		policy := makePolicy(false)
		run := makeRun("run-webhook-dup", "webhook", false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateOpen))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`}}
		rec := &RemediationRunReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Store:  st,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if llmStub.calls != 0 {
			t.Fatalf("expected webhook re-trigger to skip when open PR exists, got %d llm calls", llmStub.calls)
		}
	})

	t.Run("allows scheduled cron sweep to update an existing open PR", func(t *testing.T) {
		policy := makePolicy(false)
		run := makeRun("run-cron-refresh", "cron", false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateOpen))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"weekly refresh"}`}}
		rec := &RemediationRunReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Store:  st,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if llmStub.calls == 0 {
			t.Fatalf("expected scheduled cron sweep to run, got 0 calls")
		}
	})

	t.Run("allows automatic trigger when closeStalePRs is enabled", func(t *testing.T) {
		policy := makePolicy(true)
		run := makeRun("run-close-stale", "kubernetes", false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateOpen))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"no longer broken"}`}}
		rec := &RemediationRunReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Store:  st,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if llmStub.calls == 0 {
			t.Fatalf("expected closeStalePRs policy to run so it can close stale PRs, got 0 calls")
		}
	})

	t.Run("allows automatic trigger once prior PR is merged", func(t *testing.T) {
		policy := makePolicy(false)
		run := makeRun("run-after-merge", "kubernetes", false)
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		seedPriorPR(t, st, string(faberv1alpha1.PullRequestStateMerged))
		k8sClient := builder.Build()

		llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"checked after merge"}`}}
		rec := &RemediationRunReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Store:  st,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if llmStub.calls == 0 {
			t.Fatalf("expected automatic trigger to run after prior PR merged, got 0 calls")
		}
	})
}
