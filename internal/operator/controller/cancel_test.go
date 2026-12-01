package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
)

func TestCancelRegistryThreadSafeAndPreCancelRace(t *testing.T) {
	reg := NewCancelRegistry()

	// Pre-cancel before Register invokes cancelFn immediately.
	if active := reg.Cancel("run-pre"); active {
		t.Fatalf("expected false when cancelling before register")
	}
	if !reg.IsCancelled("run-pre") {
		t.Fatalf("expected IsCancelled=true after pre-cancel")
	}
	called := false
	if already := reg.Register("run-pre", func() { called = true }); !already || !called {
		t.Fatalf("expected Register to detect pre-cancel and invoke cancelFn, already=%v called=%v", already, called)
	}
	reg.Unregister("run-pre")

	// Concurrent safety.
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "run-conc"
			if idx%2 == 0 {
				reg.Register(id, func() {})
				reg.Unregister(id)
			} else {
				reg.Cancel(id)
				_ = reg.IsCancelled(id)
			}
		}(i)
	}
	wg.Wait()
}

func TestInteractiveTriggerSkipsSettleAndReusesRunID(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "diag"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Diagnose.",
			Limits: &faberv1beta1.RunLimits{
				SettleWindow: &metav1.Duration{Duration: 5 * time.Minute},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-diag"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	preID := "preassigned-run-uuid"
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              "run-interactive",
			UID:               "uid-inter",
			CreationTimestamp: metav1.NewTime(now),
			Annotations:       map[string]string{faberv1beta1.AnnotationRunID: preID},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{}),
		Now:              fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded immediately skipping settleWindow, got %s", got.Status.Phase)
	}
	if got.Status.TranscriptRef != preID {
		t.Fatalf("expected reused runID %q, got %q", preID, got.Status.TranscriptRef)
	}
}

func TestAutomationRunCancellationPendingAndMidRunning(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "diag"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Diagnose."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-cancel"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}

	// 1. Pre-cancelled via annotation before execution starts.
	runPre := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   ns,
			Name:        "run-pre-cancel",
			UID:         "uid-pre-cancel",
			Annotations: map[string]string{faberv1beta1.AnnotationCancelRequested: "true"},
		},
		Spec: faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	// 2. Cancelled mid-running via CancelRegistry.
	runMidID := "run-mid-id"
	runMid := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   ns,
			Name:        "run-mid-cancel",
			UID:         "uid-mid-cancel",
			Annotations: map[string]string{faberv1beta1.AnnotationRunID: runMidID},
		},
		Spec: faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	reg := NewCancelRegistry()
	started := make(chan struct{})
	llmClient := &scriptLLMClient{
		onCall: func(ctx context.Context, _ llm.Request) (*llm.Response, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, runPre, runMid)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		CancelRegistry:   reg,
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runPre.Name}}); err != nil {
		t.Fatalf("reconcile pre-cancel: %v", err)
	}
	var gotPre faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runPre.Name}, &gotPre); err != nil {
		t.Fatalf("get pre-cancel: %v", err)
	}
	if gotPre.Status.Phase != faberv1beta1.RunPhaseCancelled {
		t.Fatalf("expected Cancelled for pre-cancelled run, got %s", gotPre.Status.Phase)
	}

	done := make(chan error, 1)
	go func() {
		_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runMid.Name}})
		done <- err
	}()

	<-started
	if !reg.Cancel(runMidID) {
		t.Fatalf("expected CancelRegistry.Cancel to find active run")
	}
	if err := <-done; err != nil {
		t.Fatalf("mid-cancel reconcile err: %v", err)
	}
	var gotMid faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runMid.Name}, &gotMid); err != nil {
		t.Fatalf("get mid-cancel: %v", err)
	}
	if gotMid.Status.Phase != faberv1beta1.RunPhaseCancelled {
		t.Fatalf("expected Cancelled for mid-run cancellation, got %s", gotMid.Status.Phase)
	}
}
