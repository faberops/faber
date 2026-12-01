package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

// TestRouteExecutorIndirectWebhookLoopPrevented verifies I-16 end to end:
// RouteExecutor emits X-Faber-Trigger-Depth: 1 on outgoing Notify and
// EmitCloudEvent HTTP POSTs, and WebhookHandler drops looping deliveries with 429.
func TestRouteExecutorIndirectWebhookLoopPrevented(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	polB := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-b", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{Name: "hook", Webhook: &faberv1alpha1.WebhookTrigger{Path: "/webhooks/policy-b"}},
			},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(polB).
		Build()

	wh, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncPolicy(polB)

	var seenDepth string
	var lastStatus int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenDepth = r.Header.Get(trigger.HeaderTriggerDepth)
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, r)
		lastStatus = rec.Code
		w.WriteHeader(rec.Code)
		if _, wErr := w.Write(rec.Body.Bytes()); wErr != nil {
			t.Errorf("write webhook response: %v", wErr)
		}
	}))
	defer srv.Close()

	polA := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-a", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Routes: []faberv1alpha1.RouteRule{
				{
					Name:   "emit-to-self-webhook",
					When:   "true",
					Action: faberv1alpha1.RouteActionEmitCloudEvent,
					Target: srv.URL + "/webhooks/policy-b",
				},
			},
		},
	}
	runA := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-a", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "policy-a"}},
	}

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	routeExec := &RouteExecutor{
		K8sClient:  k8sClient,
		CEL:        celEval,
		HTTPClient: srv.Client(),
	}
	execErr := routeExec.Execute(ctx, nil, polA, runA, []byte(`{"ok":true}`))
	if execErr == nil {
		t.Fatal("expected RouteExecutor HTTP POST to receive 429 from WebhookHandler")
	}
	if seenDepth != "1" {
		t.Fatalf("expected X-Faber-Trigger-Depth header == 1, got %q", seenDepth)
	}
	if lastStatus != http.StatusTooManyRequests {
		t.Fatalf("expected WebhookHandler status 429, got %d", lastStatus)
	}
}

type failOnceStatusClient struct {
	client.Client
	failNextStatus atomic.Bool
}

type failOnceStatusWriter struct {
	client.SubResourceWriter
	parent *failOnceStatusClient
}

func (c *failOnceStatusClient) Status() client.SubResourceWriter {
	return &failOnceStatusWriter{
		SubResourceWriter: c.Client.Status(),
		parent:            c,
	}
}

func (w *failOnceStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if w.parent.failNextStatus.CompareAndSwap(true, false) {
		return errors.New("simulated transient apiserver status update failure")
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

type countingNotifier struct {
	calls atomic.Int32
}

func (n *countingNotifier) Notify(_ context.Context, _ NotifyRequest) error {
	n.calls.Add(1)
	return nil
}

// TestApprovalResumeIdempotentOnStatusUpdateErrorAndNonNegativeGauge verifies I-18.
func TestApprovalResumeIdempotentOnStatusUpdateErrorAndNonNegativeGauge(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "i18.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "check",
			Routes: []faberv1alpha1.RouteRule{
				{Name: "notify-once", When: "true", Action: faberv1alpha1.RouteActionNotify, Target: "slack"},
			},
		},
	}

	runID := "run-i18-approve"
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rr-i18",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID: runID,
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
			DedupeKey: "obs/silences",
		},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase:         faberv1alpha1.RunPhaseWaitingApproval,
			TranscriptRef: runID,
		},
	}

	if err := st.CreateRun(ctx, &store.Run{
		ID:         runID,
		Namespace:  "faber",
		Name:       "rr-i18",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		DedupeKey:  "obs/silences",
		Phase:      string(faberv1alpha1.RunPhaseWaitingApproval),
		StartedAt:  now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	cpPayload, err := json.Marshal(RunCheckpoint{
		Output:            json.RawMessage(`{"action":"notify"}`),
		MatchedRouteNames: []string{"notify-once"},
		StartedAt:         now.Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("marshal checkpoint: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID:           runID,
		PolicyNamespace: "faber",
		PolicyName:      "ops-hygiene",
		RepoName:        "home-ops",
		CheckpointBlob:  cpPayload,
		ExpiresAt:       now.Add(time.Hour),
		Decision:        store.ApprovalDecisionPending,
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if _, err := st.DecideCheckpoint(ctx, runID, store.ApprovalDecisionApproved, "jan", "lgtm", now); err != nil {
		t.Fatalf("DecideCheckpoint: %v", err)
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(repo, pol, run).
		Build()
	flakyClient := &failOnceStatusClient{Client: baseClient}
	flakyClient.failNextStatus.Store(true)

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	notifier := &countingNotifier{}
	// Fresh Metrics simulates a pod restart where waiting approvals gauge starts at 0.
	metrics := observability.NewMetrics()
	rec := &RemediationRunReconciler{
		Client:  flakyClient,
		Scheme:  scheme,
		Store:   st,
		Metrics: metrics,
		CEL:     celEval,
		RouteExecutor: &RouteExecutor{
			K8sClient: flakyClient,
			CEL:       celEval,
			Store:     st,
			Notifier:  notifier,
		},
		Now: func() time.Time { return now },
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "rr-i18"}}
	// Attempt 1: routes execute once, store persists terminal Succeeded, then Status().Update fails.
	if _, err := rec.Reconcile(ctx, req); err == nil {
		t.Fatal("expected transient status update error on attempt 1")
	}
	if got := notifier.calls.Load(); got != 1 {
		t.Fatalf("expected 1 route execution on attempt 1, got %d", got)
	}

	// Attempt 2: Reconcile retries and syncs CR status from store WITHOUT re-executing routes.
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("attempt 2 Reconcile failed: %v", err)
	}
	if got := notifier.calls.Load(); got != 1 {
		t.Fatalf("expected routes to execute at most once across retry, got %d", got)
	}

	var updated faberv1alpha1.RemediationRun
	if err := baseClient.Get(ctx, req.NamespacedName, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("expected CR status Succeeded after retry sync, got %s", updated.Status.Phase)
	}

	// Verify DecWaitingApprovals after pod restart never drives gauge negative.
	metrics.DecWaitingApprovals("ops-hygiene")
	metrics.DecWaitingApprovals("ops-hygiene")
	gaugeVal := testutil.ToFloat64(metrics.WaitingApprovals.WithLabelValues("ops-hygiene"))
	if gaugeVal < 0 {
		t.Fatalf("faber_waiting_approvals went negative: %v", gaugeVal)
	}
}

type blockingLLM struct {
	onGenerate func(ctx context.Context, req llm.Request) (*llm.Response, error)
}

func (b *blockingLLM) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return b.onGenerate(ctx, req)
}

// TestMaxConcurrentParallelismAndStrictSlotSerialization verifies I-19.
func TestMaxConcurrentParallelismAndStrictSlotSerialization(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)
	now := time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	schemaRaw := []byte(`{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}`)
	apiKeySecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("test-key")},
	}
	modelCfg := faberv1alpha1.ModelConfig{
		Primary: "test-model",
		EndpointRef: &faberv1alpha1.ModelEndpointConfig{
			BaseURL:         "http://litellm.local/v1",
			Protocol:        faberv1alpha1.ModelProtocolOpenAI,
			APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
		},
	}
	polParallel := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol-parallel", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "check",
			Model:         modelCfg,
			OutputSchema:  &apiextensionsv1.JSON{Raw: schemaRaw},
			Policy:        faberv1alpha1.ExecutionPolicy{MaxConcurrent: 2},
		},
	}
	polSerial := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol-serial", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "check",
			Model:         modelCfg,
			OutputSchema:  &apiextensionsv1.JSON{Raw: schemaRaw},
			Policy:        faberv1alpha1.ExecutionPolicy{MaxConcurrent: 1},
		},
	}

	runP1 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-p1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "pol-parallel"}, DedupeKey: "k1"},
	}
	runP2 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-p2", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "pol-parallel"}, DedupeKey: "k2"},
	}
	runS1 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-s1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "pol-serial"}, DedupeKey: "s1"},
	}
	runS2 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-s2", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "pol-serial"}, DedupeKey: "s2"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(apiKeySecret, repo, polParallel, polSerial, runP1, runP2, runS1, runS2).
		Build()

	// Part 1: MaxConcurrent=2 allows both runs inside LLM.Generate simultaneously.
	var enteredParallel atomic.Int32
	bothEntered := make(chan struct{})
	recParallel := &RemediationRunReconciler{
		Client: k8sClient,
		Scheme: scheme,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &blockingLLM{
				onGenerate: func(callCtx context.Context, _ llm.Request) (*llm.Response, error) {
					if enteredParallel.Add(1) == 2 {
						close(bothEntered)
					}
					select {
					case <-bothEntered:
					case <-callCtx.Done():
						return nil, callCtx.Err()
					case <-time.After(3 * time.Second):
						return nil, errors.New("timed out waiting for parallel execution")
					}
					return &llm.Response{Model: "test-model", Content: `{"ok":true}`}, nil
				},
			}, nil
		},
		Now: func() time.Time { return now },
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, name := range []string{"run-p1", "run-p2"} {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			_, err := recParallel.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: n}})
			errs <- err
		}(name)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel reconcile failed: %v", err)
		}
	}
	if enteredParallel.Load() != 2 {
		t.Fatalf("expected both parallel runs to enter LLM simultaneously, got %d", enteredParallel.Load())
	}

	// Part 2: MaxConcurrent=1 strictly serializes concurrent workers without TOCTOU overshoot.
	var activeSerial atomic.Int32
	var maxConcurrentObserved atomic.Int32
	enteredSerial := make(chan struct{}, 2)
	releaseSerial := make(chan struct{})

	recSerial := &RemediationRunReconciler{
		Client: k8sClient,
		Scheme: scheme,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &blockingLLM{
				onGenerate: func(callCtx context.Context, _ llm.Request) (*llm.Response, error) {
					cur := activeSerial.Add(1)
					for {
						prev := maxConcurrentObserved.Load()
						if cur <= prev || maxConcurrentObserved.CompareAndSwap(prev, cur) {
							break
						}
					}
					enteredSerial <- struct{}{}
					defer activeSerial.Add(-1)
					select {
					case <-releaseSerial:
					case <-callCtx.Done():
						return nil, callCtx.Err()
					}
					return &llm.Response{Model: "test-model", Content: `{"ok":true}`}, nil
				},
			}, nil
		},
		Now: func() time.Time { return now },
	}

	var serialResults [2]ctrl.Result
	var serialErrs [2]error
	var swg sync.WaitGroup
	swg.Add(1)
	go func() {
		defer swg.Done()
		serialResults[0], serialErrs[0] = recSerial.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-s1"}})
	}()

	select {
	case <-enteredSerial:
	case <-time.After(3 * time.Second):
		close(releaseSerial)
		swg.Wait()
		t.Fatalf("timed out waiting for first serial run to enter LLM (err=%v)", serialErrs[0])
	}
	// Launch second worker while first holds the slot.
	swg.Add(1)
	go func() {
		defer swg.Done()
		serialResults[1], serialErrs[1] = recSerial.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-s2"}})
	}()

	// Give second worker time to hit slot check and requeue before releasing first.
	time.Sleep(50 * time.Millisecond)
	close(releaseSerial)
	swg.Wait()

	if serialErrs[0] != nil || serialErrs[1] != nil {
		t.Fatalf("serial reconcile errors: %v, %v", serialErrs[0], serialErrs[1])
	}
	if maxConcurrentObserved.Load() != 1 {
		t.Fatalf("MaxConcurrent=1 overshot: maxConcurrentObserved=%d", maxConcurrentObserved.Load())
	}
	if serialResults[1].RequeueAfter <= 0 {
		t.Fatalf("expected second worker to requeue on WaitingConcurrency, got %+v", serialResults[1])
	}
}

// TestHAParityStandbyWebhookSyncCrossReplicaCancelAndSpendReservation verifies I-20.
func TestHAParityStandbyWebhookSyncCrossReplicaCancelAndSpendReservation(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	// 1. Standby webhook route syncer runs without leader election and populates routes.
	polWH := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ha-webhook-pol", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{Name: "hook", Webhook: &faberv1alpha1.WebhookTrigger{Path: "/webhooks/ha-standby"}},
			},
		},
	}
	whClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(polWH).
		Build()
	wh, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{K8sClient: whClient})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	syncer := &trigger.WebhookRouteSyncer{Reader: whClient, Handler: wh}
	var ler manager.LeaderElectionRunnable = syncer
	if ler.NeedLeaderElection() {
		t.Fatal("WebhookRouteSyncer.NeedLeaderElection() must be false for standby HA replicas")
	}
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	recHTTP := httptest.NewRecorder()
	wh.ServeHTTP(recHTTP, httptest.NewRequest(http.MethodPost, "/webhooks/ha-standby", nil))
	if recHTTP.Code != http.StatusCreated {
		t.Fatalf("expected standby replica webhook to return 201 after SyncOnce, got %d body=%s", recHTTP.Code, recHTTP.Body.String())
	}

	// 2. Cross-replica cancellation: patching AnnotationCancelRequested on the CR
	//    aborts an in-flight run on the leader without touching its local CancelRegistry.
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "i20.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	schemaRaw := []byte(`{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}`)
	apiKeySecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("test-key")},
	}
	polCancel := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ha-cancel-pol", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "check",
			Model: faberv1alpha1.ModelConfig{
				Primary: "test-model",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
				},
			},
			OutputSchema: &apiextensionsv1.JSON{Raw: schemaRaw},
			Limits:       faberv1alpha1.RunLimits{MaxCostUSD: "0.60"},
			Policy:       faberv1alpha1.ExecutionPolicy{MaxConcurrent: 2},
		},
	}
	runCancel := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-remote-cancel", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ha-cancel-pol"}, DedupeKey: "c1"},
	}
	runSpend1 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-spend-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ha-cancel-pol"}, DedupeKey: "sp1"},
	}
	runSpend2 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-spend-2", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ha-cancel-pol"}, DedupeKey: "sp2"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(apiKeySecret, repo, polCancel, runCancel, runSpend1, runSpend2).
		Build()

	inFlight := make(chan struct{})
	cancelRec := &RemediationRunReconciler{
		Client:             k8sClient,
		APIReader:          k8sClient,
		Scheme:             scheme,
		Store:              st,
		CancelPollInterval: 15 * time.Millisecond,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &blockingLLM{
				onGenerate: func(callCtx context.Context, _ llm.Request) (*llm.Response, error) {
					close(inFlight)
					<-callCtx.Done()
					return nil, callCtx.Err()
				},
			}, nil
		},
		Now: func() time.Time { return now },
	}

	doneCancel := make(chan error, 1)
	go func() {
		_, rErr := cancelRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-remote-cancel"}})
		doneCancel <- rErr
	}()

	select {
	case <-inFlight:
	case err := <-doneCancel:
		t.Fatalf("reconcile exited before entering LLM: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancel run to enter LLM")
	}
	// Simulate a standby replica patching AnnotationCancelRequested on the CR.
	var latest faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-remote-cancel"}, &latest); err != nil {
		t.Fatalf("get run for cancel patch: %v", err)
	}
	if latest.Annotations == nil {
		latest.Annotations = map[string]string{}
	}
	latest.Annotations[faberv1alpha1.AnnotationCancelRequested] = "true"
	if err := k8sClient.Update(ctx, &latest); err != nil {
		t.Fatalf("patch cancel annotation: %v", err)
	}

	select {
	case err := <-doneCancel:
		if err != nil {
			t.Fatalf("reconcile after remote cancel returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cross-replica cancel watcher to abort in-flight run")
	}

	var cancelled faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-remote-cancel"}, &cancelled); err != nil {
		t.Fatalf("get cancelled run: %v", err)
	}
	if cancelled.Status.Phase != faberv1alpha1.RunPhaseCancelled {
		t.Fatalf("expected Cancelled phase after remote annotation, got %s", cancelled.Status.Phase)
	}

	// 3. 24h spend cap reservation prevents concurrent runs from overcommitting.
	// Seed $0.50 prior spend against a $1.00 global 24h cap with per-run MaxCostUSD=$0.60.
	priorFinished := now.Add(-10 * time.Minute)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "prior-spend",
		Namespace:  "faber",
		Name:       "prior-spend",
		PolicyName: "ha-cancel-pol",
		Phase:      string(faberv1alpha1.RunPhaseSucceeded),
		CostUSD:    0.50,
		StartedAt:  priorFinished.Add(-time.Minute),
		FinishedAt: &priorFinished,
	}); err != nil {
		t.Fatalf("seed prior spend: %v", err)
	}

	spendEntered := make(chan struct{})
	spendRelease := make(chan struct{})
	var spendCalls atomic.Int32
	spendRec := &RemediationRunReconciler{
		Client:              k8sClient,
		Scheme:              scheme,
		Store:               st,
		GlobalMaxCostUSD24h: 1.00,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &blockingLLM{
				onGenerate: func(callCtx context.Context, _ llm.Request) (*llm.Response, error) {
					if spendCalls.Add(1) == 1 {
						close(spendEntered)
						select {
						case <-spendRelease:
						case <-callCtx.Done():
							return nil, callCtx.Err()
						}
					}
					return &llm.Response{
						Model:   "test-model",
						Content: `{"ok":true}`,
						Usage:   llm.Usage{CostUSD: 0.30},
					}, nil
				},
			}, nil
		},
		Now: func() time.Time { return now },
	}

	doneSpend1 := make(chan error, 1)
	go func() {
		_, rErr := spendRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-spend-1"}})
		doneSpend1 <- rErr
	}()

	select {
	case <-spendEntered:
	case err := <-doneSpend1:
		t.Fatalf("spend run 1 exited before entering LLM: %v", err)
	case <-time.After(3 * time.Second):
		close(spendRelease)
		t.Fatal("timed out waiting for spend run 1 to enter LLM")
	}
	// Run 1 is in flight and reserved $0.60 on top of $0.50 prior spend ($1.10 >= $1.00).
	// Run 2 must be skipped by the global spend cap circuit breaker instead of overcommitting.
	if _, err := spendRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-spend-2"}}); err != nil {
		t.Fatalf("reconcile run-spend-2: %v", err)
	}
	close(spendRelease)
	if err := <-doneSpend1; err != nil {
		t.Fatalf("reconcile run-spend-1: %v", err)
	}

	var sp2 faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-spend-2"}, &sp2); err != nil {
		t.Fatalf("get run-spend-2: %v", err)
	}
	if sp2.Status.Phase != faberv1alpha1.RunPhaseSkipped {
		t.Fatalf("expected run-spend-2 to be Skipped by 24h spend cap reservation, got %s", sp2.Status.Phase)
	}
	if spendCalls.Load() != 1 {
		t.Fatalf("expected only 1 LLM call under spend cap reservation, got %d", spendCalls.Load())
	}
}
