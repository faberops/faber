package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
)

func TestUpgradeFastPathOpensPRWithoutSandbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const file = "kubernetes/apps/default/demo/helmrelease.yaml"
	manifest := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: demo\nspec:\n  values:\n    image:\n      repository: ghcr.io/acme/demo\n      tag: 1.2.3\n"
	deps, err := upgrades.ExtractRepository(map[string][]byte{file: []byte(manifest)}, upgrades.ScanOptions{})
	if err != nil || len(deps) != 1 {
		t.Fatalf("ExtractRepository got %d deps, err=%v", len(deps), err)
	}
	runIn := upgrades.RunInput{
		Repo:             "acme/gitops",
		Key:              "ghcr.io/acme/demo@1.2.4",
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      "ghcr.io/acme/demo",
		UpdateType:       upgrades.UpdateTypePatch,
		FastPathEligible: true,
		Changes:          []upgrades.VersionChange{{Dependency: deps[0], NewVersion: "1.2.4"}},
		PreflightSignals: upgrades.PreflightSignals{Healthy: true},
	}

	sch, llmConn, repo, pb, auto, run := makeUpgradeTestObjects(t, faberv1beta1.TrustLevelAuto, runIn)
	// No validator: the run has no sandbox, so validation cannot be required.
	repo.Spec.Validator = nil
	repo.Spec.Guardrails.RequireValidation = new(bool)
	pb.Spec.Requires = nil
	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(llmConn, repo, pb, auto, run).
		Build()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "forge-workspace.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	fc := &fakeForgeClient{repoBundle: &sandbox.RepoBundle{Files: map[string][]byte{file: []byte(manifest)}}}
	forgeFactory := func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil }
	llmMock := &countingMockLLM{}
	reconciler := &AutomationRunReconciler{
		Client:       k8sClient,
		Scheme:       sch,
		Store:        st,
		ForgeFactory: forgeFactory,
		RouteExecutor: &RouteExecutor{
			K8sClient: k8sClient,
			PRSink:    &ForgePRSink{K8sReader: k8sClient, ForgeFactory: forgeFactory},
		},
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) { return llmMock, nil },
	}

	key := types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var updated faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, key, &updated); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("phase = %s (err=%q), want WaitingApproval", updated.Status.Phase, updated.Status.Error)
	}
	if _, err := st.DecideCheckpoint(ctx, updated.Status.TranscriptRef, store.ApprovalDecisionApproved, "alice", "approved", time.Now().UTC()); err != nil {
		t.Fatalf("DecideCheckpoint: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile after approval: %v", err)
	}
	if err := k8sClient.Get(ctx, key, &updated); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("phase = %s (err=%q), want Succeeded", updated.Status.Phase, updated.Status.Error)
	}
	if calls := llmMock.calls.Load(); calls != 0 {
		t.Fatalf("LLM calls = %d, want 0", calls)
	}

	if len(fc.prCalls) != 1 {
		t.Fatalf("forge PR calls = %d, want 1", len(fc.prCalls))
	}
	diff := fc.prCalls[0].Diff
	if diff == nil || len(diff.Additions) != 1 || len(diff.Deletions) != 0 {
		t.Fatalf("PR diff = %+v, want one edited file", diff)
	}
	got := diff.Additions[0]
	want := strings.Replace(manifest, "tag: 1.2.3", "tag: 1.2.4", 1)
	if got.Path != file || string(got.Content) != want || got.IsNew {
		t.Fatalf("PR file = %s new=%v content:\n%s", got.Path, got.IsNew, got.Content)
	}
	if !strings.Contains(diff.UnifiedDiff, "+      tag: 1.2.4") {
		t.Fatalf("unified diff missing new tag:\n%s", diff.UnifiedDiff)
	}
}
