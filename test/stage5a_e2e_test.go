package test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

type stage5aSandboxSession struct {
	claimName string
	closed    atomic.Bool
}

func (s *stage5aSandboxSession) ClaimName() string    { return s.claimName }
func (s *stage5aSandboxSession) Tools() []runner.Tool { return nil }
func (s *stage5aSandboxSession) Close(_ context.Context) error {
	s.closed.Store(true)
	return nil
}
func (s *stage5aSandboxSession) SetOutcome(_ string) {}
func (s *stage5aSandboxSession) RunValidation(_ context.Context, _ []string) (*sandbox.ValidationResult, error) {
	return &sandbox.ValidationResult{
		Passed:   true,
		Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform -strict", ExitCode: 0}},
		Log:      "$ kubeconform -strict\nexit_code: 0\n",
	}, nil
}
func (s *stage5aSandboxSession) ExtractDiff(_ context.Context) (*sandbox.DiffResult, error) {
	return &sandbox.DiffResult{
		Additions: []sandbox.FileChange{
			{
				Path:       fixtureSilencesPath,
				OldContent: []byte(fixtureSilencesBefore),
				Content:    []byte(fixtureSilencesAfter),
			},
		},
		UnifiedDiff:  "--- a/" + fixtureSilencesPath + "\n+++ b/" + fixtureSilencesPath + "\n@@ -1,6 +1 @@\n-expired silence\n+cleaned\n",
		ChangedFiles: 1,
		ChangedLines: 2,
	}, nil
}

type stage5aSandboxProvider struct {
	mu       sync.Mutex
	acquires atomic.Int32
	sessions []*stage5aSandboxSession
}

func (p *stage5aSandboxProvider) Acquire(_ context.Context, runID string) (runner.SandboxSession, error) {
	p.acquires.Add(1)
	sess := &stage5aSandboxSession{claimName: "stage5a-claim-" + runID[:8]}
	p.mu.Lock()
	p.sessions = append(p.sessions, sess)
	p.mu.Unlock()
	return sess, nil
}

func (p *stage5aSandboxProvider) allClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		if !s.closed.Load() {
			return false
		}
	}
	return len(p.sessions) > 0
}

type stage5aLLMStub struct {
	calls atomic.Int32
}

func (s *stage5aLLMStub) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.calls.Add(1)
	return &llm.Response{
		Model:        req.Model,
		Content:      `{"action":"open_pr","prTitle":"chore(observability): prune expired silence","summary":"Removed expired renplay silence","rootCause":"silence ended in November"}`,
		FinishReason: "stop",
		Usage: llm.Usage{
			InputTokens:  600,
			CachedTokens: 400,
			OutputTokens: 120,
			CostUSD:      0.0018,
		},
	}, nil
}

func TestStage5aOfflineEndToEndHITLApprovals(t *testing.T) {
	ctx, cancelAll := context.WithCancel(context.Background())
	defer cancelAll()

	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber v1alpha1: %v", err)
	}

	archive := makeFixtureRepoTarGz(t)
	ghSrv, ghState := newMockGitHubServer(t, archive)
	defer ghSrv.Close()

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-stage5a-offline")},
	}
	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-github", Namespace: "faber"},
		Data:       map[string][]byte{"privateKey": generateTestGitHubAppPEM(t)},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				DefaultBranch:       "main",
				BranchPrefix:        "agent/",
				AppID:               12345,
				InstallationID:      67890,
				APIBaseURL:          ghSrv.URL,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-github", Key: "privateKey"},
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-hitl-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: repo.Name},
			Model: faberv1alpha1.ModelConfig{
				Primary: "opencode-go/deepseek-v4.1-flash",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: llmSecret.Name, Key: "apiKey"},
				},
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				DedupeKey:       `"silence:" + input.target`,
				MaxConcurrent:   4,
				ApprovalTimeout: &metav1.Duration{Duration: 2 * time.Hour},
			},
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
			SystemPrompt: "Remove expired silences and request approval before opening PR.",
			Routes: []faberv1alpha1.RouteRule{
				{
					Name:            "open-pr",
					When:            `output.action == "open_pr"`,
					Action:          faberv1alpha1.RouteActionOpenPR,
					RequireApproval: true,
				},
			},
		},
	}

	k8sCl := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(llmSecret, ghSecret, repo, pol).
		Build()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "stage5a.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	metrics := observability.NewMetrics()
	llmStub := &stage5aLLMStub{}
	sbProv := &stage5aSandboxProvider{}

	reconciler := &controller.RemediationRunReconciler{
		Client:          k8sCl,
		Scheme:          sc,
		Store:           st,
		Metrics:         metrics,
		CEL:             celEval,
		SandboxProvider: sbProv,
		DiffEvaluator:   policy.NewEvaluator(metrics),
		Assembler:       &gitopscontext.Assembler{K8sReader: k8sCl, Store: st},
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
		Now: nowFn,
	}

	sweeper, err := controller.NewApprovalExpirySweeper(controller.ApprovalExpirySweeperConfig{
		Store:      st,
		K8sClient:  k8sCl,
		Reconciler: reconciler,
		Metrics:    metrics,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("NewApprovalExpirySweeper: %v", err)
	}

	apiSrv, err := ui.NewServer(ui.ServerConfig{
		Version:   "0.3.0-e2e",
		Store:     st,
		K8sReader: k8sCl,
		K8sClient: k8sCl,
		CEL:       celEval,
		Metrics:   metrics,
		Now:       nowFn,
	})
	if err != nil {
		t.Fatalf("ui.NewServer: %v", err)
	}

	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	// Drive controller reconcile automatically on run.created events.
	createdCh, unsubCreated := st.Subscribe(ctx, store.EventFilter{})
	defer unsubCreated()

	var recWG sync.WaitGroup
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-createdCh:
				if !ok {
					return
				}
				if ev.Type != "run.created" {
					continue
				}
				var payload struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				}
				if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil || payload.Name == "" {
					continue
				}
				recWG.Add(1)
				go func(ns, name string) {
					defer recWG.Done()
					if _, err := reconciler.Reconcile(ctx, ctrl.Request{
						NamespacedName: types.NamespacedName{Namespace: ns, Name: name},
					}); err != nil && ctx.Err() == nil {
						t.Errorf("initial Reconcile %s/%s: %v", ns, name, err)
					}
				}(payload.Namespace, payload.Name)
			}
		}
	}()
	defer func() {
		cancelAll()
		recWG.Wait()
	}()

	// Scenario 1: Sync POST /v1/invoke/flux-hitl-fixer pauses in WaitingApproval -> HTTP 202 Accepted.
	inv1, err := http.Post(ts.URL+"/v1/invoke/flux-hitl-fixer", "application/json",
		bytes.NewBufferString(`{"input":{"target":"silences.yaml"},"dryRun":false,"timeoutSeconds":5}`))
	if err != nil {
		t.Fatalf("POST /v1/invoke/flux-hitl-fixer: %v", err)
	}
	var inv1Resp ui.InvokeResponse
	if err := json.NewDecoder(inv1.Body).Decode(&inv1Resp); err != nil {
		t.Fatalf("decode invoke1 resp: %v", err)
	}
	if err := inv1.Body.Close(); err != nil {
		t.Fatalf("close invoke1 body: %v", err)
	}
	if inv1.StatusCode != http.StatusAccepted || inv1Resp.Phase != "WaitingApproval" {
		t.Fatalf("invoke1 = (status=%d, phase=%q), want (202, WaitingApproval)", inv1.StatusCode, inv1Resp.Phase)
	}
	if inv1Resp.Approval == nil || inv1Resp.Approval.State != "Pending" || inv1Resp.Approval.ApproveURL == "" {
		t.Fatalf("unexpected invoke1 approval payload: %+v", inv1Resp.Approval)
	}
	if !sbProv.allClosed() {
		t.Fatal("sandbox must be torn down immediately before WaitingApproval")
	}
	if llmStub.calls.Load() != 1 || sbProv.acquires.Load() != 1 {
		t.Fatalf("counts before approval: llm=%d sb=%d, want 1 and 1", llmStub.calls.Load(), sbProv.acquires.Load())
	}

	// GET /api/v1/runs/{id} returns approval state Pending.
	det1, err := http.Get(ts.URL + "/api/v1/runs/" + inv1Resp.RunID)
	if err != nil {
		t.Fatalf("GET run1 detail: %v", err)
	}
	var det1Body struct {
		Run      store.Run           `json:"run"`
		Approval *ui.RunApprovalView `json:"approval"`
	}
	if err := json.NewDecoder(det1.Body).Decode(&det1Body); err != nil {
		t.Fatalf("decode run1 detail: %v", err)
	}
	if err := det1.Body.Close(); err != nil {
		t.Fatalf("close det1 body: %v", err)
	}
	if det1Body.Approval == nil || det1Body.Approval.State != "Pending" {
		t.Fatalf("expected Pending approval on GET /api/v1/runs/{id}, got %+v", det1Body.Approval)
	}

	// Approve via HTTP API -> 200 OK; duplicate approve -> 409 Conflict.
	app1, err := http.Post(ts.URL+inv1Resp.Approval.ApproveURL, "application/json",
		bytes.NewBufferString(`{"actor":"jan","comment":"verified diff"}`))
	if err != nil {
		t.Fatalf("POST approve1: %v", err)
	}
	if err := app1.Body.Close(); err != nil {
		t.Fatalf("close app1 body: %v", err)
	}
	if app1.StatusCode != http.StatusOK {
		t.Fatalf("POST approve1 status = %d, want 200", app1.StatusCode)
	}
	dup1, err := http.Post(ts.URL+inv1Resp.Approval.ApproveURL, "application/json", nil)
	if err != nil {
		t.Fatalf("POST duplicate approve1: %v", err)
	}
	if err := dup1.Body.Close(); err != nil {
		t.Fatalf("close dup1 body: %v", err)
	}
	if dup1.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate approve status = %d, want 409", dup1.StatusCode)
	}

	// Trigger resume reconcile after approval -> Verified PR opened with ZERO extra LLM or sandbox calls!
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: inv1Resp.Namespace, Name: inv1Resp.RunName},
	}); err != nil {
		t.Fatalf("resume Reconcile run1: %v", err)
	}
	if llmStub.calls.Load() != 1 || sbProv.acquires.Load() != 1 {
		t.Fatalf("resume must not call LLM or create sandbox (llm=%d sb=%d)", llmStub.calls.Load(), sbProv.acquires.Load())
	}

	var run1CR faberv1alpha1.RemediationRun
	if err := k8sCl.Get(ctx, types.NamespacedName{Namespace: inv1Resp.Namespace, Name: inv1Resp.RunName}, &run1CR); err != nil {
		t.Fatalf("Get resumed run1 CR: %v", err)
	}
	if run1CR.Status.Phase != faberv1alpha1.RunPhaseSucceeded || run1CR.Status.PR == nil || !run1CR.Status.PR.Verified || run1CR.Status.PR.Number == 0 {
		t.Fatalf("unexpected resumed run1 CR status: phase=%q pr=%+v", run1CR.Status.Phase, run1CR.Status.PR)
	}
	if run1CR.Status.Approval == nil || run1CR.Status.Approval.State != faberv1alpha1.ApprovalStateApproved || run1CR.Status.Approval.DecidedBy != "jan" {
		t.Fatalf("unexpected run1 approval status: %+v", run1CR.Status.Approval)
	}

	// Scenario 2: Second run rejected via HTTP API -> Cancelled + Layer 3 lesson injected on next run.
	inv2, err := http.Post(ts.URL+"/v1/invoke/flux-hitl-fixer", "application/json",
		bytes.NewBufferString(`{"input":{"target":"reject-target.yaml"},"dryRun":false,"timeoutSeconds":5}`))
	if err != nil {
		t.Fatalf("POST invoke2: %v", err)
	}
	var inv2Resp ui.InvokeResponse
	if err := json.NewDecoder(inv2.Body).Decode(&inv2Resp); err != nil {
		t.Fatalf("decode invoke2: %v", err)
	}
	if err := inv2.Body.Close(); err != nil {
		t.Fatalf("close invoke2 body: %v", err)
	}
	if inv2.StatusCode != http.StatusAccepted {
		t.Fatalf("invoke2 status = %d, want 202", inv2.StatusCode)
	}

	rej2, err := http.Post(ts.URL+inv2Resp.Approval.RejectURL, "application/json",
		bytes.NewBufferString(`{"actor":"jan","comment":"Keep silence until maintenance window ends"}`))
	if err != nil {
		t.Fatalf("POST reject2: %v", err)
	}
	if err := rej2.Body.Close(); err != nil {
		t.Fatalf("close rej2 body: %v", err)
	}
	if rej2.StatusCode != http.StatusOK {
		t.Fatalf("POST reject2 status = %d, want 200", rej2.StatusCode)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: inv2Resp.Namespace, Name: inv2Resp.RunName},
	}); err != nil {
		t.Fatalf("reject Reconcile run2: %v", err)
	}

	// Confirm Layer 3 context assembler surfaces the human rejection lesson on the same dedupe key.
	assembled, err := reconciler.Assembler.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Policy:     pol,
		Run: &faberv1alpha1.RemediationRun{
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
				TriggerSource: "gui",
				DedupeKey:     "silence:reject-target.yaml",
			},
		},
	})
	if err != nil {
		t.Fatalf("Assembler.Assemble: %v", err)
	}
	if !strings.Contains(assembled.UserMessage, "Human rejected proposed change: Keep silence until maintenance window ends") {
		t.Fatalf("Layer 3 context missing rejection lesson:\n%s", assembled.UserMessage)
	}

	// Scenario 3: Third run expires via ApprovalExpirySweeper after 2h -> Cancelled + Expired lesson.
	inv3, err := http.Post(ts.URL+"/v1/invoke/flux-hitl-fixer", "application/json",
		bytes.NewBufferString(`{"input":{"target":"expire-target.yaml"},"dryRun":false,"timeoutSeconds":5}`))
	if err != nil {
		t.Fatalf("POST invoke3: %v", err)
	}
	var inv3Resp ui.InvokeResponse
	if err := json.NewDecoder(inv3.Body).Decode(&inv3Resp); err != nil {
		t.Fatalf("decode invoke3: %v", err)
	}
	if err := inv3.Body.Close(); err != nil {
		t.Fatalf("close invoke3 body: %v", err)
	}
	if inv3.StatusCode != http.StatusAccepted {
		t.Fatalf("invoke3 status = %d, want 202", inv3.StatusCode)
	}

	advanceClock(2*time.Hour + time.Minute)
	expiredCount, err := sweeper.SweepOnce(ctx)
	if err != nil || expiredCount != 1 {
		t.Fatalf("SweepOnce = (%d, %v), want (1, nil)", expiredCount, err)
	}

	var run3CR faberv1alpha1.RemediationRun
	if err := k8sCl.Get(ctx, types.NamespacedName{Namespace: inv3Resp.Namespace, Name: inv3Resp.RunName}, &run3CR); err != nil {
		t.Fatalf("Get expired run3 CR: %v", err)
	}
	if run3CR.Status.Phase != faberv1alpha1.RunPhaseCancelled || run3CR.Status.Approval == nil || run3CR.Status.Approval.State != faberv1alpha1.ApprovalStateExpired {
		t.Fatalf("unexpected expired run3 CR: phase=%q approval=%+v", run3CR.Status.Phase, run3CR.Status.Approval)
	}

	// Final metric & GitHub mutation assertions: exactly 1 PR opened across all 3 runs!
	ghState.mu.Lock()
	prCreates := ghState.prCreates
	ghState.mu.Unlock()
	if prCreates != 1 {
		t.Fatalf("GitHub PR creates = %d, want 1 (only approved run)", prCreates)
	}
	if got := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("flux-hitl-fixer")); got != 0 {
		t.Fatalf("faber_waiting_approvals = %v, want 0", got)
	}
	for _, dec := range []string{"approved", "rejected", "expired"} {
		if got := testutil.ToFloat64(metrics.ApprovalsTotal.WithLabelValues("flux-hitl-fixer", dec)); got != 1 {
			t.Fatalf("faber_approvals_total{%s} = %v, want 1", dec, got)
		}
	}
}
