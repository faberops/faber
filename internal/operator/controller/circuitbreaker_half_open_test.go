package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/store"
)

func TestConsecutiveFailureCircuitResumesWatchRunsAfterCooldown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sc, st := newTestScheme(t), newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	const cooldown = 12 * time.Minute

	auto := watchAutomation("ops", "auto-failures")
	auto.Spec.Parameters = map[string]string{"maxConsecutiveFailures": "1", "circuitOpenCooldown": cooldown.String()}
	pb := watchPlaybook(auto.Namespace)
	lastFailure := now.Add(-time.Minute)
	if err := st.CreateRun(ctx, &store.Run{
		ID: "failed", Namespace: auto.Namespace, Name: "failed", PolicyName: auto.Name,
		Phase: string(faberv1beta1.RunPhaseFailed), StartedAt: lastFailure.Add(-time.Second), FinishedAt: &lastFailure,
	}); err != nil {
		t.Fatal(err)
	}
	blocked := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: auto.Namespace, Name: "blocked", UID: "blocked"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	cl := newFakeClient(t, sc, auto, pb, blocked, makeLLMKeySecret(auto.Namespace, "llm-secret"), makeDefaultLLMConnector(auto.Namespace))
	notifier := &fakeEventNotifier{}
	runRec := &AutomationRunReconciler{Client: cl, Scheme: sc, Store: st, Now: clock, Notifier: notifier}
	autoRec := &AutomationReconciler{Client: cl, Scheme: sc, Store: st, Now: clock}
	reconcileRun := func(run *faberv1beta1.AutomationRun, phase faberv1beta1.RunPhase) {
		t.Helper()
		key := client.ObjectKeyFromObject(run)
		if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile %s: %v", key, err)
		}
		if err := cl.Get(ctx, key, run); err != nil {
			t.Fatal(err)
		}
		if run.Status.Phase != phase {
			t.Fatalf("run %s phase = %s, want %s, error = %s", key, run.Status.Phase, phase, run.Status.Error)
		}
	}

	reconcileRun(blocked, faberv1beta1.RunPhaseSkipped)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionTrue, reasonCircuitOpen)
	reconcileAutomation(ctx, t, autoRec, auto, cooldown-time.Minute)

	metrics := observability.NewMetrics()
	stopWatch, dyn := startPodWatch(ctx, t, cl, metrics, []*faberv1beta1.Automation{auto}, []*faberv1beta1.Playbook{pb})
	t.Cleanup(func() {
		cancel()
		if err := stopWatch(); err != nil {
			t.Errorf("stop watch: %v", err)
		}
	})
	watchRun := func(pod string) *faberv1beta1.AutomationRun {
		t.Helper()
		createPod(ctx, t, dyn, pod)
		var found *faberv1beta1.AutomationRun
		waitFor(t, "watch run for "+pod, func() bool {
			var runs faberv1beta1.AutomationRunList
			if err := cl.List(ctx, &runs, client.InNamespace(auto.Namespace)); err != nil {
				t.Fatal(err)
			}
			for i := range runs.Items {
				if runs.Items[i].Spec.DedupeKey == pod {
					found = &runs.Items[i]
					return true
				}
			}
			return false
		})
		return found
	}

	// An event arriving after the cooldown is still dropped until the controller
	// transitions the condition. Without the timed recheck, all events stop here.
	now = lastFailure.Add(cooldown)
	createPod(ctx, t, dyn, "before-recheck")
	waitFor(t, "watch event dropped while the condition is still open", func() bool {
		return testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(auto.Name, observability.TriggerDropReasonCircuitOpen)) == 1
	})
	if got := countRuns(ctx, t, cl, auto); got != 1 {
		t.Fatalf("runs before recheck = %d, want only the original skipped run", got)
	}
	reconcileAutomation(ctx, t, autoRec, auto, 0)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionFalse, reasonCircuitHalfOpen)

	// Old failures must not block trial admission at the cooldown boundary.
	trial := watchRun("failed-trial")
	now = now.Add(time.Second)
	runRec.LLMClientFactory = staticLLMFactory(&scriptLLMClient{err: errors.New("trial model failed")})
	reconcileRun(trial, faberv1beta1.RunPhaseFailed)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionTrue, reasonCircuitOpen)
	var latest faberv1beta1.Automation
	if err := cl.Get(ctx, client.ObjectKeyFromObject(auto), &latest); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(latest.Status.Conditions, conditionTypeCircuitOpen)
	if !cond.LastTransitionTime.Equal(trial.Status.FinishedAt) {
		t.Fatalf("reopened transition = %s, want trial finish %s", cond.LastTransitionTime, trial.Status.FinishedAt)
	}
	var openAlerts []string
	for _, event := range notifier.Events() {
		if event.Event == notify.EventCircuitOpen {
			openAlerts = append(openAlerts, event.RunName)
		}
	}
	if len(openAlerts) != 2 || openAlerts[0] != blocked.Name || openAlerts[1] != trial.Name {
		t.Fatalf("open alerts = %v, want initial trip and failed trial", openAlerts)
	}
	reconcileAutomation(ctx, t, autoRec, auto, cooldown)
	now = now.Add(cooldown)
	reconcileAutomation(ctx, t, autoRec, auto, 0)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionFalse, reasonCircuitHalfOpen)
	runRec.LLMClientFactory = staticLLMFactory(&scriptLLMClient{})
	reconcileRun(watchRun("successful-trial"), faberv1beta1.RunPhaseSucceeded)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionFalse, reasonCircuitRecovered)
}

func TestRecheckConsecutiveFailureCircuitFallsBackToTransitionTime(t *testing.T) {
	auto := &faberv1beta1.Automation{}
	auto.Spec.Parameters = map[string]string{"circuitOpenCooldown": "15m"}
	openedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	auto.Status.Conditions = []metav1.Condition{{
		Type: conditionTypeCircuitOpen, Status: metav1.ConditionTrue, Reason: reasonCircuitOpen,
		Message: "automation circuit breaker open after 5 consecutive failures", LastTransitionTime: metav1.NewTime(openedAt),
	}}
	if got := recheckConsecutiveFailureCircuit(auto, openedAt.Add(10*time.Minute)); got != 5*time.Minute {
		t.Fatalf("remaining cooldown = %s, want 5m", got)
	}
	if got := recheckConsecutiveFailureCircuit(auto, openedAt.Add(15*time.Minute)); got != 0 {
		t.Fatalf("remaining cooldown = %s, want zero", got)
	}
	if cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen); !isHalfOpenCircuit(cond) {
		t.Fatalf("CircuitOpen condition = %+v, want half-open", cond)
	}
}
