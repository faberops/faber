package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
)

func TestCorrelatedDispatcherWebhookBurstAndDisabledFastPath(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	tmpl := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "corr-tmpl", Namespace: "faber"},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			Correlation: &faberv1alpha1.CorrelationConfig{
				Enabled:      true,
				Window:       &metav1.Duration{Duration: 5 * time.Second},
				GroupBy:      faberv1alpha1.CorrelationGroupBySignature,
				MaxGroupSize: 10,
			},
		},
	}
	corrPolicy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "app-incidents", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			TemplateRef: &faberv1alpha1.LocalObjectRef{Name: "corr-tmpl"},
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "alerts",
					Webhook: &faberv1alpha1.WebhookTrigger{
						Path:  "/webhooks/corr",
						Input: `{"signature": event.signature, "namespace": event.namespace, "kind": "Pod", "name": event.pod, "summary": event.summary}`,
					},
				},
			},
		},
	}
	directPolicy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "direct-policy", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "direct",
					Webhook: &faberv1alpha1.WebhookTrigger{
						Path:  "/webhooks/direct",
						Input: `{"signature": event.signature}`,
					},
				},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(tmpl, corrPolicy, directPolicy).
		Build()

	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	dispatcher, err := NewCorrelatedDispatcher(CorrelatedDispatcherConfig{
		K8sClient: k8sClient,
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("NewCorrelatedDispatcher: %v", err)
	}
	if !dispatcher.NeedLeaderElection() {
		t.Fatal("expected CorrelatedDispatcher.NeedLeaderElection() == true")
	}

	handler, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient:  k8sClient,
		Metrics:    metrics,
		Correlator: dispatcher,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	handler.SyncPolicy(corrPolicy)
	handler.SyncPolicy(directPolicy)

	// 1. Correlation disabled: immediate 201 Created with zero added latency.
	reqDirect := httptest.NewRequest(http.MethodPost, "/webhooks/direct", bytes.NewBufferString(`{"signature":"oom"}`))
	recDirect := httptest.NewRecorder()
	handler.ServeHTTP(recDirect, reqDirect)
	if recDirect.Code != http.StatusCreated {
		t.Fatalf("direct webhook status = %d, want 201 (%s)", recDirect.Code, recDirect.Body.String())
	}

	// 2. Correlation enabled (inherited from PolicyTemplate): 3 matching burst events collapse into 1 run.
	for _, pod := range []string{"api-1", "api-2", "worker-1"} {
		body := `{"signature":"postgres-connection-refused","namespace":"prod","pod":"` + pod + `","summary":"DB refused"}`
		req := httptest.NewRequest(http.MethodPost, "/webhooks/corr", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("correlated webhook status = %d, want 202 (%s)", rec.Code, rec.Body.String())
		}
	}

	if dispatcher.PendingGroups() != 1 {
		t.Fatalf("PendingGroups = %d, want 1", dispatcher.PendingGroups())
	}
	if err := dispatcher.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	var list faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("List runs: %v", err)
	}

	var corrRuns []faberv1alpha1.RemediationRun
	for _, r := range list.Items {
		if r.Spec.PolicyRef.Name == "app-incidents" {
			corrRuns = append(corrRuns, r)
		}
	}
	if len(corrRuns) != 1 {
		t.Fatalf("expected 1 correlated RemediationRun, got %d", len(corrRuns))
	}

	cr := corrRuns[0]
	if cr.Status.Correlation == nil {
		t.Fatal("expected RemediationRun.status.correlation to be populated")
	}
	if cr.Status.Correlation.GroupBy != faberv1alpha1.CorrelationGroupBySignature {
		t.Fatalf("status.correlation.groupBy = %q, want signature", cr.Status.Correlation.GroupBy)
	}
	if cr.Status.Correlation.AbsorbedCount != 2 {
		t.Fatalf("status.correlation.absorbedCount = %d, want 2", cr.Status.Correlation.AbsorbedCount)
	}
	if len(cr.Status.Correlation.AffectedWorkloads) != 3 {
		t.Fatalf("status.correlation.affectedWorkloads = %v, want 3 workloads", cr.Status.Correlation.AffectedWorkloads)
	}
	if cr.Status.Correlation.WindowStartedAt == nil || cr.Status.Correlation.WindowClosedAt == nil {
		t.Fatalf("expected WindowStartedAt and WindowClosedAt to be set: %+v", cr.Status.Correlation)
	}

	var inputObj map[string]any
	if err := json.Unmarshal(cr.Spec.Input.Raw, &inputObj); err != nil {
		t.Fatalf("unmarshal spec.input: %v", err)
	}
	corrMap, ok := inputObj["correlation"].(map[string]any)
	if !ok {
		t.Fatalf("expected correlation object in spec.input, got %v", inputObj)
	}
	if corrMap["groupId"] != cr.Status.Correlation.GroupID {
		t.Fatalf("spec.input.correlation.groupId = %v, want %s", corrMap["groupId"], cr.Status.Correlation.GroupID)
	}

	if got := testutil.ToFloat64(metrics.CorrelatedEventsTotal.WithLabelValues("app-incidents", "signature")); got != 2 {
		t.Fatalf("CorrelatedEventsTotal = %v, want 2", got)
	}
}

func TestCorrelatedDispatcherK8sWatchAndPollingEmitter(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "watch-corr", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Correlation: &faberv1alpha1.CorrelationConfig{
				Enabled:      true,
				Window:       &metav1.Duration{Duration: 5 * time.Second},
				GroupBy:      faberv1alpha1.CorrelationGroupByNamespace,
				MaxGroupSize: 10,
			},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(policy).
		Build()

	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	dispatcher, err := NewCorrelatedDispatcher(CorrelatedDispatcherConfig{
		K8sClient: k8sClient,
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("NewCorrelatedDispatcher: %v", err)
	}

	// Test K8sWatchManager.createRunForEvent submits to Correlator.
	dynClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)

	watchMgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    restMapper,
		Metrics:       metrics,
		Correlator:    dispatcher,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}

	watchSpec := desiredK8sWatch{
		triggerName: "pod-crash",
		apiVersion:  "v1",
		kind:        "Pod",
		inputExpr:   `{"signature": "CrashLoopBackOff", "namespace": event.metadata.namespace, "name": event.metadata.name}`,
	}
	for _, podName := range []string{"checkout-1", "checkout-2"} {
		obj := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]any{
					"name":      podName,
					"namespace": "apps",
				},
			},
		}
		if err := watchMgr.createRunForEvent(ctx, "faber", "watch-corr", watchSpec, obj, obj.Object); err != nil {
			t.Fatalf("createRunForEvent %s: %v", podName, err)
		}
	}

	// Also submit a polling event into the same namespace group via triggerRunEmitter.
	emitter, err := newTriggerRunEmitter(k8sClient, nil, nil, nil, metrics, nil, nil, nil, nil, dispatcher)
	if err != nil {
		t.Fatalf("newTriggerRunEmitter: %v", err)
	}
	if _, created, err := emitter.emitRun(ctx, "faber", "watch-corr", TriggerSourceLogQuery, "logs", "", map[string]any{
		"signature": "CrashLoopBackOff",
		"namespace": "apps",
		"kind":      "Pod",
		"name":      "billing-1",
	}); err != nil || !created {
		t.Fatalf("emitter.emitRun = (%v, %v), want (true, nil)", created, err)
	}

	if err := dispatcher.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	var list faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected 1 merged RemediationRun across k8s watch + log query, got %d", len(list.Items))
	}
	if list.Items[0].Status.Correlation == nil || list.Items[0].Status.Correlation.AbsorbedCount != 2 {
		t.Fatalf("unexpected correlation status: %+v", list.Items[0].Status.Correlation)
	}
	if got := testutil.ToFloat64(metrics.CorrelatedEventsTotal.WithLabelValues("watch-corr", "namespace")); got != 2 {
		t.Fatalf("CorrelatedEventsTotal = %v, want 2", got)
	}
}
