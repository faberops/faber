package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	gitopspolicy "github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/store"
)

type approvalTestSandboxSession struct {
	claimName  string
	diff       *sandbox.DiffResult
	validation *sandbox.ValidationResult
	closed     atomic.Bool
}

func (s *approvalTestSandboxSession) ClaimName() string    { return s.claimName }
func (s *approvalTestSandboxSession) Tools() []runner.Tool { return nil }
func (s *approvalTestSandboxSession) Close(_ context.Context) error {
	s.closed.Store(true)
	return nil
}
func (s *approvalTestSandboxSession) ExtractDiff(_ context.Context) (*sandbox.DiffResult, error) {
	return s.diff, nil
}
func (s *approvalTestSandboxSession) RunValidation(_ context.Context, _ []string) (*sandbox.ValidationResult, error) {
	return s.validation, nil
}
func (s *approvalTestSandboxSession) SetOutcome(_ string) {}

type approvalTestSandboxProvider struct {
	mu       sync.Mutex
	acquires atomic.Int32
	sessions []*approvalTestSandboxSession
	diff     *sandbox.DiffResult
}

func (p *approvalTestSandboxProvider) Acquire(_ context.Context, runID string) (runner.SandboxSession, error) {
	p.acquires.Add(1)
	sess := &approvalTestSandboxSession{
		claimName: "claim-" + runID[:8],
		diff:      p.diff,
		validation: &sandbox.ValidationResult{
			Passed:   true,
			Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform -strict", ExitCode: 0}},
			Log:      "$ kubeconform -strict\nexit_code: 0\n",
		},
	}
	p.mu.Lock()
	p.sessions = append(p.sessions, sess)
	p.mu.Unlock()
	return sess, nil
}

type approvalTestPRSink struct {
	mu    sync.Mutex
	calls int
	last  PRSinkRequest
}

func (s *approvalTestPRSink) OpenOrUpdatePR(_ context.Context, req PRSinkRequest) (*faberv1alpha1.PullRequestStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.last = req
	return &faberv1alpha1.PullRequestStatus{
		URL:       "https://github.com/janpuc/home-ops/pull/401",
		Number:    401,
		Branch:    "agent/flux-fixer/app-test",
		CommitSHA: "abcdef1234567890",
		Verified:  true,
		State:     faberv1alpha1.PullRequestStateOpen,
	}, nil
}

type approvalTestLLM struct {
	calls   atomic.Int32
	content string
}

func (c *approvalTestLLM) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.calls.Add(1)
	return &llm.Response{
		Model:        req.Model,
		Content:      c.content,
		FinishReason: "stop",
		Usage:        llm.Usage{InputTokens: 200, CachedTokens: 100, OutputTokens: 50, CostUSD: 0.002},
	}, nil
}

func newApprovalHarness(
	t *testing.T,
	dryRun bool,
	timeout time.Duration,
	nowPtr *time.Time,
) (
	*RemediationRunReconciler,
	*staleStatusClient,
	*store.SQLiteStore,
	*observability.Metrics,
	*approvalTestLLM,
	*approvalTestSandboxProvider,
	*approvalTestPRSink,
	*faberv1alpha1.RemediationRun,
) {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "approval.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	sc := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme core: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme faber: %v", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("test-key")},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				DefaultBranch:       "main",
				AppID:               1,
				InstallationID:      1,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "gh", Key: "pem"},
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: repo.Name},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: secret.Name, Key: "apiKey"},
				},
				Primary: "opencode-go/deepseek-v4.1-flash",
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				ApprovalTimeout: &metav1.Duration{Duration: timeout},
			},
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
			SystemPrompt: "Fix broken Flux manifests.",
			Routes: []faberv1alpha1.RouteRule{
				{
					Name:            "open-pr",
					When:            `output.action == "open_pr"`,
					Action:          faberv1alpha1.RouteActionOpenPR,
					RequireApproval: true,
					Labels:          []string{"skip-kritika"},
				},
			},
		},
	}
	runID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flux-fixer-hitl-1",
			Namespace: "faber",
			UID:       types.UID("uid-hitl-1"),
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID: runID,
			},
			CreationTimestamp: metav1.NewTime(*nowPtr),
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: "gui",
			DedupeKey:     "app/demo",
			DryRun:        dryRun,
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(secret, repo, pol, run).
		Build()
	staleCl := &staleStatusClient{Client: baseClient, stalePhase: faberv1alpha1.RunPhaseRunning}

	llmStub := &approvalTestLLM{
		content: `{"action":"open_pr","summary":"Update Flux HelmRelease image tag","rootCause":"stale digest"}`,
	}
	sbProv := &approvalTestSandboxProvider{
		diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{
					Path:       "kubernetes/apps/default/demo/helmrelease.yaml",
					OldContent: []byte("tag: v1.0.0\n"),
					Content:    []byte("tag: v1.0.1\n"),
				},
			},
			UnifiedDiff:  "--- a/kubernetes/apps/default/demo/helmrelease.yaml\n+++ b/kubernetes/apps/default/demo/helmrelease.yaml\n@@ -1 +1 @@\n-tag: v1.0.0\n+tag: v1.0.1\n",
			ChangedFiles: 1,
			ChangedLines: 2,
		},
	}
	prSink := &approvalTestPRSink{}
	metrics := observability.NewMetrics()

	reconciler := &RemediationRunReconciler{
		Client:          staleCl,
		Scheme:          sc,
		Store:           st,
		Metrics:         metrics,
		SandboxProvider: sbProv,
		DiffEvaluator:   gitopspolicy.NewEvaluator(metrics),
		Assembler:       &gitopscontext.Assembler{K8sReader: staleCl, Store: st},
		RouteExecutor: &RouteExecutor{
			K8sClient: staleCl,
			Store:     st,
			Metrics:   metrics,
			PRSink:    prSink,
		},
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
		Now: func() time.Time { return *nowPtr },
	}
	return reconciler, staleCl, st, metrics, llmStub, sbProv, prSink, run
}

func TestWaitingApprovalPauseTeardownAndResumeWithoutSandboxOrLLM(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	rec, staleCl, st, metrics, llmStub, sbProv, prSink, run := newApprovalHarness(t, false, 2*time.Hour, &now)

	evCh, unsub := st.Subscribe(ctx, store.EventFilter{RunID: run.Annotations[faberv1alpha1.AnnotationRunID]})
	defer unsub()

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
	res, err := rec.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("first Reconcile failed: %v", err)
	}
	if res.RequeueAfter != 2*time.Hour {
		t.Fatalf("RequeueAfter = %v, want 2h", res.RequeueAfter)
	}

	// Sandbox must already be closed/deleted before entering WaitingApproval.
	if sbProv.acquires.Load() != 1 || len(sbProv.sessions) != 1 || !sbProv.sessions[0].closed.Load() {
		t.Fatalf("expected exactly 1 sandbox acquired and immediately closed before WaitingApproval")
	}
	if llmStub.calls.Load() != 1 {
		t.Fatalf("LLM calls = %d, want 1", llmStub.calls.Load())
	}
	if prSink.calls != 0 {
		t.Fatalf("PR sink calls while WaitingApproval = %d, want 0", prSink.calls)
	}

	// Verify CR status, store phase, checkpoint, metrics and waiting event.
	var pausedCR faberv1alpha1.RemediationRun
	if err := staleCl.Client.Get(ctx, req.NamespacedName, &pausedCR); err != nil {
		t.Fatalf("Get paused CR: %v", err)
	}
	if pausedCR.Status.Phase != faberv1alpha1.RunPhaseWaitingApproval {
		t.Fatalf("paused phase = %q, want WaitingApproval", pausedCR.Status.Phase)
	}
	if pausedCR.Status.FinishedAt != nil {
		t.Fatalf("WaitingApproval FinishedAt must be nil, got %v", pausedCR.Status.FinishedAt)
	}
	if pausedCR.Status.Approval == nil || !pausedCR.Status.Approval.Required || pausedCR.Status.Approval.State != faberv1alpha1.ApprovalStatePending {
		t.Fatalf("unexpected paused Approval status: %+v", pausedCR.Status.Approval)
	}
	if got := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("flux-fixer")); got != 1 {
		t.Fatalf("faber_waiting_approvals = %v, want 1", got)
	}

	// Stale cache reconcile while still pending must NOT re-run LLM or sandbox.
	staleCl.forceStale.Store(true)
	res2, err := rec.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("stale-cache pending reconcile failed: %v", err)
	}
	if res2.RequeueAfter <= 0 {
		t.Fatalf("expected positive RequeueAfter while still pending, got %v", res2.RequeueAfter)
	}
	if llmStub.calls.Load() != 1 || sbProv.acquires.Load() != 1 || prSink.calls != 0 {
		t.Fatalf("stale-cache pending reconcile must not re-run LLM/sandbox/PR (llm=%d sb=%d pr=%d)", llmStub.calls.Load(), sbProv.acquires.Load(), prSink.calls)
	}
	staleCl.forceStale.Store(false)

	// Approve via CR annotation (kubectl annotate path) and advance clock by 10m.
	now = now.Add(10 * time.Minute)
	if err := staleCl.Client.Get(ctx, req.NamespacedName, &pausedCR); err != nil {
		t.Fatalf("Get paused CR before annotate: %v", err)
	}
	pausedCR.Annotations[faberv1alpha1.AnnotationApprovalDecision] = "approved"
	pausedCR.Annotations[faberv1alpha1.AnnotationApprovalActor] = "jan"
	pausedCR.Annotations[faberv1alpha1.AnnotationApprovalComment] = "looks safe"
	if err := staleCl.Update(ctx, &pausedCR); err != nil {
		t.Fatalf("Update CR with approval annotations: %v", err)
	}

	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("resume Reconcile failed: %v", err)
	}

	// Zero extra LLM calls and zero extra sandbox pods on resume!
	if llmStub.calls.Load() != 1 {
		t.Fatalf("LLM calls after resume = %d, want 1", llmStub.calls.Load())
	}
	if sbProv.acquires.Load() != 1 {
		t.Fatalf("sandbox acquires after resume = %d, want 1", sbProv.acquires.Load())
	}
	if prSink.calls != 1 {
		t.Fatalf("PR sink calls after resume = %d, want 1", prSink.calls)
	}
	if prSink.last.Diff == nil || len(prSink.last.Diff.Additions) != 1 {
		t.Fatalf("expected checkpointed diff to be forwarded to PRSink, got %+v", prSink.last.Diff)
	}

	// Double reconcile after approval (including stale cache) must be strictly idempotent.
	staleCl.forceStale.Store(true)
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("duplicate post-approval reconcile failed: %v", err)
	}
	staleCl.forceStale.Store(false)
	if prSink.calls != 1 {
		t.Fatalf("PR sink calls after duplicate reconcile = %d, want 1", prSink.calls)
	}

	var doneCR faberv1alpha1.RemediationRun
	if err := staleCl.Client.Get(ctx, req.NamespacedName, &doneCR); err != nil {
		t.Fatalf("Get done CR: %v", err)
	}
	if doneCR.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("done phase = %q, want Succeeded", doneCR.Status.Phase)
	}
	if doneCR.Status.PR == nil || doneCR.Status.PR.Number != 401 || !doneCR.Status.PR.Verified {
		t.Fatalf("unexpected PR status: %+v", doneCR.Status.PR)
	}
	if doneCR.Status.Approval == nil || doneCR.Status.Approval.State != faberv1alpha1.ApprovalStateApproved || doneCR.Status.Approval.DecidedBy != "jan" || doneCR.Status.Approval.Comment != "looks safe" {
		t.Fatalf("unexpected Approval status: %+v", doneCR.Status.Approval)
	}
	if got := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("flux-fixer")); got != 0 {
		t.Fatalf("faber_waiting_approvals after resume = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.ApprovalsTotal.WithLabelValues("flux-fixer", "approved")); got != 1 {
		t.Fatalf("faber_approvals_total{approved} = %v, want 1", got)
	}

	// Verify approval + pr_sync steps recorded.
	steps, err := st.ListSteps(ctx, doneCR.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	var sawReq, sawApproved, sawPRSync, sawResumeGate bool
	for _, s := range steps {
		switch {
		case s.Kind == store.StepKindApproval && s.Name == "approval_requested":
			sawReq = true
		case s.Kind == store.StepKindApproval && s.Name == "approval_approved":
			sawApproved = true
		case s.Kind == store.StepKindDiffGate && s.Name == "diff_policy_gate_resume":
			sawResumeGate = true
		case s.Kind == store.StepKindPRSync:
			sawPRSync = true
		}
	}
	if !sawReq || !sawApproved || !sawResumeGate || !sawPRSync {
		t.Fatalf("missing expected steps (req=%v approved=%v resumeGate=%v prSync=%v)", sawReq, sawApproved, sawResumeGate, sawPRSync)
	}

	// Verify SSE events emitted include run.waiting_approval, run.approved and run.completed.
	seenEvents := map[string]bool{}
drainLoop:
	for {
		select {
		case ev := <-evCh:
			seenEvents[ev.Type] = true
		default:
			break drainLoop
		}
	}
	for _, wantEv := range []string{store.EventRunWaitingApproval, store.EventRunApproved, "run.completed"} {
		if !seenEvents[wantEv] {
			t.Fatalf("expected SSE event %q, got %v", wantEv, seenEvents)
		}
	}
}

func TestWaitingApprovalRejectRecordsLayer3Lesson(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	rec, staleCl, st, metrics, _, _, prSink, run := newApprovalHarness(t, false, 24*time.Hour, &now)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("pause Reconcile failed: %v", err)
	}

	runID := run.Annotations[faberv1alpha1.AnnotationRunID]
	now = now.Add(5 * time.Minute)
	if _, err := st.DecideCheckpoint(ctx, runID, store.ApprovalDecisionRejected, "jan", "Do not bump tag during freeze", now); err != nil {
		t.Fatalf("DecideCheckpoint reject: %v", err)
	}

	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("reject Reconcile failed: %v", err)
	}
	if prSink.calls != 0 {
		t.Fatalf("rejected run must not open PR, got %d calls", prSink.calls)
	}

	var doneCR faberv1alpha1.RemediationRun
	if err := staleCl.Client.Get(ctx, req.NamespacedName, &doneCR); err != nil {
		t.Fatalf("Get rejected CR: %v", err)
	}
	if doneCR.Status.Phase != faberv1alpha1.RunPhaseCancelled {
		t.Fatalf("rejected phase = %q, want Cancelled", doneCR.Status.Phase)
	}
	if doneCR.Status.Approval == nil || doneCR.Status.Approval.State != faberv1alpha1.ApprovalStateRejected {
		t.Fatalf("unexpected rejected approval status: %+v", doneCR.Status.Approval)
	}

	// Layer 3 history must surface the human rejection lesson for future runs.
	history, err := st.ListRecentByDedupeKey(ctx, "flux-fixer", "app/demo", 5)
	if err != nil {
		t.Fatalf("ListRecentByDedupeKey: %v", err)
	}
	if len(history) != 1 || !strings.Contains(history[0].Lesson, "Human rejected proposed change: Do not bump tag during freeze") {
		t.Fatalf("unexpected Layer 3 history after rejection: %+v", history)
	}
	if got := testutil.ToFloat64(metrics.ApprovalsTotal.WithLabelValues("flux-fixer", "rejected")); got != 1 {
		t.Fatalf("faber_approvals_total{rejected} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("flux-fixer")); got != 0 {
		t.Fatalf("faber_waiting_approvals after rejection = %v, want 0", got)
	}
}

func TestWaitingApprovalTimeoutExpiryViaReconcileAndSweeper(t *testing.T) {
	t.Run("reconcile_timeout", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
		rec, staleCl, st, metrics, _, _, prSink, run := newApprovalHarness(t, false, 1*time.Hour, &now)

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
		if _, err := rec.Reconcile(ctx, req); err != nil {
			t.Fatalf("pause Reconcile failed: %v", err)
		}

		// Advance past 1h timeout and reconcile.
		now = now.Add(61 * time.Minute)
		if _, err := rec.Reconcile(ctx, req); err != nil {
			t.Fatalf("expiry Reconcile failed: %v", err)
		}
		if prSink.calls != 0 {
			t.Fatalf("expired run must not open PR")
		}

		var expiredCR faberv1alpha1.RemediationRun
		if err := staleCl.Client.Get(ctx, req.NamespacedName, &expiredCR); err != nil {
			t.Fatalf("Get expired CR: %v", err)
		}
		if expiredCR.Status.Phase != faberv1alpha1.RunPhaseCancelled || expiredCR.Status.Approval == nil || expiredCR.Status.Approval.State != faberv1alpha1.ApprovalStateExpired {
			t.Fatalf("unexpected expired CR status: phase=%q approval=%+v", expiredCR.Status.Phase, expiredCR.Status.Approval)
		}

		history, err := st.ListRecentByDedupeKey(ctx, "flux-fixer", "app/demo", 5)
		if err != nil {
			t.Fatalf("ListRecentByDedupeKey: %v", err)
		}
		if len(history) != 1 || history[0].Lesson != "Approval timed out without human decision" {
			t.Fatalf("unexpected Layer 3 history after expiry: %+v", history)
		}
		if got := testutil.ToFloat64(metrics.ApprovalsTotal.WithLabelValues("flux-fixer", "expired")); got != 1 {
			t.Fatalf("faber_approvals_total{expired} = %v, want 1", got)
		}
		if got := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("flux-fixer")); got != 0 {
			t.Fatalf("faber_waiting_approvals after expiry = %v, want 0", got)
		}
	})

	t.Run("background_sweeper", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
		rec, staleCl, st, metrics, _, _, _, run := newApprovalHarness(t, false, 30*time.Minute, &now)

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
		if _, err := rec.Reconcile(ctx, req); err != nil {
			t.Fatalf("pause Reconcile failed: %v", err)
		}

		sweeper, err := NewApprovalExpirySweeper(ApprovalExpirySweeperConfig{
			Store:      st,
			K8sClient:  staleCl.Client,
			Reconciler: rec,
			Metrics:    metrics,
			Now:        func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("NewApprovalExpirySweeper: %v", err)
		}

		// Before expiry: sweep expires 0.
		if n, err := sweeper.SweepOnce(ctx); err != nil || n != 0 {
			t.Fatalf("SweepOnce before expiry = (%d, %v), want (0, nil)", n, err)
		}

		// Advance past 30m: sweep expires 1 and finalizes CR + store + metrics.
		now = now.Add(31 * time.Minute)
		if n, err := sweeper.SweepOnce(ctx); err != nil || n != 1 {
			t.Fatalf("SweepOnce after expiry = (%d, %v), want (1, nil)", n, err)
		}

		var expiredCR faberv1alpha1.RemediationRun
		if err := staleCl.Client.Get(ctx, req.NamespacedName, &expiredCR); err != nil {
			t.Fatalf("Get sweeper-expired CR: %v", err)
		}
		if expiredCR.Status.Phase != faberv1alpha1.RunPhaseCancelled || expiredCR.Status.Approval == nil || expiredCR.Status.Approval.State != faberv1alpha1.ApprovalStateExpired {
			t.Fatalf("unexpected sweeper-expired CR status: phase=%q approval=%+v", expiredCR.Status.Phase, expiredCR.Status.Approval)
		}
		if got := testutil.ToFloat64(metrics.ApprovalsTotal.WithLabelValues("flux-fixer", "expired")); got != 1 {
			t.Fatalf("faber_approvals_total{expired} = %v, want 1", got)
		}
		if got := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("flux-fixer")); got != 0 {
			t.Fatalf("faber_waiting_approvals after sweep = %v, want 0", got)
		}
	})
}

func TestWaitingApprovalDefenseInDepthDiffGateOnResume(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	rec, staleCl, st, _, _, _, prSink, run := newApprovalHarness(t, false, 24*time.Hour, &now)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("pause Reconcile failed: %v", err)
	}

	// Tighten policy denyPaths while waiting so the stored diff is now forbidden.
	var pol faberv1alpha1.MaintenancePolicy
	if err := staleCl.Client.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "flux-fixer"}, &pol); err != nil {
		t.Fatalf("Get policy: %v", err)
	}
	pol.Spec.DiffPolicy.DenyPaths = []string{"kubernetes/apps/default/**"}
	if err := staleCl.Update(ctx, &pol); err != nil {
		t.Fatalf("Update policy: %v", err)
	}

	runID := run.Annotations[faberv1alpha1.AnnotationRunID]
	if _, err := st.DecideCheckpoint(ctx, runID, store.ApprovalDecisionApproved, "jan", "approve", now.Add(time.Minute)); err != nil {
		t.Fatalf("DecideCheckpoint approve: %v", err)
	}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("resume Reconcile failed: %v", err)
	}
	if prSink.calls != 0 {
		t.Fatalf("PR must not open when resume diff gate denies, got %d calls", prSink.calls)
	}

	var failedCR faberv1alpha1.RemediationRun
	if err := staleCl.Client.Get(ctx, req.NamespacedName, &failedCR); err != nil {
		t.Fatalf("Get failed CR: %v", err)
	}
	if failedCR.Status.Phase != faberv1alpha1.RunPhaseFailed {
		t.Fatalf("phase = %q, want Failed after resume diff gate denial", failedCR.Status.Phase)
	}
}

func TestDryRunSkipsApprovalPause(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	rec, staleCl, st, _, _, _, prSink, run := newApprovalHarness(t, true, 24*time.Hour, &now)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("dry-run Reconcile failed: %v", err)
	}

	var doneCR faberv1alpha1.RemediationRun
	if err := staleCl.Client.Get(ctx, req.NamespacedName, &doneCR); err != nil {
		t.Fatalf("Get dry-run CR: %v", err)
	}
	if doneCR.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("dry-run phase = %q, want Succeeded (must not pause in WaitingApproval)", doneCR.Status.Phase)
	}
	if prSink.calls != 1 {
		t.Fatalf("expected dry-run route to run directly, got %d PRSink calls", prSink.calls)
	}
	if _, err := st.GetCheckpoint(ctx, doneCR.Status.TranscriptRef); err == nil {
		t.Fatalf("expected no checkpoint created for dry-run")
	}
}

func TestRemediationRunEventPredicateAllowsApprovalDecision(t *testing.T) {
	pred := remediationRunEventPredicate()
	oldRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "faber", Generation: 1},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseWaitingApproval},
	}
	approvedRun := oldRun.DeepCopy()
	approvedRun.Annotations = map[string]string{
		faberv1alpha1.AnnotationApprovalDecision: "approved",
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: oldRun, ObjectNew: approvedRun}) {
		t.Fatal("expected approval-decision annotation update to pass predicate")
	}

	// Ensure JSON serialization of RunCheckpoint round-trips diff additions cleanly.
	cp := RunCheckpoint{
		Output: json.RawMessage(`{"action":"open_pr"}`),
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "kubernetes/apps/a.yaml", Content: []byte("k: v\n")}},
		},
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		t.Fatalf("marshal RunCheckpoint: %v", err)
	}
	var decoded RunCheckpoint
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal RunCheckpoint: %v", err)
	}
	if decoded.Diff == nil || len(decoded.Diff.Additions) != 1 || string(decoded.Diff.Additions[0].Content) != "k: v\n" {
		t.Fatalf("RunCheckpoint diff round-trip failed: %+v", decoded.Diff)
	}
}
