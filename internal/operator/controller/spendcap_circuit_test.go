package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

var podGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// TestSpendCapCircuitStopsWatchRunsUntilSpendRecovers trips the global spend
// cap, checks that a Kubernetes watch event creates no run while the breaker
// is open, then lets the spend leave the 24h window and checks that the next
// event creates a run.
func TestSpendCapCircuitStopsWatchRunsUntilSpendRecovers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	if err := st.CreateRun(ctx, &store.Run{
		ID:         "prior-spend",
		Namespace:  ns,
		Name:       "prior-run",
		PolicyName: "auto-watch",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		CostUSD:    1.50,
		StartedAt:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed spend run: %v", err)
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-watch"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Check.",
			Triggers: []faberv1beta1.PlaybookTrigger{{
				Name: "pod-added",
				Kubernetes: &faberv1beta1.KubernetesTrigger{
					APIVersion: "v1",
					Kind:       "Pod",
					Namespaces: []string{"apps"},
					Match:      `event.type == "Added"`,
					Input:      `{"name": event.object.metadata.name}`,
				},
			}},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-watch"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Overrides:   &faberv1beta1.AutomationOverrides{DedupeKey: `input.name`},
		},
	}
	runTripped := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-over-cap", UID: "uid-over-cap"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, runTripped)

	runRec := &AutomationRunReconciler{
		Client:              cl,
		Scheme:              sc,
		Store:               st,
		GlobalMaxCostUSD24h: 1.00,
		LLMClientFactory:    staticLLMFactory(&scriptLLMClient{}),
		Now:                 clock,
	}
	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runTripped.Name}}); err != nil {
		t.Fatalf("reconcile run over cap: %v", err)
	}
	autoRec := &AutomationReconciler{
		Client:              cl,
		Scheme:              sc,
		Store:               st,
		GlobalMaxCostUSD24h: 1.00,
		Now:                 clock,
	}
	reconcileAutomation(ctx, t, autoRec, auto, spendCapRecheckInterval)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionTrue, reasonGlobalCostCapExceeded)

	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podGVR: "PodList"})
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	metrics := observability.NewMetrics()
	watch, err := trigger.NewK8sWatchManager(trigger.K8sWatchManagerConfig{
		K8sClient:     cl,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
		Metrics:       metrics,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := watch.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- watch.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !watch.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}

	createPod(ctx, t, dynClient, "pod-while-open")
	waitFor(t, "circuit_open drop", func() bool {
		return testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			auto.Name, observability.TriggerDropReasonCircuitOpen)) == 1
	})
	if got := countRuns(ctx, t, cl, ns); got != 1 {
		t.Fatalf("runs while breaker open = %d, want only the run that tripped it", got)
	}

	now = now.Add(25 * time.Hour)
	reconcileAutomation(ctx, t, autoRec, auto, 0)
	assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionFalse, reasonSpendCapRecovered)

	createPod(ctx, t, dynClient, "pod-after-close")
	waitFor(t, "run after close", func() bool { return countRuns(ctx, t, cl, ns) == 2 })

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func reconcileAutomation(ctx context.Context, t *testing.T, rec *AutomationReconciler, auto *faberv1beta1.Automation, wantRequeue time.Duration) {
	t.Helper()
	res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}})
	if err != nil {
		t.Fatalf("reconcile automation: %v", err)
	}
	if res.RequeueAfter != wantRequeue {
		t.Fatalf("RequeueAfter = %s, want %s", res.RequeueAfter, wantRequeue)
	}
}

func assertCircuitCondition(ctx context.Context, t *testing.T, cl client.Client, auto *faberv1beta1.Automation, status metav1.ConditionStatus, reason string) {
	t.Helper()
	var got faberv1beta1.Automation
	if err := cl.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}, &got); err != nil {
		t.Fatalf("get automation: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeCircuitOpen)
	if cond == nil || cond.Status != status || cond.Reason != reason {
		t.Fatalf("CircuitOpen condition = %+v, want status %s reason %s", cond, status, reason)
	}
}

func createPod(ctx context.Context, t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) {
	t.Helper()
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": name, "namespace": "apps", "uid": "uid-" + name},
	}}
	if _, err := dyn.Resource(podGVR).Namespace("apps").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod %s: %v", name, err)
	}
}

func countRuns(ctx context.Context, t *testing.T, cl client.Client, ns string) int {
	t.Helper()
	var list faberv1beta1.AutomationRunList
	if err := cl.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	return len(list.Items)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
