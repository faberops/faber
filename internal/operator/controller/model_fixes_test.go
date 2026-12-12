package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/store"
)

func TestInspectRenderedDiffSafetyDistinguishesFastPathAndLLM(t *testing.T) {
	t.Parallel()

	diff := &sandbox.DiffResult{
		ChangedFiles: 1,
		ChangedLines: 2,
		Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/app/ocirepository.yaml", Content: []byte("tag: 0.5.16\n")}},
		UnifiedDiff:  "-tag: 0.5.14\n+tag: 0.5.16\n",
	}

	okFast, _, fastSummary := inspectRenderedDiffSafety(diff, nil, true)
	if !okFast || !strings.Contains(fastSummary, "Deterministic $0 fast path") {
		t.Fatalf("expected fast path summary, got ok=%t summary=%q", okFast, fastSummary)
	}

	okLLM, _, llmSummary := inspectRenderedDiffSafety(diff, nil, false)
	if !okLLM || strings.Contains(llmSummary, "0 LLM calls") || !strings.Contains(llmSummary, "Validated diff updated 1 file(s)") {
		t.Fatalf("expected non-fast-path summary, got ok=%t summary=%q", okLLM, llmSummary)
	}
}

func TestSyncPendingApprovalStatusHydratesPRAndVerification(t *testing.T) {
	t.Parallel()

	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "deps-tuppr-1", Generation: 1},
		Status:     faberv1beta1.AutomationRunStatus{Phase: faberv1beta1.RunPhaseRunning},
	}
	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(run).WithStatusSubresource(run).Build()

	risk := int32(2)
	payload := RunCheckpoint{
		PR: &faberv1beta1.PullRequestStatus{
			URL:    "https://github.com/org/repo/pull/2127",
			Number: 2127,
			Branch: "faber/deps/tuppr-0.5.16",
			State:  faberv1beta1.PullRequestStateOpen,
		},
		Verification: &faberv1beta1.VerificationStatus{
			State: faberv1beta1.VerificationStatePending,
			AITLGatekeeper: &faberv1beta1.AITLGatekeeperStatus{
				Decision:     faberv1beta1.AITLGatekeeperDecisionEscalateHITL,
				RiskScore:    &risk,
				GuardFailure: AITLGuardRiskScoreExceeded,
			},
		},
		TrustDecision: &faberv1beta1.TrustDecisionStatus{
			Effective: faberv1beta1.TrustLevelHITL,
			Requested: faberv1beta1.TrustLevelAITL,
			BlockedBy: AITLGuardRiskScoreExceeded,
		},
	}
	blob, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal checkpoint: %v", err)
	}

	rec := &AutomationRunReconciler{Client: cl, Scheme: sc}
	rec.syncPendingApprovalStatus(context.Background(), run, &store.Checkpoint{
		RunID:             "run-1",
		CheckpointBlob:    blob,
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: 1,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
	})

	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "deps-tuppr-1"}, &got); err != nil {
		t.Fatalf("Get AutomationRun: %v", err)
	}
	if got.Status.PR == nil || got.Status.PR.Number != 2127 {
		t.Fatalf("expected PR #2127 hydrated on WaitingApproval CR, got %+v", got.Status.PR)
	}
	if got.Status.Verification == nil || got.Status.Verification.AITLGatekeeper == nil || got.Status.Verification.AITLGatekeeper.GuardFailure != AITLGuardRiskScoreExceeded {
		t.Fatalf("expected Verification.AITLGatekeeper hydrated, got %+v", got.Status.Verification)
	}
	if got.Status.TrustDecision == nil || got.Status.TrustDecision.BlockedBy != AITLGuardRiskScoreExceeded {
		t.Fatalf("expected TrustDecision hydrated, got %+v", got.Status.TrustDecision)
	}
}

func TestAITLGatekeeperPromptIncludesRiskRubric(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"Risk score rubric (0 to 5):", "- 0:", "- 1:", "- 2:", "riskScore 0 or 1"} {
		if !strings.Contains(aitlGatekeeperSystemPrompt, want) {
			t.Errorf("aitlGatekeeperSystemPrompt missing %q", want)
		}
	}
}
