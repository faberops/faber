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
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestGlobalAndNamespaceSpendCapCircuitBreakers(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Seed $1.50 spend in namespace "ops".
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "prior-spend",
		Namespace:  ns,
		Name:       "prior-run",
		PolicyName: "auto-cost",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		CostUSD:    1.50,
		StartedAt:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed spend run: %v", err)
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-cost"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-cost"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	runGlobal := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-global-cap", UID: "uid-gcap"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	runNS := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-ns-cap", UID: "uid-nscap"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}

	llmClient := &scriptLLMClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, runGlobal, runNS)

	// Global spend cap ($1.00 < $1.50 spent) skips run without LLM call.
	recGlobal := &AutomationRunReconciler{
		Client:              cl,
		Scheme:              sc,
		Store:               st,
		GlobalMaxCostUSD24h: 1.00,
		LLMClientFactory:    staticLLMFactory(llmClient),
		Now:                 fixedClock(now),
	}
	if _, err := recGlobal.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runGlobal.Name}}); err != nil {
		t.Fatalf("reconcile global cap: %v", err)
	}
	var gotG faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runGlobal.Name}, &gotG); err != nil {
		t.Fatalf("get runGlobal: %v", err)
	}
	condG := meta.FindStatusCondition(gotG.Status.Conditions, conditionTypeReady)
	if gotG.Status.Phase != faberv1beta1.RunPhaseSkipped || condG == nil || condG.Reason != reasonCircuitOpen {
		t.Fatalf("expected Skipped/CircuitOpen for global cap, got phase=%s cond=%+v", gotG.Status.Phase, condG)
	}

	// Namespace spend cap ($1.00 < $1.50 spent in ops) skips with NamespaceCostCapExceeded.
	recNS := &AutomationRunReconciler{
		Client:                 cl,
		Scheme:                 sc,
		Store:                  st,
		NamespaceMaxCostUSD24h: 1.00,
		LLMClientFactory:       staticLLMFactory(llmClient),
		Now:                    fixedClock(now),
	}
	if _, err := recNS.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runNS.Name}}); err != nil {
		t.Fatalf("reconcile ns cap: %v", err)
	}
	var gotNS faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runNS.Name}, &gotNS); err != nil {
		t.Fatalf("get runNS: %v", err)
	}
	condNS := meta.FindStatusCondition(gotNS.Status.Conditions, conditionTypeReady)
	if gotNS.Status.Phase != faberv1beta1.RunPhaseSkipped || condNS == nil || condNS.Reason != reasonNamespaceCostCapExceeded {
		t.Fatalf("expected Skipped/NamespaceCostCapExceeded, got phase=%s cond=%+v", gotNS.Status.Phase, condNS)
	}
	if llmClient.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls when circuit breakers trip, got %d", llmClient.CallCount())
	}
}

func TestPerAutomationConsecutiveFailureCircuitBreakerAndRecovery(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Seed 2 consecutive failed runs 5 minutes ago.
	for i := range 2 {
		fin := now.Add(-time.Duration(6-i) * time.Minute)
		if err := st.CreateRun(context.Background(), &store.Run{
			ID:         "fail-" + string(rune('a'+i)),
			Namespace:  ns,
			Name:       "fail-run-" + string(rune('a'+i)),
			PolicyName: "auto-cb",
			Phase:      string(faberv1beta1.RunPhaseFailed),
			StartedAt:  fin.Add(-time.Second),
			FinishedAt: &fin,
		}); err != nil {
			t.Fatalf("seed fail run: %v", err)
		}
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-cb"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-cb"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Parameters: map[string]string{
				"maxConsecutiveFailures": "2",
				"circuitOpenCooldown":    "30m",
			},
		},
	}
	runBlocked := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-cb-blocked", UID: "uid-cb-blocked"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	runRecover := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-cb-recover", UID: "uid-cb-recover"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, runBlocked, runRecover)
	currentNow := now
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{}),
		Now:              func() time.Time { return currentNow },
	}

	// During cooldown -> skipped and CircuitOpen set on Automation.
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runBlocked.Name}}); err != nil {
		t.Fatalf("reconcile blocked: %v", err)
	}
	var gotAuto faberv1beta1.Automation
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get auto: %v", err)
	}
	if !isAutomationCircuitConditionOpen(&gotAuto) {
		t.Fatalf("expected CircuitOpen=True on Automation")
	}

	// After cooldown elapses -> succeeds and closes CircuitOpen condition.
	currentNow = now.Add(35 * time.Minute)
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runRecover.Name}}); err != nil {
		t.Fatalf("reconcile recover: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get auto recovered: %v", err)
	}
	if isAutomationCircuitConditionOpen(&gotAuto) {
		t.Fatalf("expected CircuitOpen closed after successful run")
	}
}

func TestPerAutomationCircuitBreakerManualResetUnblocksDuringCooldown(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	for i := range 2 {
		fin := now.Add(-time.Duration(6-i) * time.Minute)
		if err := st.CreateRun(context.Background(), &store.Run{
			ID:         "reset-fail-" + string(rune('a'+i)),
			Namespace:  ns,
			Name:       "reset-fail-run-" + string(rune('a'+i)),
			PolicyName: "auto-cb-reset",
			Phase:      string(faberv1beta1.RunPhaseFailed),
			StartedAt:  fin.Add(-time.Second),
			FinishedAt: &fin,
		}); err != nil {
			t.Fatalf("seed fail run: %v", err)
		}
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-cb-reset"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-cb-reset"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Parameters: map[string]string{
				"maxConsecutiveFailures": "2",
				"circuitOpenCooldown":    "30m",
			},
		},
	}
	runBlocked := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-cb-reset-blocked", UID: "uid-cb-reset-blocked"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	runAfterReset := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-cb-reset-ok", UID: "uid-cb-reset-ok"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, runBlocked, runAfterReset)
	currentNow := now
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{}),
		Now:              func() time.Time { return currentNow },
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runBlocked.Name}}); err != nil {
		t.Fatalf("reconcile blocked: %v", err)
	}
	var gotAuto faberv1beta1.Automation
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get auto: %v", err)
	}
	if !isAutomationCircuitConditionOpen(&gotAuto) {
		t.Fatalf("expected CircuitOpen=True before manual reset")
	}

	// Simulate manual reset at now + 1m (well inside the 30m cooldown).
	resetAt := now.Add(time.Minute)
	meta.SetStatusCondition(&gotAuto.Status.Conditions, metav1.Condition{
		Type:               conditionTypeCircuitOpen,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: gotAuto.Generation,
		Reason:             reasonCircuitManualReset,
		Message:            "automation circuit breaker reset by operator",
		LastTransitionTime: metav1.NewTime(resetAt),
	})
	if err := cl.Status().Update(context.Background(), &gotAuto); err != nil {
		t.Fatalf("status update manual reset: %v", err)
	}

	// Triggering a run 1 minute after reset (still inside original 30m cooldown) must succeed.
	currentNow = now.Add(2 * time.Minute)
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runAfterReset.Name}}); err != nil {
		t.Fatalf("reconcile after reset: %v", err)
	}
	var gotRun faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runAfterReset.Name}, &gotRun); err != nil {
		t.Fatalf("get runAfterReset: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected run after manual reset to succeed, got phase=%s err=%q", gotRun.Status.Phase, gotRun.Status.Error)
	}
}

func TestStoreRetentionRunnerPrunesCompactsAndLogs(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	oldFin := now.Add(-100 * 24 * time.Hour)
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "old-run",
		Namespace:  "ops",
		Name:       "old-run",
		PolicyName: "auto-a",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		StartedAt:  oldFin.Add(-time.Minute),
		FinishedAt: &oldFin,
	}); err != nil {
		t.Fatalf("seed old run: %v", err)
	}

	runner, err := NewStoreRetentionRunner(StoreRetentionRunnerConfig{
		Store:         st,
		Metrics:       observability.NewMetrics(),
		RetentionDays: 90,
		Now:           fixedClock(now),
	})
	if err != nil {
		t.Fatalf("new retention runner: %v", err)
	}
	stats, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("retention run once: %v", err)
	}
	if stats.RunsDeleted != 1 {
		t.Fatalf("expected 1 expired run deleted, got %+v", stats)
	}
}
