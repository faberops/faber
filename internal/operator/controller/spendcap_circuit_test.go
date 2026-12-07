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

// TestSpendCapCircuitStopsWatchRunsUntilSpendRecovers trips a spend cap with
// a run in the ops namespace, checks that a Kubernetes watch event creates no
// run for any Automation the cap blocks while other Automations still get one,
// then lets the spend leave the 24h window and checks that the next event
// creates a run for every Automation.
func TestSpendCapCircuitStopsWatchRunsUntilSpendRecovers(t *testing.T) {
	cases := []struct {
		name      string
		globalCap float64
		nsCap     float64
		reason    string
		blocked   map[string]bool
	}{
		{
			name:      "global cap blocks every namespace",
			globalCap: 1.00,
			reason:    reasonGlobalCostCapExceeded,
			blocked:   map[string]bool{"ops": true, "team": true},
		},
		{
			name:    "namespace cap blocks only its namespace",
			nsCap:   1.00,
			reason:  reasonNamespaceCostCapExceeded,
			blocked: map[string]bool{"ops": true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			sc := newTestScheme(t)
			st := newTestStore(t)
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }

			if err := st.CreateRun(ctx, &store.Run{
				ID:         "prior-spend",
				Namespace:  "ops",
				Name:       "prior-run",
				PolicyName: "auto-ops",
				Phase:      string(faberv1beta1.RunPhaseSucceeded),
				CostUSD:    1.50,
				StartedAt:  now.Add(-time.Hour),
			}); err != nil {
				t.Fatalf("seed spend run: %v", err)
			}

			autos := []*faberv1beta1.Automation{
				watchAutomation("ops", "auto-ops"),
				watchAutomation("ops", "auto-ops-peer"),
				watchAutomation("team", "auto-team"),
			}
			pbs := []*faberv1beta1.Playbook{watchPlaybook("ops"), watchPlaybook("team")}
			runTripped := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "run-over-cap", UID: "uid-over-cap"},
				Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "auto-ops"}, TriggerSource: "cron"},
			}
			objs := []client.Object{makeLLMKeySecret("ops", "llm-secret"), makeDefaultLLMConnector("ops"), runTripped}
			for _, pb := range pbs {
				objs = append(objs, pb)
			}
			for _, auto := range autos {
				objs = append(objs, auto)
			}
			cl := newFakeClient(t, sc, objs...)

			runRec := &AutomationRunReconciler{
				Client:                 cl,
				Scheme:                 sc,
				Store:                  st,
				GlobalMaxCostUSD24h:    tc.globalCap,
				NamespaceMaxCostUSD24h: tc.nsCap,
				LLMClientFactory:       staticLLMFactory(&scriptLLMClient{}),
				Now:                    clock,
			}
			if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ops", Name: runTripped.Name}}); err != nil {
				t.Fatalf("reconcile run over cap: %v", err)
			}
			autoRec := &AutomationReconciler{
				Client:                 cl,
				Scheme:                 sc,
				Store:                  st,
				GlobalMaxCostUSD24h:    tc.globalCap,
				NamespaceMaxCostUSD24h: tc.nsCap,
				Now:                    clock,
			}
			for _, auto := range autos {
				if tc.blocked[auto.Namespace] {
					reconcileAutomation(ctx, t, autoRec, auto, spendCapRecheckInterval)
					assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionTrue, tc.reason)
				} else {
					reconcileAutomation(ctx, t, autoRec, auto, 0)
					assertNoCircuitCondition(ctx, t, cl, auto)
				}
			}

			metrics := observability.NewMetrics()
			watch, dynClient := startPodWatch(ctx, t, cl, metrics, autos, pbs)

			createPod(ctx, t, dynClient, "pod-while-open")
			for _, auto := range autos {
				if tc.blocked[auto.Namespace] {
					waitFor(t, "circuit_open drop for "+auto.Name, func() bool {
						return testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
							auto.Name, observability.TriggerDropReasonCircuitOpen)) == 1
					})
				} else {
					waitFor(t, "run for "+auto.Name, func() bool { return countRuns(ctx, t, cl, auto) == 1 })
				}
			}
			for _, auto := range autos {
				want := 0
				if auto.Name == "auto-ops" || !tc.blocked[auto.Namespace] {
					want = 1
				}
				if got := countRuns(ctx, t, cl, auto); got != want {
					t.Fatalf("runs for %s while breaker open = %d, want %d", auto.Name, got, want)
				}
			}

			now = now.Add(25 * time.Hour)
			for _, auto := range autos {
				reconcileAutomation(ctx, t, autoRec, auto, 0)
				if tc.blocked[auto.Namespace] {
					assertCircuitCondition(ctx, t, cl, auto, metav1.ConditionFalse, reasonSpendCapRecovered)
				}
			}

			before := map[string]int{}
			for _, auto := range autos {
				before[auto.Name] = countRuns(ctx, t, cl, auto)
			}
			createPod(ctx, t, dynClient, "pod-after-close")
			for _, auto := range autos {
				waitFor(t, "run after close for "+auto.Name, func() bool {
					return countRuns(ctx, t, cl, auto) == before[auto.Name]+1
				})
			}

			cancel()
			if err := watch(); err != nil {
				t.Fatalf("Start returned error: %v", err)
			}
		})
	}
}

// TestSpendCapRecheckKeepsCircuitOpenWhileAnyCapHolds checks that the breaker
// a global cap opened stays open, now naming the namespace cap, when only the
// namespace cap still blocks the Automation.
func TestSpendCapRecheckKeepsCircuitOpenWhileAnyCapHolds(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "prior-spend",
		Namespace:  "ops",
		Name:       "prior-run",
		PolicyName: "auto-ops",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		CostUSD:    1.50,
		StartedAt:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed spend run: %v", err)
	}
	auto := watchAutomation("ops", "auto-ops")
	meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
		Type:   conditionTypeCircuitOpen,
		Status: metav1.ConditionTrue,
		Reason: reasonGlobalCostCapExceeded,
	})
	rec := &AutomationReconciler{Store: st, GlobalMaxCostUSD24h: 10, NamespaceMaxCostUSD24h: 1}

	if got := rec.recheckSpendCapCircuit(ctx, auto, 0, now); got != spendCapRecheckInterval {
		t.Fatalf("recheck = %s, want %s", got, spendCapRecheckInterval)
	}
	cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	if cond.Status != metav1.ConditionTrue || cond.Reason != reasonNamespaceCostCapExceeded {
		t.Fatalf("CircuitOpen condition = %+v, want True %s", cond, reasonNamespaceCostCapExceeded)
	}
}

func watchPlaybook(ns string) *faberv1beta1.Playbook {
	return &faberv1beta1.Playbook{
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
}

func watchAutomation(ns, name string) *faberv1beta1.Automation {
	return &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "pb-watch"},
			Overrides:   &faberv1beta1.AutomationOverrides{DedupeKey: `input.name`},
		},
	}
}

// startPodWatch syncs the Pod triggers of autos and starts the watch manager.
// The returned function waits for the manager to stop after ctx is cancelled.
func startPodWatch(
	ctx context.Context,
	t *testing.T,
	cl client.Client,
	metrics *observability.Metrics,
	autos []*faberv1beta1.Automation,
	pbs []*faberv1beta1.Playbook,
) (func() error, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podGVR: "PodList"})
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	watch, err := trigger.NewK8sWatchManager(trigger.K8sWatchManagerConfig{
		K8sClient:     cl,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
		Metrics:       metrics,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	for _, auto := range autos {
		for _, pb := range pbs {
			if pb.Namespace == auto.Namespace {
				if err := watch.SyncAutomation(ctx, auto, pb); err != nil {
					t.Fatalf("SyncAutomation %s: %v", auto.Name, err)
				}
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- watch.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !watch.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}
	return func() error { return <-done }, dynClient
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

func assertNoCircuitCondition(ctx context.Context, t *testing.T, cl client.Client, auto *faberv1beta1.Automation) {
	t.Helper()
	var got faberv1beta1.Automation
	if err := cl.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}, &got); err != nil {
		t.Fatalf("get automation: %v", err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeCircuitOpen); cond != nil {
		t.Fatalf("%s CircuitOpen condition = %+v, want none", auto.Name, cond)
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

func countRuns(ctx context.Context, t *testing.T, cl client.Client, auto *faberv1beta1.Automation) int {
	t.Helper()
	var list faberv1beta1.AutomationRunList
	if err := cl.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	n := 0
	for i := range list.Items {
		if list.Items[i].Spec.AutomationRef.Name == auto.Name {
			n++
		}
	}
	return n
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
