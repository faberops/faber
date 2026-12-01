package precheck

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/trigger"
)

func newDynamicTestClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
		{Version: "v1", Resource: "pods"}:                       "PodList",
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)
}

func makeUnstructuredDeployment(ns, name string, labels map[string]string, replicas, readyReplicas int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
				"labels":    toAnyMap(labels),
			},
			"spec": map[string]any{
				"replicas": replicas,
			},
			"status": map[string]any{
				"replicas":      replicas,
				"readyReplicas": readyReplicas,
			},
		},
	}
}

func toAnyMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func writeTestBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func TestEvaluator_AllPassShortCircuitAndAnomalyEvidence(t *testing.T) {
	ctx := context.Background()

	coreScheme := runtime.NewScheme()
	if err := corev1.AddToScheme(coreScheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	authSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-auth", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("probe-secret-123")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(coreScheme).WithObjects(authSecret).Build()

	var httpAuthSeen string
	httpHealthy := true
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpAuthSeen = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		if httpHealthy {
			w.WriteHeader(http.StatusOK)
			writeTestBody(t, w, `{"status":"ok","db":"connected"}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		writeTestBody(t, w, `{"status":"degraded","db":"pool_exhausted"}`)
	}))
	defer httpSrv.Close()

	promValue := "0.01"
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeTestBody(t, w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"service":"checkout"},"value":[1764525600,"`+promValue+`"]}]}}`)
	}))
	defer promSrv.Close()

	healthyDeploy := makeUnstructuredDeployment("apps", "checkout", map[string]string{"app": "checkout"}, 2, 2)
	dynClient := newDynamicTestClient(healthyDeploy)

	eval, err := NewEvaluator(EvaluatorConfig{
		K8sClient:       k8sClient,
		DynamicClient:   dynClient,
		WatchNamespaces: []string{"apps", "faber"},
	})
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	// Empty preChecks must NOT short-circuit.
	emptyRes, err := eval.Evaluate(ctx, "faber", nil)
	if err != nil {
		t.Fatalf("Evaluate empty: %v", err)
	}
	if emptyRes.Passed {
		t.Fatalf("expected Passed=false when no preChecks are configured")
	}

	checks := []faberv1alpha1.PreCheckSpec{
		{
			Name: "deploy-ready",
			Kubernetes: &faberv1alpha1.K8sPreCheck{
				APIVersion:    "apps/v1",
				Kind:          "Deployment",
				Namespace:     "apps",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "checkout"}},
				PassWhen:      `count == 1 && items[0].status.readyReplicas == items[0].spec.replicas`,
			},
		},
		{
			Name: "api-healthz",
			HTTP: &faberv1alpha1.HTTPPreCheck{
				URL:           httpSrv.URL + "/healthz",
				AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "probe-auth", Key: "token"},
				PassWhen:      `statusCode == 200 && json.status == "ok"`,
			},
		},
		{
			Name: "error-rate-low",
			Prometheus: &faberv1alpha1.PrometheusPreCheck{
				URL:      promSrv.URL,
				Query:    `rate(http_errors_total[5m])`,
				PassWhen: `count > 0 && value < 0.05`,
			},
		},
	}

	// All 3 healthy -> Passed=true ($0 short-circuit).
	res, err := eval.Evaluate(ctx, "faber", checks)
	if err != nil {
		t.Fatalf("Evaluate healthy: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected all preChecks to pass, got %+v", res)
	}
	if len(res.Checks) != 3 {
		t.Fatalf("Checks len = %d, want 3", len(res.Checks))
	}
	if len(res.Evidence) != 0 {
		t.Fatalf("expected empty Evidence on healthy short-circuit, got %+v", res.Evidence)
	}
	if httpAuthSeen != "Bearer probe-secret-123" {
		t.Fatalf("HTTP Authorization = %q, want Bearer probe-secret-123", httpAuthSeen)
	}

	// Flip HTTP + Prometheus to degraded + Deployment to 0/2 ready -> Passed=false with structured Evidence.
	degradedDeploy := makeUnstructuredDeployment("apps", "checkout", map[string]string{"app": "checkout"}, 2, 0)
	degradedEval, err := NewEvaluator(EvaluatorConfig{
		K8sClient:       k8sClient,
		DynamicClient:   newDynamicTestClient(degradedDeploy),
		WatchNamespaces: []string{"apps", "faber"},
	})
	if err != nil {
		t.Fatalf("NewEvaluator degraded: %v", err)
	}
	httpHealthy = false
	promValue = "0.42"

	anomRes, err := degradedEval.Evaluate(ctx, "faber", checks)
	if err != nil {
		t.Fatalf("Evaluate anomaly: %v", err)
	}
	if anomRes.Passed {
		t.Fatalf("expected Passed=false on anomaly, got %+v", anomRes)
	}
	if len(anomRes.Evidence) != 3 {
		t.Fatalf("expected 3 failing checks in Evidence, got %+v", anomRes.Evidence)
	}
	k8sEv, ok := anomRes.Evidence["deploy-ready"].(map[string]any)
	if !ok || k8sEv["kind"] != CheckKindKubernetes {
		t.Fatalf("unexpected k8s evidence: %+v", anomRes.Evidence["deploy-ready"])
	}
	httpEv, ok := anomRes.Evidence["api-healthz"].(map[string]any)
	if !ok || httpEv["statusCode"] != http.StatusServiceUnavailable {
		t.Fatalf("unexpected http evidence: %+v", anomRes.Evidence["api-healthz"])
	}
	promEv, ok := anomRes.Evidence["error-rate-low"].(map[string]any)
	if !ok || promEv["value"] != 0.42 {
		t.Fatalf("unexpected prometheus evidence: %+v", anomRes.Evidence["error-rate-low"])
	}
}

func TestEvaluator_SecurityGuardsPlainTextAndProbeFailures(t *testing.T) {
	ctx := context.Background()

	eval, err := NewEvaluator(EvaluatorConfig{
		DynamicClient:   newDynamicTestClient(),
		WatchNamespaces: []string{"apps"},
	})
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	// Core v1 Secret must be unconditionally rejected.
	_, err = eval.Evaluate(ctx, "apps", []faberv1alpha1.PreCheckSpec{{
		Name: "secret-read",
		Kubernetes: &faberv1alpha1.K8sPreCheck{
			APIVersion: "v1",
			Kind:       "Secret",
			Namespace:  "apps",
			PassWhen:   `count == 0`,
		},
	}})
	if err == nil {
		t.Fatal("expected error when preCheck attempts to inspect core v1 Secret")
	}

	// Unwatched namespace must return NamespaceNotWatchedError.
	_, err = eval.Evaluate(ctx, "apps", []faberv1alpha1.PreCheckSpec{{
		Name: "unwatched-ns",
		Kubernetes: &faberv1alpha1.K8sPreCheck{
			APIVersion: "v1",
			Kind:       "Pod",
			Namespace:  "kube-system",
			PassWhen:   `count == 0`,
		},
	}})
	var nsErr *trigger.NamespaceNotWatchedError
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError, got %v", err)
	}

	// Plain-text HTTP body (non-JSON) works cleanly with statusCode and body.
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		writeTestBody(t, w, "ok")
	}))
	defer plainSrv.Close()

	plainRes, err := eval.Evaluate(ctx, "apps", []faberv1alpha1.PreCheckSpec{{
		Name: "plain-health",
		HTTP: &faberv1alpha1.HTTPPreCheck{
			URL:      plainSrv.URL,
			PassWhen: `statusCode == 200 && body == "ok"`,
		},
	}})
	if err != nil || !plainRes.Passed {
		t.Fatalf("plain-text HTTP preCheck failed: res=%+v err=%v", plainRes, err)
	}

	// Closed HTTP server fails closed as Passed=false with error evidence.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	deadRes, err := eval.Evaluate(ctx, "apps", []faberv1alpha1.PreCheckSpec{{
		Name: "dead-endpoint",
		HTTP: &faberv1alpha1.HTTPPreCheck{
			URL:      deadURL,
			PassWhen: `statusCode == 200`,
		},
	}})
	if err != nil {
		t.Fatalf("expected connection error to produce failed CheckOutcome, got err=%v", err)
	}
	if deadRes.Passed || len(deadRes.Checks) != 1 || deadRes.Checks[0].Error == "" {
		t.Fatalf("expected failed outcome with error evidence for dead endpoint, got %+v", deadRes)
	}

	// Concurrent evaluation under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, evalErr := eval.Evaluate(ctx, "apps", []faberv1alpha1.PreCheckSpec{{
				Name: "plain-health",
				HTTP: &faberv1alpha1.HTTPPreCheck{
					URL:      plainSrv.URL,
					PassWhen: `statusCode == 200 && body == "ok"`,
				},
			}})
			if evalErr != nil || !r.Passed {
				t.Errorf("concurrent evaluate failed: res=%+v err=%v", r, evalErr)
			}
		}()
	}
	wg.Wait()
}
