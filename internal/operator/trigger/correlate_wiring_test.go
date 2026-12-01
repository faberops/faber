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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/correlate"
)

func TestCorrelatedDispatcherWebhookBurstAndDisabledFastPath(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	corrPB := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "corr-pb", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Diagnose correlated alert",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "alerts",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:  "/webhooks/corr",
						Input: `{"signature": event.signature, "namespace": event.namespace, "kind": "Pod", "name": event.pod, "summary": event.summary}`,
					},
				},
			},
		},
	}
	corrAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "app-incidents", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "corr-pb"},
			Overrides: &faberv1beta1.AutomationOverrides{
				Correlation: &faberv1beta1.CorrelationConfig{
					Enabled:      true,
					Window:       &metav1.Duration{Duration: 5 * time.Second},
					GroupBy:      correlate.GroupBySignature,
					MaxGroupSize: 10,
				},
			},
		},
	}
	directPB := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "direct-pb", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Diagnose direct alert",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "direct",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:  "/webhooks/direct",
						Input: `{"signature": event.signature}`,
					},
				},
			},
		},
	}
	directAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "direct-auto", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "direct-pb"},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(corrPB, corrAuto, directPB, directAuto).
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
	handler.SyncAutomation(ctx, corrAuto, corrPB)
	handler.SyncAutomation(ctx, directAuto, directPB)

	// 1. Correlation disabled: immediate 201 Created.
	reqDirect := httptest.NewRequest(http.MethodPost, "/webhooks/direct", bytes.NewBufferString(`{"signature":"oom"}`))
	recDirect := httptest.NewRecorder()
	handler.ServeHTTP(recDirect, reqDirect)
	if recDirect.Code != http.StatusCreated {
		t.Fatalf("direct webhook status = %d, want 201 (%s)", recDirect.Code, recDirect.Body.String())
	}

	// 2. Correlation enabled: 3 matching burst events collapse into 1 run.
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

	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("List runs: %v", err)
	}

	var corrRuns []faberv1beta1.AutomationRun
	for _, r := range list.Items {
		if r.Spec.AutomationRef.Name == "app-incidents" {
			corrRuns = append(corrRuns, r)
		}
	}
	if len(corrRuns) != 1 {
		t.Fatalf("expected 1 correlated AutomationRun, got %d", len(corrRuns))
	}

	cr := corrRuns[0]
	if cr.Annotations[AnnotationCorrelationGroupBy] != correlate.GroupBySignature {
		t.Fatalf("correlation groupBy annotation = %q, want signature", cr.Annotations[AnnotationCorrelationGroupBy])
	}
	if cr.Annotations[AnnotationCorrelationAbsorbed] != "2" {
		t.Fatalf("correlation absorbed annotation = %q, want 2", cr.Annotations[AnnotationCorrelationAbsorbed])
	}

	var inputObj map[string]any
	if err := json.Unmarshal(cr.Spec.Input.Raw, &inputObj); err != nil {
		t.Fatalf("unmarshal spec.input: %v", err)
	}
	corrMap, ok := inputObj["correlation"].(map[string]any)
	if !ok {
		t.Fatalf("expected correlation object in spec.input, got %v", inputObj)
	}
	if corrMap["groupId"] != cr.Annotations[AnnotationCorrelationGroupID] {
		t.Fatalf("spec.input.correlation.groupId = %v, want %s", corrMap["groupId"], cr.Annotations[AnnotationCorrelationGroupID])
	}

	if got := testutil.ToFloat64(metrics.CorrelatedEventsTotal.WithLabelValues("app-incidents", "signature")); got != 2 {
		t.Fatalf("CorrelatedEventsTotal = %v, want 2", got)
	}
}

func TestCorrelatedDispatcherK8sWatchAndPollingEmitter(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "watch-pb", Namespace: "faber"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Investigate pod crash"},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "watch-corr", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "watch-pb"},
			Overrides: &faberv1beta1.AutomationOverrides{
				Correlation: &faberv1beta1.CorrelationConfig{
					Enabled:      true,
					Window:       &metav1.Duration{Duration: 5 * time.Second},
					GroupBy:      correlate.GroupByNamespace,
					MaxGroupSize: 10,
				},
			},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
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

	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected 1 merged AutomationRun across k8s watch + log query, got %d", len(list.Items))
	}
	if list.Items[0].Annotations[AnnotationCorrelationAbsorbed] != "2" {
		t.Fatalf("unexpected correlation absorbed annotation: %+v", list.Items[0].Annotations)
	}
	if got := testutil.ToFloat64(metrics.CorrelatedEventsTotal.WithLabelValues("watch-corr", "namespace")); got != 2 {
		t.Fatalf("CorrelatedEventsTotal = %v, want 2", got)
	}
}
