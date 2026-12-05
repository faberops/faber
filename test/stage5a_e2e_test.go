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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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

// waitForReconcile blocks until the reconcile of the given namespace/name key has
// finished, so a later step never races an in-flight run.
func waitForReconcile(t *testing.T, reconciled <-chan string, key string) {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case done := <-reconciled:
			if done == key {
				return
			}
		case <-timeout:
			t.Fatalf("reconcile %s did not finish in time", key)
		}
	}
}

func TestStage5aOfflineEndToEndHITLApprovals(t *testing.T) {
	ctx, cancelAll := context.WithCancel(context.Background())
	defer cancelAll()

	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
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
	llmConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeLLM,
			URL:          "http://litellm.local/v1",
			Default:      true,
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
			SecretRef:    &faberv1beta1.SecretKeyRef{Name: llmSecret.Name, Key: "apiKey"},
			Config: map[string]string{
				"protocol": "openai",
				"model":    "opencode-go/deepseek-v4.1-flash",
			},
		},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/janpuc/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				BaseURL:       ghSrv.URL,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          12345,
					InstallationID: 67890,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "faber-github", Key: "privateKey"},
				},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-hitl-fixer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.0.0",
			Prompt:  "Remove expired silences and request approval before opening PR.",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{
					Profiles: []faberv1beta1.ValidatorProfile{faberv1beta1.ValidatorProfileKubeconform},
				},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "open-pr",
					Kind:    faberv1beta1.ActionKindOpenPR,
					Ceiling: faberv1beta1.TrustLevelHITL,
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{
					Name:   "open-pr",
					When:   `output.action == "open_pr"`,
					Action: "open-pr",
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-hitl-fixer", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
			Overrides: &faberv1beta1.AutomationOverrides{
				DedupeKey: `"silence:" + input.target`,
			},
		},
	}

	k8sCl := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(llmSecret, ghSecret, llmConn, repo, pb, auto).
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

	reconciler := &controller.AutomationRunReconciler{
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

	createdCh, unsubCreated := st.Subscribe(ctx, store.EventFilter{})
	defer unsubCreated()

	var recWG sync.WaitGroup
	reconciledCh := make(chan string, 16)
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
					reconciledCh <- ns + "/" + name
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

	var run1CR faberv1beta1.AutomationRun
	if err := k8sCl.Get(ctx, types.NamespacedName{Namespace: inv1Resp.Namespace, Name: inv1Resp.RunName}, &run1CR); err != nil {
		t.Fatalf("Get resumed run1 CR: %v", err)
	}
	if run1CR.Status.Phase != faberv1beta1.RunPhaseSucceeded || run1CR.Status.PR == nil || !run1CR.Status.PR.Verified || run1CR.Status.PR.Number == 0 {
		t.Fatalf("unexpected resumed run1 CR status: phase=%q pr=%+v err=%q", run1CR.Status.Phase, run1CR.Status.PR, run1CR.Status.Error)
	}
	if run1CR.Status.Approval == nil || run1CR.Status.Approval.State != faberv1beta1.ApprovalStateApproved || run1CR.Status.Approval.DecidedBy != "jan" {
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

	assembled, err := reconciler.Assembler.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Automation: auto,
		Playbook:   pb,
		Run: &faberv1beta1.AutomationRun{
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "gui",
				DedupeKey:     "silence:reject-target.yaml",
			},
		},
	})
	if err != nil {
		t.Fatalf("Assembler.Assemble: %v", err)
	}
	if !strings.Contains(assembled.UserMessage, "rejected proposed changes: Keep silence until maintenance window ends") {
		t.Fatalf("Layer 3 context missing rejection lesson:\n%s", assembled.UserMessage)
	}

	// Scenario 3: Third run expires via ApprovalExpirySweeper after 24h -> Cancelled + Expired lesson.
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

	// The expiry sweep finalizes a run only when no reconcile holds its execution
	// key, so wait for the run3 reconcile to finish before the sweep.
	waitForReconcile(t, reconciledCh, inv3Resp.Namespace+"/"+inv3Resp.RunName)

	advanceClock(controller.DefaultApprovalTimeout + time.Minute)
	expiredCount, err := sweeper.SweepOnce(ctx)
	if err != nil || expiredCount != 1 {
		t.Fatalf("SweepOnce = (%d, %v), want (1, nil)", expiredCount, err)
	}

	var run3CR faberv1beta1.AutomationRun
	if err := k8sCl.Get(ctx, types.NamespacedName{Namespace: inv3Resp.Namespace, Name: inv3Resp.RunName}, &run3CR); err != nil {
		t.Fatalf("Get expired run3 CR: %v", err)
	}
	if run3CR.Status.Phase != faberv1beta1.RunPhaseCancelled || run3CR.Status.Approval == nil || run3CR.Status.Approval.State != faberv1beta1.ApprovalStateExpired {
		t.Fatalf("unexpected expired run3 CR: phase=%q approval=%+v", run3CR.Status.Phase, run3CR.Status.Approval)
	}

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
