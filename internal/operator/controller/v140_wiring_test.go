package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

func newV140TestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	return sc
}

func newV140TestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: t.TempDir() + "/v140.db"})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})
	return st
}

func baseModelSecret(ns string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: ns},
		Data:       map[string][]byte{"api-key": []byte("test-key")},
	}
}

func basePolicy(ns, name string) *faberv1alpha1.MaintenancePolicy {
	return &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "Diagnose and remediate safely.",
			Model: faberv1alpha1.ModelConfig{
				Primary: "test-model",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:  "https://llm.example.test/v1",
					Protocol: faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{
						Name: "llm-key",
						Key:  "api-key",
					},
				},
			},
			Limits: faberv1alpha1.RunLimits{
				MaxSteps:   4,
				MaxCostUSD: "0.50",
			},
		},
	}
}

type capturingLLMClient struct {
	calls        atomic.Int32
	lastRequest  llm.Request
	toolNames    []string
	responses    []llm.Response
	responseFunc func(callIdx int, req llm.Request) (*llm.Response, error)
}

func (c *capturingLLMClient) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	idx := int(c.calls.Add(1)) - 1
	c.lastRequest = req
	c.toolNames = make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		c.toolNames = append(c.toolNames, t.Name)
	}
	if c.responseFunc != nil {
		return c.responseFunc(idx, req)
	}
	if idx < len(c.responses) {
		resp := c.responses[idx]
		return &resp, nil
	}
	return &llm.Response{
		Content: `{"action":"noop","summary":"done"}`,
		Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: 0.001},
	}, nil
}

func TestV140ActionProfileReconcilerAndAmbiguousDefault(t *testing.T) {
	sc := newV140TestScheme(t)
	ns := "ops"

	ap1 := &faberv1alpha1.ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-a", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.ActionProfileSpec{
			Default:   true,
			TrustMode: faberv1alpha1.TrustModeHITL,
		},
	}
	ap2 := &faberv1alpha1.ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-b", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.ActionProfileSpec{
			Default:   true,
			TrustMode: faberv1alpha1.TrustModeObserve,
		},
	}
	pol := basePolicy(ns, "pol-default-ap")
	sec := baseModelSecret(ns)

	// Case 1: Single unique namespace default ActionProfile succeeds.
	k8sClient := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.ActionProfile{}, &faberv1alpha1.MaintenancePolicy{}).
		WithObjects(ap1.DeepCopy(), pol.DeepCopy(), sec.DeepCopy()).
		Build()

	apRec := &ActionProfileReconciler{Client: k8sClient, Scheme: sc}
	if _, err := apRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "default-a"}}); err != nil {
		t.Fatalf("reconcile single default ActionProfile: %v", err)
	}
	var gotAP faberv1alpha1.ActionProfile
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "default-a"}, &gotAP); err != nil {
		t.Fatalf("get ActionProfile: %v", err)
	}
	if !gotAP.Status.Ready {
		t.Fatalf("expected ActionProfile Ready=true, got false: %+v", gotAP.Status.Conditions)
	}

	polRec := &MaintenancePolicyReconciler{Client: k8sClient, Scheme: sc}
	if _, err := polRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: pol.Name}}); err != nil {
		t.Fatalf("reconcile policy with unique default ActionProfile: %v", err)
	}
	var gotPol faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pol.Name}, &gotPol); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if !gotPol.Status.Ready {
		t.Fatalf("expected policy Ready=true, got false: %+v", gotPol.Status.Conditions)
	}

	// Case 2: Second spec.default=true ActionProfile triggers AmbiguousDefaultProfile fail-closed.
	if err := k8sClient.Create(context.Background(), ap2.DeepCopy()); err != nil {
		t.Fatalf("create second default ActionProfile: %v", err)
	}
	if _, err := apRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "default-a"}}); err != nil {
		t.Fatalf("reconcile ambiguous ActionProfile: %v", err)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "default-a"}, &gotAP); err != nil {
		t.Fatalf("get ActionProfile: %v", err)
	}
	cond := meta.FindStatusCondition(gotAP.Status.Conditions, conditionTypeReady)
	if gotAP.Status.Ready || cond == nil || cond.Reason != reasonAmbiguousDefaultProfile {
		t.Fatalf("expected AmbiguousDefaultProfile on ActionProfile, got ready=%v cond=%+v", gotAP.Status.Ready, cond)
	}

	if _, err := polRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: pol.Name}}); err != nil {
		t.Fatalf("reconcile policy with ambiguous default ActionProfile: %v", err)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pol.Name}, &gotPol); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	polCond := meta.FindStatusCondition(gotPol.Status.Conditions, conditionTypeReady)
	if gotPol.Status.Ready || polCond == nil || polCond.Reason != reasonAmbiguousDefaultProfile {
		t.Fatalf("expected AmbiguousDefaultProfile on policy, got ready=%v cond=%+v", gotPol.Status.Ready, polCond)
	}
}

func TestV140PolicyTriggerSyncAndPodLogNamespaceNotWatched(t *testing.T) {
	sc := newV140TestScheme(t)
	ns := "ops"
	st := newV140TestStore(t)

	pol := basePolicy(ns, "pol-triggers")
	pol.Spec.Triggers = []faberv1alpha1.TriggerSpec{
		{
			Name: "pod-logs",
			PodLog: &faberv1alpha1.PodLogTrigger{
				Namespaces: []string{"unwatched-ns"},
				Patterns:   []string{"OOMKilled"},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}).
		WithObjects(pol.DeepCopy(), baseModelSecret(ns)).
		Build()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("new cel evaluator: %v", err)
	}
	logMgr, err := trigger.NewLogQueryManager(trigger.LogQueryManagerConfig{K8sClient: k8sClient, CEL: celEval})
	if err != nil {
		t.Fatalf("new log query manager: %v", err)
	}
	podMgr, err := trigger.NewPodLogManager(trigger.PodLogManagerConfig{
		K8sClient:       k8sClient,
		KubeClient:      k8sfake.NewClientset(),
		CEL:             celEval,
		WatchNamespaces: []string{ns},
	})
	if err != nil {
		t.Fatalf("new pod log manager: %v", err)
	}
	metricMgr, err := trigger.NewMetricQueryManager(trigger.MetricQueryManagerConfig{K8sClient: k8sClient, CEL: celEval})
	if err != nil {
		t.Fatalf("new metric query manager: %v", err)
	}
	httpMgr, err := trigger.NewHTTPPollManager(trigger.HTTPPollManagerConfig{K8sClient: k8sClient, Store: st, CEL: celEval})
	if err != nil {
		t.Fatalf("new http poll manager: %v", err)
	}

	rec := &MaintenancePolicyReconciler{
		Client:          k8sClient,
		Scheme:          sc,
		CEL:             celEval,
		LogQuery:        logMgr,
		PodLog:          podMgr,
		MetricQuery:     metricMgr,
		HTTPPoll:        httpMgr,
		WatchNamespaces: []string{ns},
	}

	// Unwatched namespace on podLog must surface NamespaceNotWatched.
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: pol.Name}}); err != nil {
		t.Fatalf("reconcile unwatched podLog policy: %v", err)
	}
	var got faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pol.Name}, &got); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if got.Status.Ready || cond == nil || cond.Reason != reasonNamespaceNotWatched {
		t.Fatalf("expected NamespaceNotWatched condition, got ready=%v cond=%+v", got.Status.Ready, cond)
	}

	// Update to watched namespace + log/metric/http triggers -> Ready=true.
	got.Spec.Triggers = []faberv1alpha1.TriggerSpec{
		{
			Name: "pod-logs",
			PodLog: &faberv1alpha1.PodLogTrigger{
				Namespaces: []string{ns},
				Patterns:   []string{"OOMKilled"},
			},
		},
		{
			Name: "logs",
			LogQuery: &faberv1alpha1.LogQueryTrigger{
				Backend: faberv1alpha1.LogQueryBackendVictoriaLogs,
				URL:     "https://vlogs.example.test",
				Query:   "error",
			},
		},
		{
			Name: "metrics",
			MetricQuery: &faberv1alpha1.MetricQueryTrigger{
				URL:       "https://prom.example.test",
				Query:     "up",
				Condition: "value == 0.0",
			},
		},
		{
			Name: "poll",
			HTTPPoll: &faberv1alpha1.HTTPPollTrigger{
				URL: "https://status.example.test/feed.json",
			},
		},
	}
	if err := k8sClient.Update(context.Background(), &got); err != nil {
		t.Fatalf("update policy triggers: %v", err)
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: pol.Name}}); err != nil {
		t.Fatalf("reconcile valid multi-trigger policy: %v", err)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pol.Name}, &got); err != nil {
		t.Fatalf("get updated policy: %v", err)
	}
	if !got.Status.Ready {
		t.Fatalf("expected Ready=true after fixing triggers, got conditions=%+v", got.Status.Conditions)
	}

	// Delete policy cleanly unregisters triggers without error.
	if err := k8sClient.Delete(context.Background(), &got); err != nil {
		t.Fatalf("delete policy: %v", err)
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: pol.Name}}); err != nil {
		t.Fatalf("reconcile deleted policy: %v", err)
	}
}

func TestV140GlobalKillSwitchSkipsRunWithoutLLMCall(t *testing.T) {
	sc := newV140TestScheme(t)
	ns := "ops"
	st := newV140TestStore(t)

	if err := st.SetSystemPauseState(context.Background(), store.SystemPauseState{
		Paused:    true,
		Reason:    "active cluster incident",
		Actor:     "oncall@example.com",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set system pause state: %v", err)
	}

	pol := basePolicy(ns, "pol-paused")
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-paused-1", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: "cron",
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol, run, baseModelSecret(ns)).
		Build()

	mockLLM := &capturingLLMClient{}
	rec := &RemediationRunReconciler{
		Client: k8sClient,
		Scheme: sc,
		Store:  st,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return mockLLM, nil
		},
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile paused run: %v", err)
	}
	if mockLLM.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls while system is paused, got %d", mockLLM.calls.Load())
	}

	var got faberv1alpha1.RemediationRun
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1alpha1.RunPhaseSkipped {
		t.Fatalf("expected Skipped phase, got %s", got.Status.Phase)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if cond == nil || cond.Reason != reasonSystemPaused || !strings.Contains(cond.Message, "active cluster incident") {
		t.Fatalf("expected SystemPaused condition with pause reason, got %+v", cond)
	}
}

func TestV140PreCheckShortCircuitHealthyAndAnomalyEvidenceInjection(t *testing.T) {
	sc := newV140TestScheme(t)
	ns := "ops"

	var healthy atomic.Bool
	healthy.Store(true)
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if healthy.Load() {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(`{"status":"healthy","errors":0}`)); err != nil {
				t.Errorf("write healthy probe: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		if _, err := w.Write([]byte(`{"status":"degraded","errors":42}`)); err != nil {
			t.Errorf("write degraded probe: %v", err)
		}
	}))
	defer probeSrv.Close()

	pol := basePolicy(ns, "pol-precheck")
	pol.Spec.PreChecks = []faberv1alpha1.PreCheckSpec{
		{
			Name: "health-endpoint",
			HTTP: &faberv1alpha1.HTTPPreCheck{
				URL:      probeSrv.URL,
				Method:   "GET",
				PassWhen: "statusCode == 200",
			},
		},
	}

	// Subcase A: Healthy preCheck short-circuits at $0.00 with 0 LLM calls.
	stA := newV140TestStore(t)
	runA := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-pc-healthy", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: "cron",
		},
	}
	clientA := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol.DeepCopy(), runA, baseModelSecret(ns)).
		Build()

	pcEvalA, err := precheck.NewEvaluator(precheck.EvaluatorConfig{
		K8sClient:  clientA,
		HTTPClient: probeSrv.Client(),
	})
	if err != nil {
		t.Fatalf("new precheck evaluator: %v", err)
	}
	mockLLMA := &capturingLLMClient{}
	recA := &RemediationRunReconciler{
		Client:            clientA,
		Scheme:            sc,
		Store:             stA,
		PreCheckEvaluator: pcEvalA,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return mockLLMA, nil
		},
	}

	if _, err := recA.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runA.Name}}); err != nil {
		t.Fatalf("reconcile healthy preCheck run: %v", err)
	}
	if mockLLMA.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls on healthy preCheck, got %d", mockLLMA.calls.Load())
	}
	var gotA faberv1alpha1.RemediationRun
	if err := clientA.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runA.Name}, &gotA); err != nil {
		t.Fatalf("get runA: %v", err)
	}
	if gotA.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded, got %s", gotA.Status.Phase)
	}
	if gotA.Status.PreCheckResult == nil || !gotA.Status.PreCheckResult.Passed || !gotA.Status.PreCheckResult.ShortCircuited {
		t.Fatalf("expected PreCheckResult passed+shortCircuited, got %+v", gotA.Status.PreCheckResult)
	}
	if gotA.Status.Usage == nil || gotA.Status.Usage.CostUSD != "0" {
		t.Fatalf("expected $0 cost on short-circuit, got %+v", gotA.Status.Usage)
	}

	// Subcase B: Failing preCheck wakes LLM and injects compact structured evidence into prompt.
	healthy.Store(false)
	stB := newV140TestStore(t)
	runB := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-pc-anomaly", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: "cron",
		},
	}
	clientB := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol.DeepCopy(), runB, baseModelSecret(ns)).
		Build()

	pcEvalB, err := precheck.NewEvaluator(precheck.EvaluatorConfig{
		K8sClient:  clientB,
		HTTPClient: probeSrv.Client(),
	})
	if err != nil {
		t.Fatalf("new precheck evaluator B: %v", err)
	}
	mockLLMB := &capturingLLMClient{
		responses: []llm.Response{
			{
				Content: `{"action":"noop","summary":"investigated degraded endpoint"}`,
				Usage:   llm.Usage{InputTokens: 50, OutputTokens: 20, CostUSD: 0.002},
			},
		},
	}
	recB := &RemediationRunReconciler{
		Client:            clientB,
		Scheme:            sc,
		Store:             stB,
		PreCheckEvaluator: pcEvalB,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return mockLLMB, nil
		},
	}

	if _, err := recB.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runB.Name}}); err != nil {
		t.Fatalf("reconcile anomaly preCheck run: %v", err)
	}
	if mockLLMB.calls.Load() != 1 {
		t.Fatalf("expected 1 LLM call on preCheck anomaly, got %d", mockLLMB.calls.Load())
	}
	foundEvidence := false
	for _, msg := range mockLLMB.lastRequest.Messages {
		if msg.Role == llm.RoleUser && strings.Contains(msg.Content, "health-endpoint") && strings.Contains(msg.Content, "503") {
			foundEvidence = true
		}
	}
	if !foundEvidence {
		t.Fatalf("expected preCheck anomaly evidence injected into user prompt, messages=%+v", mockLLMB.lastRequest.Messages)
	}
	var gotB faberv1alpha1.RemediationRun
	if err := clientB.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runB.Name}, &gotB); err != nil {
		t.Fatalf("get runB: %v", err)
	}
	if gotB.Status.PreCheckResult == nil || gotB.Status.PreCheckResult.Passed || gotB.Status.PreCheckResult.ShortCircuited {
		t.Fatalf("expected PreCheckResult passed=false shortCircuited=false, got %+v", gotB.Status.PreCheckResult)
	}
}

func TestV140CodeModeOCIAndHTTPFetchControllerWiring(t *testing.T) {
	sc := newV140TestScheme(t)
	ns := "ops"
	st := newV140TestStore(t)

	pol := basePolicy(ns, "pol-tools")
	pol.Spec.Tools.CodeMode = &faberv1alpha1.CodeModeToolConfig{
		Enabled:      true,
		MaxToolCalls: 8,
	}
	pol.Spec.Tools.OCI = &faberv1alpha1.OCIToolConfig{
		Enabled:           true,
		AllowedRegistries: []string{"ghcr.io"},
	}
	pol.Spec.Tools.HTTPFetch = &faberv1alpha1.HTTPFetchToolConfig{
		Enabled:      true,
		AllowedHosts: []string{"api.github.com"},
		MaxBytes:     65536,
	}

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-tools", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: "manual",
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol, run, baseModelSecret(ns)).
		Build()

	mockLLM := &capturingLLMClient{
		responses: []llm.Response{
			{
				Content: `{"action":"noop","summary":"checked tools"}`,
				Usage:   llm.Usage{InputTokens: 20, OutputTokens: 10, CostUSD: 0.001},
			},
		},
	}
	rec := &RemediationRunReconciler{
		Client: k8sClient,
		Scheme: sc,
		Store:  st,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return mockLLM, nil
		},
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile tools run: %v", err)
	}
	hasRunScript := false
	for _, name := range mockLLM.toolNames {
		if name == "run_script" {
			hasRunScript = true
		}
	}
	if !hasRunScript {
		t.Fatalf("expected run_script tool when CodeMode wraps OCI and HTTPFetch tools, got %v", mockLLM.toolNames)
	}
}

func TestV140ActionRouterObserveHITLAITLAndPostCheckDemotion(t *testing.T) {
	sc := newV140TestScheme(t)
	ns := "ops"

	var webhookCalls atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		webhookCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
		if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
			t.Errorf("write webhook response: %v", err)
		}
	}))
	defer webhookSrv.Close()

	var postCheckHealthy atomic.Bool
	postCheckHealthy.Store(true)
	postCheckSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if postCheckHealthy.Load() {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
				t.Errorf("write postcheck healthy response: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		if _, err := w.Write([]byte(`{"ok":false}`)); err != nil {
			t.Errorf("write postcheck unhealthy response: %v", err)
		}
	}))
	defer postCheckSrv.Close()

	webhookSchema := &apiextensionsv1.JSON{Raw: []byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string"},"summary":{"type":"string"}}}`)}

	// 1. Observe / ShadowMode records ShadowPlan and shadow action result with 0 webhook mutations.
	stObserve := newV140TestStore(t)
	apObserve := &faberv1alpha1.ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ap-observe", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.ActionProfileSpec{
			TrustMode: faberv1alpha1.TrustModeObserve,
			Webhook: &faberv1alpha1.WebhookActionConfig{
				Enabled: true,
				URL:     webhookSrv.URL,
			},
		},
	}
	polObserve := basePolicy(ns, "pol-observe")
	polObserve.Spec.ActionProfileRefs = []faberv1alpha1.LocalObjectRef{{Name: apObserve.Name}}
	polObserve.Spec.OutputSchema = webhookSchema
	polObserve.Spec.Routes = []faberv1alpha1.RouteRule{
		{Name: "notify-wh", When: `output.action == "webhook"`, Action: faberv1alpha1.RouteActionWebhook},
	}
	runObserve := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-observe", Namespace: ns, Generation: 1},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: polObserve.Name}, TriggerSource: "manual"},
	}
	clientObserve := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}, &faberv1alpha1.ActionProfile{}, &faberv1alpha1.MaintenancePolicy{}).
		WithObjects(apObserve, polObserve, runObserve, baseModelSecret(ns)).
		Build()

	recObserve := &RemediationRunReconciler{
		Client:                      clientObserve,
		Scheme:                      sc,
		Store:                       stObserve,
		AllowPrivateToolsForTesting: true,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return &capturingLLMClient{
				responses: []llm.Response{{Content: `{"action":"webhook","summary":"would notify pager"}`, Usage: llm.Usage{CostUSD: 0.01}}},
			}, nil
		},
	}
	if _, err := recObserve.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runObserve.Name}}); err != nil {
		t.Fatalf("reconcile observe run: %v", err)
	}
	if webhookCalls.Load() != 0 {
		t.Fatalf("expected 0 webhook calls in Observe mode, got %d", webhookCalls.Load())
	}
	var gotObs faberv1alpha1.RemediationRun
	if err := clientObserve.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runObserve.Name}, &gotObs); err != nil {
		t.Fatalf("get observe run: %v", err)
	}
	if gotObs.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("expected Observe run Succeeded, got %s", gotObs.Status.Phase)
	}
	if gotObs.Status.ShadowPlan == nil || len(gotObs.Status.ShadowPlan.WouldExecute) == 0 {
		t.Fatalf("expected ShadowPlan populated in Observe mode, got %+v", gotObs.Status.ShadowPlan)
	}
	if gotObs.Status.TrustVerdict == nil || gotObs.Status.TrustVerdict.EffectiveMode != faberv1alpha1.TrustModeObserve {
		t.Fatalf("expected TrustVerdict Observe, got %+v", gotObs.Status.TrustVerdict)
	}
	card, err := stObserve.GetShadowScorecard(context.Background(), time.Now().UTC().Add(-24*time.Hour), []string{ns})
	if err != nil {
		t.Fatalf("get shadow scorecard: %v", err)
	}
	if card.ShadowRuns != 1 || card.ProposedActions != 1 {
		t.Fatalf("expected scorecard 1 shadow run and 1 proposed action, got %+v", card)
	}

	// 2. HITL pauses in WaitingApproval, then executes on approval and increments ActionProfile.status.trustStreak.
	stHITL := newV140TestStore(t)
	apHITL := &faberv1alpha1.ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ap-hitl", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.ActionProfileSpec{
			TrustMode: faberv1alpha1.TrustModeHITL,
			Webhook: &faberv1alpha1.WebhookActionConfig{
				Enabled: true,
				URL:     webhookSrv.URL,
			},
		},
	}
	polHITL := basePolicy(ns, "pol-hitl")
	polHITL.Spec.ActionProfileRefs = []faberv1alpha1.LocalObjectRef{{Name: apHITL.Name}}
	polHITL.Spec.OutputSchema = webhookSchema
	polHITL.Spec.Routes = []faberv1alpha1.RouteRule{
		{Name: "wh-hitl", When: `output.action == "webhook"`, Action: faberv1alpha1.RouteActionWebhook},
	}
	runHITL := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-hitl", Namespace: ns, Generation: 1},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: polHITL.Name}, TriggerSource: "manual"},
	}
	clientHITL := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}, &faberv1alpha1.ActionProfile{}, &faberv1alpha1.MaintenancePolicy{}).
		WithObjects(apHITL, polHITL, runHITL, baseModelSecret(ns)).
		Build()

	recHITL := &RemediationRunReconciler{
		Client:                      clientHITL,
		Scheme:                      sc,
		Store:                       stHITL,
		AllowPrivateToolsForTesting: true,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return &capturingLLMClient{
				responses: []llm.Response{{Content: `{"action":"webhook","summary":"needs human approval"}`, Usage: llm.Usage{CostUSD: 0.01}}},
			}, nil
		},
	}
	if _, err := recHITL.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runHITL.Name}}); err != nil {
		t.Fatalf("reconcile HITL run (pause): %v", err)
	}
	var gotHITL faberv1alpha1.RemediationRun
	if err := clientHITL.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runHITL.Name}, &gotHITL); err != nil {
		t.Fatalf("get HITL run: %v", err)
	}
	if gotHITL.Status.Phase != faberv1alpha1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval, got %s", gotHITL.Status.Phase)
	}
	if webhookCalls.Load() != 0 {
		t.Fatalf("expected 0 webhook calls before approval, got %d", webhookCalls.Load())
	}

	// Approve checkpoint and resume reconcile.
	if _, err := stHITL.DecideCheckpoint(context.Background(), gotHITL.Status.TranscriptRef, store.ApprovalDecisionApproved, "jan@example.com", "lgtm", time.Now().UTC()); err != nil {
		t.Fatalf("approve checkpoint: %v", err)
	}
	if _, err := recHITL.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runHITL.Name}}); err != nil {
		t.Fatalf("reconcile HITL run (resume): %v", err)
	}
	if webhookCalls.Load() != 1 {
		t.Fatalf("expected 1 webhook call after approval, got %d", webhookCalls.Load())
	}
	var gotAPHITL faberv1alpha1.ActionProfile
	if err := clientHITL.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: apHITL.Name}, &gotAPHITL); err != nil {
		t.Fatalf("get HITL ActionProfile: %v", err)
	}
	if gotAPHITL.Status.TrustStreak != 1 {
		t.Fatalf("expected ActionProfile trustStreak=1 after HITL approval, got %d", gotAPHITL.Status.TrustStreak)
	}

	// 3. AITL with independent verifier approval succeeds and increments trustStreak;
	//    then PostCheck regression sets DemotedAt and trips policy CircuitOpen.
	stAITL := newV140TestStore(t)
	apAITL := &faberv1alpha1.ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ap-aitl", Namespace: ns, Generation: 1},
		Spec: faberv1alpha1.ActionProfileSpec{
			TrustMode: faberv1alpha1.TrustModeAITL,
			Webhook: &faberv1alpha1.WebhookActionConfig{
				Enabled: true,
				URL:     webhookSrv.URL,
			},
			PostCheck: &faberv1alpha1.PostCheckConfig{
				Enabled:   true,
				Timeout:   &metav1.Duration{Duration: 150 * time.Millisecond},
				OnFailure: faberv1alpha1.PostCheckFailureRollbackAndDemote,
				HTTP: &faberv1alpha1.HTTPPreCheck{
					URL:      postCheckSrv.URL,
					Method:   "GET",
					PassWhen: "status == 200",
				},
			},
		},
	}
	polAITL := basePolicy(ns, "pol-aitl")
	polAITL.Spec.Model.Verifier = "verifier-model"
	polAITL.Spec.ActionProfileRefs = []faberv1alpha1.LocalObjectRef{{Name: apAITL.Name}}
	polAITL.Spec.OutputSchema = webhookSchema
	polAITL.Spec.Routes = []faberv1alpha1.RouteRule{
		{Name: "wh-aitl", When: `output.action == "webhook"`, Action: faberv1alpha1.RouteActionWebhook},
	}
	runAITLPass := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-aitl-pass", Namespace: ns, Generation: 1},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: polAITL.Name}, TriggerSource: "manual"},
	}
	runAITLFail := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-aitl-demote", Namespace: ns, Generation: 1},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: polAITL.Name}, TriggerSource: "manual"},
	}
	clientAITL := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}, &faberv1alpha1.ActionProfile{}, &faberv1alpha1.MaintenancePolicy{}).
		WithObjects(apAITL, polAITL, runAITLPass, runAITLFail, baseModelSecret(ns)).
		Build()

	pcRunner, err := action.NewPostCheckRunner(action.PostCheckRunnerConfig{
		HTTPClient:                     postCheckSrv.Client(),
		AllowPrivateNetworksForTesting: true,
		PollInterval:                   25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new postcheck runner: %v", err)
	}
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("new audit logger: %v", err)
	}
	recAITL := &RemediationRunReconciler{
		Client:                      clientAITL,
		Scheme:                      sc,
		Store:                       stAITL,
		Audit:                       auditLog,
		PostCheckRunner:             pcRunner,
		AllowPrivateToolsForTesting: true,
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return &capturingLLMClient{
				responseFunc: func(_ int, req llm.Request) (*llm.Response, error) {
					if req.Model == "verifier-model" {
						return &llm.Response{
							Content: `{"approved":true,"summary":"looks safe","issues":[]}`,
							Usage:   llm.Usage{CostUSD: 0.005},
						}, nil
					}
					return &llm.Response{
						Content: `{"action":"webhook","summary":"execute aitl webhook"}`,
						Usage:   llm.Usage{CostUSD: 0.01},
					}, nil
				},
			}, nil
		},
	}

	// Healthy PostCheck: AITL succeeds and increments trustStreak.
	postCheckHealthy.Store(true)
	if _, err := recAITL.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runAITLPass.Name}}); err != nil {
		t.Fatalf("reconcile AITL pass run: %v", err)
	}
	var gotAPAITL faberv1alpha1.ActionProfile
	if err := clientAITL.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: apAITL.Name}, &gotAPAITL); err != nil {
		t.Fatalf("get AITL ActionProfile: %v", err)
	}
	if gotAPAITL.Status.TrustStreak != 1 || gotAPAITL.Status.DemotedAt != nil {
		t.Fatalf("expected AITL trustStreak=1 and DemotedAt=nil, got streak=%d demotedAt=%v", gotAPAITL.Status.TrustStreak, gotAPAITL.Status.DemotedAt)
	}

	// Failing PostCheck: demotes ActionProfile (sets DemotedAt) and trips policy CircuitOpen.
	postCheckHealthy.Store(false)
	if _, err := recAITL.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runAITLFail.Name}}); err != nil {
		t.Fatalf("reconcile AITL failing postCheck run: %v", err)
	}
	if err := clientAITL.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: apAITL.Name}, &gotAPAITL); err != nil {
		t.Fatalf("get demoted ActionProfile: %v", err)
	}
	if gotAPAITL.Status.DemotedAt == nil || gotAPAITL.Status.TrustStreak != 0 {
		t.Fatalf("expected ActionProfile demoted with DemotedAt set and streak=0, got demotedAt=%v streak=%d", gotAPAITL.Status.DemotedAt, gotAPAITL.Status.TrustStreak)
	}
	var gotPolAITL faberv1alpha1.MaintenancePolicy
	if err := clientAITL.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: polAITL.Name}, &gotPolAITL); err != nil {
		t.Fatalf("get AITL policy: %v", err)
	}
	cbCond := meta.FindStatusCondition(gotPolAITL.Status.Conditions, conditionTypeCircuitOpen)
	if cbCond == nil || cbCond.Status != metav1.ConditionTrue || cbCond.Reason != "PostCheckFailed" {
		t.Fatalf("expected CircuitOpen=True (PostCheckFailed) on policy, got %+v", cbCond)
	}
	var gotRunFail faberv1alpha1.RemediationRun
	if err := clientAITL.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runAITLFail.Name}, &gotRunFail); err != nil {
		t.Fatalf("get failed postCheck run: %v", err)
	}
	if gotRunFail.Status.PostCheckResult == nil || gotRunFail.Status.PostCheckResult.Passed || !gotRunFail.Status.PostCheckResult.Demoted {
		t.Fatalf("expected PostCheckResult passed=false demoted=true, got %+v", gotRunFail.Status.PostCheckResult)
	}
}
