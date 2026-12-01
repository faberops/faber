package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type cbCountingLLMClient struct {
	mu    sync.Mutex
	calls int
	resp  *llm.Response
}

func (c *cbCountingLLMClient) Generate(_ context.Context, _ llm.Request) (*llm.Response, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.resp, nil
}

func (c *cbCountingLLMClient) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type failingSandboxProvider struct {
	calls int
}

func (p *failingSandboxProvider) Acquire(_ context.Context, _ string) (runner.SandboxSession, error) {
	p.calls++
	return nil, context.DeadlineExceeded
}

func parseJSONLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func hasLogRecord(records []map[string]any, level, msg string) bool {
	for _, rec := range records {
		if rec["level"] == level && rec["msg"] == msg {
			return true
		}
	}
	return false
}

func newCircuitBreakerFixture(t *testing.T, policy *faberv1alpha1.MaintenancePolicy, run *faberv1alpha1.RemediationRun) (*fake.ClientBuilder, *store.SQLiteStore) {
	t.Helper()
	scheme := newControllerScheme(t)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "cb.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: "faber"},
		Data:       map[string][]byte{"api-key": []byte("test-key")},
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(repo, policy, secret)
	if run != nil {
		builder = builder.WithObjects(run)
	}
	return builder, st
}

func TestGlobalSpendCapCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			SystemPrompt: "Inspect cluster hygiene.",
		},
	}
	runBlocked := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-blocked", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "cron",
		},
	}

	builder, st := newCircuitBreakerFixture(t, policy, runBlocked)
	k8sClient := builder.Build()

	// Seed 24h spend >= cap (3.10 USD vs 3.00 USD cap).
	finRecent := now.Add(-2 * time.Hour)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "prior-spend",
		Namespace:  "faber",
		Name:       "prior-spend",
		PolicyName: "other-policy",
		RepoName:   "home-ops",
		Phase:      "Succeeded",
		CostUSD:    3.10,
		StartedAt:  now.Add(-2 * time.Hour),
		FinishedAt: &finRecent,
	}); err != nil {
		t.Fatalf("seed prior spend: %v", err)
	}

	var logBuf lockedBuffer
	logger := observability.NewLogger(&logBuf, slog.LevelInfo)
	metrics := observability.NewMetrics()
	llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"ok":true}`}}
	sbProv := &failingSandboxProvider{}

	rec := &RemediationRunReconciler{
		Client:              k8sClient,
		Scheme:              newControllerScheme(t),
		Store:               st,
		Metrics:             metrics,
		GlobalMaxCostUSD24h: 3.00,
		SandboxProvider:     sbProv,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
		Logger: logger,
		Now:    func() time.Time { return now },
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-blocked"}}); err != nil {
		t.Fatalf("Reconcile blocked run: %v", err)
	}
	if llmStub.Calls() != 0 {
		t.Fatalf("expected 0 LLM calls when global spend cap tripped, got %d", llmStub.Calls())
	}
	if sbProv.calls != 0 {
		t.Fatalf("expected 0 sandbox calls when global spend cap tripped, got %d", sbProv.calls)
	}

	var updated faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-blocked"}, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1alpha1.RunPhaseSkipped {
		t.Fatalf("phase = %q, want Skipped", updated.Status.Phase)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeReady)
	if cond == nil || cond.Reason != reasonCircuitOpen || !strings.Contains(cond.Message, "global_spend_cap") {
		t.Fatalf("unexpected Ready condition: %+v", cond)
	}

	trips := testutil.ToFloat64(metrics.CircuitBreakerTripsTotal.WithLabelValues(
		"ops-hygiene",
		observability.CircuitBreakerScopeGlobal,
		observability.CircuitBreakerReasonSpendCap24h,
	))
	if trips != 1 {
		t.Fatalf("faber_circuit_breaker_trips_total = %v, want 1", trips)
	}

	records := parseJSONLogRecords(t, logBuf.String())
	if !hasLogRecord(records, "WARN", "circuit breaker tripped") {
		t.Fatalf("expected WARN circuit breaker tripped log, got:\n%s", logBuf.String())
	}
}

func TestPerPolicyConsecutiveFailureCircuitBreakerAndRecovery(t *testing.T) {
	ctx := context.Background()
	curTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				MaxConsecutiveFailures: 2,
				CircuitOpenCooldown:    &metav1.Duration{Duration: 6 * time.Hour},
			},
			SystemPrompt: "Fix broken Flux kustomizations.",
		},
	}

	cronRun1 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cron-blocked", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-fixer"},
			TriggerSource: "cron",
		},
	}

	builder, st := newCircuitBreakerFixture(t, policy, cronRun1)
	k8sClient := builder.Build()

	// Seed 2 consecutive failures (1 Failed + 1 human-rejected Cancelled).
	f1Fin := curTime.Add(-2 * time.Hour)
	f2Fin := curTime.Add(-1 * time.Hour)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "fail-1",
		Namespace:  "faber",
		Name:       "fail-1",
		PolicyName: "flux-fixer",
		RepoName:   "home-ops",
		Phase:      "Failed",
		Error:      "sandbox timeout",
		StartedAt:  f1Fin.Add(-time.Minute),
		FinishedAt: &f1Fin,
	}); err != nil {
		t.Fatalf("seed fail-1: %v", err)
	}
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "fail-2",
		Namespace:  "faber",
		Name:       "fail-2",
		PolicyName: "flux-fixer",
		RepoName:   "home-ops",
		Phase:      "Cancelled",
		Lesson:     "Human rejected proposed change: wrong namespace",
		Error:      "Human rejected proposed change: wrong namespace",
		StartedAt:  f2Fin.Add(-time.Minute),
		FinishedAt: &f2Fin,
	}); err != nil {
		t.Fatalf("seed fail-2: %v", err)
	}

	var logBuf lockedBuffer
	logger := observability.NewLogger(&logBuf, slog.LevelInfo)
	metrics := observability.NewMetrics()
	llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`}}

	rec := &RemediationRunReconciler{
		Client:  k8sClient,
		Scheme:  newControllerScheme(t),
		Store:   st,
		Metrics: metrics,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
		Logger: logger,
		Now:    func() time.Time { return curTime },
	}

	// 1. Automatic cron run during cooldown is skipped with CircuitOpen and sets policy condition.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cron-blocked"}}); err != nil {
		t.Fatalf("Reconcile cron-blocked: %v", err)
	}
	if llmStub.Calls() != 0 {
		t.Fatalf("expected 0 LLM calls while policy circuit open, got %d", llmStub.Calls())
	}

	var blocked faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "cron-blocked"}, &blocked); err != nil {
		t.Fatalf("get cron-blocked: %v", err)
	}
	if blocked.Status.Phase != faberv1alpha1.RunPhaseSkipped {
		t.Fatalf("cron-blocked phase = %q, want Skipped", blocked.Status.Phase)
	}
	cond := meta.FindStatusCondition(blocked.Status.Conditions, conditionTypeReady)
	if cond == nil || cond.Reason != reasonCircuitOpen || !strings.Contains(cond.Message, "consecutive_failures") {
		t.Fatalf("unexpected Ready condition: %+v", cond)
	}

	var updatedPolicy faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "flux-fixer"}, &updatedPolicy); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	cbCond := meta.FindStatusCondition(updatedPolicy.Status.Conditions, conditionTypeCircuitOpen)
	if cbCond == nil || cbCond.Status != metav1.ConditionTrue {
		t.Fatalf("expected MaintenancePolicy CircuitOpen=True, got %+v", cbCond)
	}

	trips := testutil.ToFloat64(metrics.CircuitBreakerTripsTotal.WithLabelValues(
		"flux-fixer",
		observability.CircuitBreakerScopePolicy,
		observability.CircuitBreakerReasonConsecutiveFailures,
	))
	if trips != 1 {
		t.Fatalf("policy circuit trips = %v, want 1", trips)
	}

	// 2. Cooldown auto-recovery: advance clock past f2Fin + 6h.
	curTime = f2Fin.Add(6*time.Hour + time.Minute)
	cronRun2 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cron-recovered", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-fixer"},
			TriggerSource: "cron",
		},
	}
	if err := k8sClient.Create(ctx, cronRun2); err != nil {
		t.Fatalf("create cron-recovered: %v", err)
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cron-recovered"}}); err != nil {
		t.Fatalf("Reconcile cron-recovered: %v", err)
	}
	if llmStub.Calls() != 1 {
		t.Fatalf("expected 1 LLM call after cooldown auto-recovery, got %d", llmStub.Calls())
	}
	var recovered faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "cron-recovered"}, &recovered); err != nil {
		t.Fatalf("get cron-recovered: %v", err)
	}
	if recovered.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("cron-recovered phase = %q, want Succeeded", recovered.Status.Phase)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "flux-fixer"}, &updatedPolicy); err != nil {
		t.Fatalf("get policy after recovery: %v", err)
	}
	cbCond = meta.FindStatusCondition(updatedPolicy.Status.Conditions, conditionTypeCircuitOpen)
	if cbCond == nil || cbCond.Status != metav1.ConditionFalse {
		t.Fatalf("expected MaintenancePolicy CircuitOpen=False after recovery, got %+v", cbCond)
	}

	// 3. Explicit manual dryRun recovery while circuit is open again.
	f3Fin := curTime.Add(10 * time.Minute)
	f4Fin := curTime.Add(20 * time.Minute)
	curTime = curTime.Add(30 * time.Minute)
	for i, fin := range []time.Time{f3Fin, f4Fin} {
		tFin := fin
		if err := st.CreateRun(ctx, &store.Run{
			ID:         "fail-again-" + string(rune('a'+i)),
			Namespace:  "faber",
			Name:       "fail-again-" + string(rune('a'+i)),
			PolicyName: "flux-fixer",
			RepoName:   "home-ops",
			Phase:      "Failed",
			StartedAt:  tFin.Add(-time.Minute),
			FinishedAt: &tFin,
		}); err != nil {
			t.Fatalf("seed fail-again: %v", err)
		}
	}
	cronRun3 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cron-blocked-2", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-fixer"},
			TriggerSource: "cron",
		},
	}
	if err := k8sClient.Create(ctx, cronRun3); err != nil {
		t.Fatalf("create cron-blocked-2: %v", err)
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cron-blocked-2"}}); err != nil {
		t.Fatalf("Reconcile cron-blocked-2: %v", err)
	}
	manualProbe := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-probe", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-fixer"},
			TriggerSource: "manual",
			DryRun:        true,
		},
	}
	if err := k8sClient.Create(ctx, manualProbe); err != nil {
		t.Fatalf("create manual-probe: %v", err)
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "manual-probe"}}); err != nil {
		t.Fatalf("Reconcile manual-probe: %v", err)
	}
	if llmStub.Calls() != 2 {
		t.Fatalf("expected manual dryRun probe to run LLM (total 2), got %d", llmStub.Calls())
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "flux-fixer"}, &updatedPolicy); err != nil {
		t.Fatalf("get policy after manual recovery: %v", err)
	}
	cbCond = meta.FindStatusCondition(updatedPolicy.Status.Conditions, conditionTypeCircuitOpen)
	if cbCond == nil || cbCond.Status != metav1.ConditionFalse {
		t.Fatalf("expected CircuitOpen=False after manual probe succeeded, got %+v", cbCond)
	}

	records := parseJSONLogRecords(t, logBuf.String())
	if !hasLogRecord(records, "INFO", "circuit breaker auto-reset after cooldown") {
		t.Fatalf("expected INFO circuit breaker auto-reset log, got:\n%s", logBuf.String())
	}
	if !hasLogRecord(records, "INFO", "circuit breaker closed after successful run") {
		t.Fatalf("expected INFO circuit breaker closed log, got:\n%s", logBuf.String())
	}
}

func TestStoreRetentionRunnerPrunesCompactsAndLogs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "retention.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	}()

	expiredFin := now.Add(-100 * 24 * time.Hour)
	recentFin := now.Add(-10 * 24 * time.Hour)
	for _, r := range []*store.Run{
		{
			ID:         "exp-1",
			Namespace:  "faber",
			Name:       "exp-1",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			Phase:      "Succeeded",
			StartedAt:  expiredFin.Add(-time.Minute),
			FinishedAt: &expiredFin,
		},
		{
			ID:         "keep-1",
			Namespace:  "faber",
			Name:       "keep-1",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			Phase:      "Succeeded",
			StartedAt:  recentFin.Add(-time.Minute),
			FinishedAt: &recentFin,
		},
	} {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}

	var logBuf lockedBuffer
	logger := observability.NewLogger(&logBuf, slog.LevelInfo)
	metrics := observability.NewMetrics()

	runnerObj, err := NewStoreRetentionRunner(StoreRetentionRunnerConfig{
		Store:         st,
		Metrics:       metrics,
		RetentionDays: 90,
		Interval:      50 * time.Millisecond,
		Now:           func() time.Time { return now },
		Logger:        logger,
	})
	if err != nil {
		t.Fatalf("NewStoreRetentionRunner: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- runnerObj.Start(runCtx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if testutil.ToFloat64(metrics.StorePrunedRunsTotal) >= 1 && strings.Contains(logBuf.String(), "store retention pass completed") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	if got := testutil.ToFloat64(metrics.StorePrunedRunsTotal); got != 1 {
		t.Fatalf("faber_store_pruned_runs_total = %v, want 1", got)
	}
	if _, err := st.GetRun(ctx, "exp-1"); err == nil {
		t.Fatalf("expected exp-1 to be pruned")
	}
	if _, err := st.GetRun(ctx, "keep-1"); err != nil {
		t.Fatalf("expected keep-1 to remain: %v", err)
	}

	records := parseJSONLogRecords(t, logBuf.String())
	if !hasLogRecord(records, "INFO", "store retention pass completed") {
		t.Fatalf("expected INFO store retention pass completed log, got:\n%s", logBuf.String())
	}
}

func TestApprovalLifecycleEmitsInfoLogs(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)

	makePolicy := func() *faberv1alpha1.MaintenancePolicy {
		return &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "flux-fixer", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				Model: faberv1alpha1.ModelConfig{
					EndpointRef: &faberv1alpha1.ModelEndpointConfig{
						BaseURL:         "http://litellm.local",
						APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
					},
					Primary: "deepseek-v4.1-flash",
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					ApprovalTimeout: &metav1.Duration{Duration: time.Hour},
				},
				SystemPrompt: "Fix issue.",
				Routes: []faberv1alpha1.RouteRule{
					{
						Name:            "notify-route",
						When:            `output.action == "notify"`,
						Action:          faberv1alpha1.RouteActionNotify,
						RequireApproval: true,
					},
				},
			},
		}
	}

	builder, st := newCircuitBreakerFixture(t, makePolicy(), nil)
	k8sClient := builder.Build()

	var logBuf lockedBuffer
	logger := observability.NewLogger(&logBuf, slog.LevelInfo)
	notifier := &captureNotifier{}
	curTime := baseNow

	rec := &RemediationRunReconciler{
		Client: k8sClient,
		Scheme: newControllerScheme(t),
		Store:  st,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &stubLLMClient{resp: &llm.Response{Content: `{"action":"notify","summary":"needs approval"}`}}, nil
		},
		RouteExecutor: &RouteExecutor{
			K8sClient: k8sClient,
			Store:     st,
			Notifier:  notifier,
			Logger:    logger,
		},
		Logger: logger,
		Now:    func() time.Time { return curTime },
	}

	createAndPause := func(name string) {
		t.Helper()
		run := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "faber"},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-fixer"},
				TriggerSource: "gui",
			},
		}
		if err := k8sClient.Create(ctx, run); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: name}}); err != nil {
			t.Fatalf("pause %s: %v", name, err)
		}
	}

	// 1. Pause + approve resume
	createAndPause("run-approve")
	var approveRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-approve"}, &approveRun); err != nil {
		t.Fatalf("get run-approve: %v", err)
	}
	approveRun.Annotations = map[string]string{
		faberv1alpha1.AnnotationApprovalDecision: "approved",
		faberv1alpha1.AnnotationApprovalActor:    "jan",
	}
	if err := k8sClient.Update(ctx, &approveRun); err != nil {
		t.Fatalf("annotate approve: %v", err)
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-approve"}}); err != nil {
		t.Fatalf("resume approve: %v", err)
	}

	// 2. Pause + reject
	createAndPause("run-reject")
	var rejectRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-reject"}, &rejectRun); err != nil {
		t.Fatalf("get run-reject: %v", err)
	}
	rejectRun.Annotations = map[string]string{
		faberv1alpha1.AnnotationApprovalDecision: "rejected",
		faberv1alpha1.AnnotationApprovalActor:    "jan",
		faberv1alpha1.AnnotationApprovalComment:  "not now",
	}
	if err := k8sClient.Update(ctx, &rejectRun); err != nil {
		t.Fatalf("annotate reject: %v", err)
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-reject"}}); err != nil {
		t.Fatalf("finalize reject: %v", err)
	}

	// 3. Pause + timeout expiry
	createAndPause("run-expire")
	curTime = baseNow.Add(2 * time.Hour)
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-expire"}}); err != nil {
		t.Fatalf("finalize expire: %v", err)
	}

	records := parseJSONLogRecords(t, logBuf.String())
	for _, wantMsg := range []string{
		"remediation run paused for approval",
		"resuming approved remediation run",
		"approved remediation run finalized",
		"remediation run approval rejected",
		"remediation run approval expired",
	} {
		if !hasLogRecord(records, "INFO", wantMsg) {
			t.Errorf("missing INFO log %q in:\n%s", wantMsg, logBuf.String())
		}
	}
}
