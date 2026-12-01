package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

func TestOrphanRunSweeperReconcilesMissingTerminalAndRestartedRuns(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// 1. Stranded Running CR and store record without live reconciler claim.
	crOrphan := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-orphan", UID: "uid-orphan"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "auto-a"}, TriggerSource: "cron"},
		Status:     faberv1beta1.AutomationRunStatus{Phase: faberv1beta1.RunPhaseRunning, TranscriptRef: "id-orphan"},
	}
	// 2. Store says Running, CR is already terminal Succeeded.
	finMeta := metav1.NewTime(now.Add(-2 * time.Minute))
	crTerminal := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-term", UID: "uid-term"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "auto-a"}, TriggerSource: "cron"},
		Status:     faberv1beta1.AutomationRunStatus{Phase: faberv1beta1.RunPhaseSucceeded, FinishedAt: &finMeta, TranscriptRef: "id-term"},
	}
	// 3. Store says Running, CR deleted (missing).
	for _, sr := range []*store.Run{
		{ID: "id-orphan", Namespace: ns, Name: "run-orphan", PolicyName: "auto-a", Phase: string(faberv1beta1.RunPhaseRunning), StartedAt: now.Add(-20 * time.Minute)},
		{ID: "id-term", Namespace: ns, Name: "run-term", PolicyName: "auto-a", Phase: string(faberv1beta1.RunPhaseRunning), StartedAt: now.Add(-20 * time.Minute)},
		{ID: "id-missing", Namespace: ns, Name: "run-deleted", PolicyName: "auto-a", Phase: string(faberv1beta1.RunPhaseRunning), StartedAt: now.Add(-20 * time.Minute)},
	} {
		if err := st.CreateRun(context.Background(), sr); err != nil {
			t.Fatalf("seed store run %s: %v", sr.ID, err)
		}
	}

	cl := newFakeClient(t, sc, crOrphan, crTerminal)
	rec := &AutomationRunReconciler{Client: cl, Scheme: sc, Store: st, Now: fixedClock(now)}
	sweeper, err := NewOrphanRunSweeper(OrphanRunSweeperConfig{
		Store:      st,
		K8sClient:  cl,
		Reconciler: rec,
		OrphanAge:  10 * time.Minute,
		Now:        fixedClock(now),
	})
	if err != nil {
		t.Fatalf("new sweeper: %v", err)
	}
	if err := sweeper.SweepOnce(context.Background(), true); err != nil {
		t.Fatalf("sweep once: %v", err)
	}

	// Verify orphan marked Failed in both CR and store.
	var gotOrphan faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: crOrphan.Name}, &gotOrphan); err != nil {
		t.Fatalf("get orphan CR: %v", err)
	}
	if gotOrphan.Status.Phase != faberv1beta1.RunPhaseFailed {
		t.Fatalf("expected orphan CR Failed, got %s", gotOrphan.Status.Phase)
	}
	stOrphan, err := st.GetRun(context.Background(), "id-orphan")
	if err != nil || stOrphan.Phase != string(faberv1beta1.RunPhaseFailed) {
		t.Fatalf("expected orphan store Failed, got %+v (err=%v)", stOrphan, err)
	}

	// Verify terminal CR reconciled store to Succeeded.
	stTerm, err := st.GetRun(context.Background(), "id-term")
	if err != nil || stTerm.Phase != string(faberv1beta1.RunPhaseSucceeded) {
		t.Fatalf("expected terminal store synced to Succeeded, got %+v (err=%v)", stTerm, err)
	}

	// Verify missing CR marked Failed in store.
	stMissing, err := st.GetRun(context.Background(), "id-missing")
	if err != nil || stMissing.Phase != string(faberv1beta1.RunPhaseFailed) {
		t.Fatalf("expected missing CR store Failed, got %+v (err=%v)", stMissing, err)
	}
}
