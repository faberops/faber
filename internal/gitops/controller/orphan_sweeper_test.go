package controller

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/store"
)

func TestOrphanRunSweeperReconcilesMissingTerminalAndRestartedRuns(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	// 1. Deleted CR: exists in store as Running, missing in Kubernetes.
	missingRun := &store.Run{
		ID:         "run-missing-cr",
		Namespace:  "faber",
		Name:       "flux-failure-fixer-deleted",
		PolicyName: "flux-failure-fixer",
		RepoName:   "home-ops",
		Phase:      string(faberv1alpha1.RunPhaseRunning),
		Tier:       1,
		StartedAt:  now.Add(-4 * time.Hour),
		UpdatedAt:  now.Add(-4 * time.Hour),
	}
	if err := st.CreateRun(ctx, missingRun); err != nil {
		t.Fatalf("CreateRun missingRun: %v", err)
	}

	// 2. Terminal CR out of sync with store: CR Succeeded, store still Running.
	finTime := metav1.NewTime(now.Add(-1 * time.Hour))
	terminalCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-done", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase:      faberv1alpha1.RunPhaseSucceeded,
			FinishedAt: &finTime,
		},
	}
	terminalStoreRun := &store.Run{
		ID:         "run-terminal-sync",
		Namespace:  "faber",
		Name:       "ops-hygiene-done",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      string(faberv1alpha1.RunPhaseRunning),
		Tier:       1,
		StartedAt:  now.Add(-2 * time.Hour),
		UpdatedAt:  now.Add(-2 * time.Hour),
	}
	if err := st.CreateRun(ctx, terminalStoreRun); err != nil {
		t.Fatalf("CreateRun terminalStoreRun: %v", err)
	}

	// 3. Restart-interrupted CR: CR Running, not active in-process.
	abandonedCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-failure-fixer-abandoned", Namespace: "faber", UID: "uid-abandoned"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "flux-failure-fixer"}},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseRunning},
	}
	abandonedStoreRun := &store.Run{
		ID:         "run-abandoned",
		Namespace:  "faber",
		Name:       "flux-failure-fixer-abandoned",
		PolicyName: "flux-failure-fixer",
		RepoName:   "home-ops",
		Phase:      string(faberv1alpha1.RunPhaseRunning),
		Tier:       1,
		StartedAt:  now.Add(-15 * time.Minute),
		UpdatedAt:  now.Add(-15 * time.Minute),
	}
	if err := st.CreateRun(ctx, abandonedStoreRun); err != nil {
		t.Fatalf("CreateRun abandonedStoreRun: %v", err)
	}

	// 4. Legitimately active in-process CR: must NOT be touched.
	activeCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-live", Namespace: "faber", UID: "uid-live"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseRunning},
	}
	activeStoreRun := &store.Run{
		ID:         "run-active",
		Namespace:  "faber",
		Name:       "ops-hygiene-live",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      string(faberv1alpha1.RunPhaseRunning),
		Tier:       1,
		StartedAt:  now.Add(-10 * time.Minute),
		UpdatedAt:  now.Add(-10 * time.Minute),
	}
	if err := st.CreateRun(ctx, activeStoreRun); err != nil {
		t.Fatalf("CreateRun activeStoreRun: %v", err)
	}

	// 5. Pending CR still existing in Kubernetes: must NOT be marked failed on startup.
	pendingCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-pending", Namespace: "faber", UID: "uid-pending"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhasePending},
	}
	pendingStoreRun := &store.Run{
		ID:         "run-pending",
		Namespace:  "faber",
		Name:       "ops-hygiene-pending",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      string(faberv1alpha1.RunPhasePending),
		Tier:       1,
		StartedAt:  now.Add(-5 * time.Minute),
		UpdatedAt:  now.Add(-5 * time.Minute),
	}
	if err := st.CreateRun(ctx, pendingStoreRun); err != nil {
		t.Fatalf("CreateRun pendingStoreRun: %v", err)
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(terminalCR, abandonedCR, activeCR, pendingCR).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		Build()

	reconciler := &RemediationRunReconciler{}
	reconciler.tryClaimExecution(runExecutionKey(activeCR, activeStoreRun.ID))

	sweeper, err := NewOrphanRunSweeper(OrphanRunSweeperConfig{
		Store:      st,
		K8sClient:  k8sClient,
		Reconciler: reconciler,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOrphanRunSweeper: %v", err)
	}
	if !sweeper.NeedLeaderElection() {
		t.Fatalf("expected NeedLeaderElection() == true")
	}

	if err := sweeper.SweepOnce(ctx, true); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}

	gotMissing, err := st.GetRun(ctx, missingRun.ID)
	if err != nil {
		t.Fatalf("GetRun missing: %v", err)
	}
	if gotMissing.Phase != string(faberv1alpha1.RunPhaseFailed) || gotMissing.FinishedAt == nil {
		t.Errorf("missing CR run = phase %q finishedAt %v, want Failed with finishedAt", gotMissing.Phase, gotMissing.FinishedAt)
	}

	gotTerminal, err := st.GetRun(ctx, terminalStoreRun.ID)
	if err != nil {
		t.Fatalf("GetRun terminal: %v", err)
	}
	if gotTerminal.Phase != string(faberv1alpha1.RunPhaseSucceeded) || gotTerminal.FinishedAt == nil {
		t.Errorf("terminal CR run = phase %q finishedAt %v, want Succeeded", gotTerminal.Phase, gotTerminal.FinishedAt)
	}

	gotAbandoned, err := st.GetRun(ctx, abandonedStoreRun.ID)
	if err != nil {
		t.Fatalf("GetRun abandoned: %v", err)
	}
	if gotAbandoned.Phase != string(faberv1alpha1.RunPhaseFailed) || gotAbandoned.FinishedAt == nil {
		t.Errorf("abandoned run = phase %q finishedAt %v, want Failed", gotAbandoned.Phase, gotAbandoned.FinishedAt)
	}
	var updatedCR faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: abandonedCR.Name}, &updatedCR); err != nil {
		t.Fatalf("Get abandonedCR: %v", err)
	}
	if updatedCR.Status.Phase != faberv1alpha1.RunPhaseFailed {
		t.Errorf("abandoned CR phase = %q, want Failed", updatedCR.Status.Phase)
	}

	gotActive, err := st.GetRun(ctx, activeStoreRun.ID)
	if err != nil {
		t.Fatalf("GetRun active: %v", err)
	}
	if gotActive.Phase != string(faberv1alpha1.RunPhaseRunning) {
		t.Errorf("active run phase = %q, want Running", gotActive.Phase)
	}

	gotPending, err := st.GetRun(ctx, pendingStoreRun.ID)
	if err != nil {
		t.Fatalf("GetRun pending: %v", err)
	}
	if gotPending.Phase != string(faberv1alpha1.RunPhasePending) {
		t.Errorf("pending run phase = %q, want Pending", gotPending.Phase)
	}
}
