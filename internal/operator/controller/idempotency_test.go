package controller

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/store"
)

func TestAutomationRunStaleCacheDoesNotDoubleExecute(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	runID := "already-done-run"
	fin := now.Add(-time.Minute)
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         runID,
		Namespace:  ns,
		Name:       "run-stale",
		PolicyName: "auto-idem",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		OutputJSON: `{"action":"noop"}`,
		StartedAt:  fin.Add(-time.Second),
		FinishedAt: &fin,
	}); err != nil {
		t.Fatalf("seed terminal store run: %v", err)
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-idem"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-idem"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	// CR status still empty (stale cache), but store already has terminal Succeeded record.
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   ns,
			Name:        "run-stale",
			UID:         "uid-stale",
			Annotations: map[string]string{faberv1beta1.AnnotationRunID: runID},
		},
		Spec: faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	llmClient := &scriptLLMClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if llmClient.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls when store run is already terminal, got %d", llmClient.CallCount())
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected CR phase synced to Succeeded, got %s", got.Status.Phase)
	}
}

func TestMaxConcurrentSlotSerializationAndCrossNamespaceSandboxIsolation(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-conc"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Check.",
			Limits: &faberv1beta1.RunLimits{MaxConcurrent: 1},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-conc"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	r1 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-c1", UID: "uid-c1"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}
	r2 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-c2", UID: "uid-c2"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	gate := make(chan struct{})
	inFlight := make(chan struct{}, 1)
	var active atomic.Int32
	var maxSeen atomic.Int32
	llmClient := &scriptLLMClient{
		onCall: func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			cur := active.Add(1)
			defer active.Add(-1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case inFlight <- struct{}{}:
			default:
			}
			<-gate
			return &llm.Response{Content: `{"action":"noop"}`}, nil
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), pb, auto, r1, r2)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, rErr := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: r1.Name}}); rErr != nil {
			t.Errorf("reconcile r1: %v", rErr)
		}
	}()

	<-inFlight
	// Second run must be deferred to Pending with RequeueAfter while r1 holds the slot.
	res2, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: r2.Name}})
	if err != nil {
		t.Fatalf("reconcile r2: %v", err)
	}
	if res2.RequeueAfter <= 0 {
		t.Fatalf("expected r2 requeued while concurrency slot busy")
	}
	close(gate)
	wg.Wait()
	if maxSeen.Load() != 1 {
		t.Fatalf("expected maxConcurrent=1 enforced, maxSeen=%d", maxSeen.Load())
	}

	// Cross-namespace SandboxTemplateRef denied by RepositoryReconciler when AllowCrossNamespaceRefs=false.
	crossRepo := makeTestRepository(ns, "cross-repo")
	crossRepo.Spec.Validator.SandboxTemplateRef.Namespace = "other-ns"
	if err := cl.Create(context.Background(), crossRepo); err != nil {
		t.Fatalf("create crossRepo: %v", err)
	}
	repoRec := &RepositoryReconciler{Client: cl, Scheme: sc, AllowCrossNamespaceRefs: false, Now: fixedClock(now)}
	if _, err := repoRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: crossRepo.Name}}); err != nil {
		t.Fatalf("reconcile crossRepo: %v", err)
	}
	var gotCross faberv1beta1.Repository
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: crossRepo.Name}, &gotCross); err != nil {
		t.Fatalf("get crossRepo: %v", err)
	}
	cond := meta.FindStatusCondition(gotCross.Status.Conditions, conditionTypeReady)
	if gotCross.Status.Ready || cond == nil || cond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected CrossNamespaceRefDenied, got ready=%v cond=%+v", gotCross.Status.Ready, cond)
	}
}
