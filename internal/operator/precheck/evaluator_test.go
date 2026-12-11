package precheck

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/trigger"
)

func newDynamicTestClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
		{Version: "v1", Resource: "pods"}:                       "PodList",
		{Version: "v1", Resource: "secrets"}:                    "SecretList",
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)
}

func TestPreCheckHTTPClientRejectsHTTPSDowngrade(t *testing.T) {
	client := newPreCheckHTTPClient(time.Second)
	previous := httptest.NewRequest(http.MethodGet, "https://connector.example:443/health", nil)
	next := httptest.NewRequest(http.MethodGet, "http://connector.example:443/health", nil)
	if err := client.CheckRedirect(next, []*http.Request{previous}); err == nil {
		t.Fatal("redirect from HTTPS to HTTP was accepted")
	}
}

func TestEvaluatorRejectsCoreSecrets(t *testing.T) {
	dynamicClient := newDynamicTestClient()
	eval, err := NewEvaluator(EvaluatorConfig{DynamicClient: dynamicClient})
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v1", "/v1", " V1 ", ""} {
		for _, kind := range []string{"Secret", " Secrets "} {
			checks := []faberv1beta1.PlaybookPreCheck{{Name: "secret-read", Kubernetes: &faberv1beta1.K8sPreCheck{
				APIVersion: version, Kind: kind, PassWhen: `count == 0`,
			}}}
			if err := eval.ValidatePreChecks(checks); !errors.Is(err, errCoreSecretResource) {
				t.Errorf("ValidatePreChecks(%q, %q) = %v, want Secret denial", version, kind, err)
			}
			if _, err := eval.Evaluate(t.Context(), "apps", checks, nil); !errors.Is(err, errCoreSecretResource) {
				t.Errorf("Evaluate(%q, %q) = %v, want Secret denial", version, kind, err)
			}
		}
	}
	if actions := dynamicClient.Actions(); len(actions) != 0 {
		t.Fatalf("denied checks sent %d Kubernetes requests", len(actions))
	}
	if err := eval.ValidatePreChecks([]faberv1beta1.PlaybookPreCheck{{Name: "grouped-secret", Kubernetes: &faberv1beta1.K8sPreCheck{
		APIVersion: "example.org/v1", Kind: "Secret", PassWhen: `count == 0`,
	}}}); err != nil {
		t.Fatalf("non-core Secret was rejected: %v", err)
	}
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

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1: %v", err)
	}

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

	authSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-auth", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("probe-secret-123")},
	}
	httpConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "api-probe", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeWebhook,
			URL:       httpSrv.URL,
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "probe-auth", Key: "token"},
		},
	}
	promConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "prom", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:    faberv1beta1.ConnectorTypePrometheus,
			URL:     promSrv.URL,
			Default: true,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(authSecret, httpConn, promConn).Build()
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

	emptyRes, err := eval.Evaluate(ctx, "faber", nil, nil)
	if err != nil {
		t.Fatalf("Evaluate empty: %v", err)
	}
	if emptyRes.Passed {
		t.Fatalf("expected Passed=false when no preChecks are configured")
	}

	checks := []faberv1beta1.PlaybookPreCheck{
		{
			Name: "deploy-ready",
			Kubernetes: &faberv1beta1.K8sPreCheck{
				APIVersion:    "apps/v1",
				Kind:          "Deployment",
				Namespace:     "apps",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "checkout"}},
				PassWhen:      `count == 1 && items[0].status.readyReplicas == items[0].spec.replicas`,
			},
		},
		{
			Name: "api-healthz",
			Connector: &faberv1beta1.ConnectorPreCheck{
				ConnectorType: faberv1beta1.ConnectorTypeWebhook,
				ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: "api-probe"},
				Query:         "/healthz",
				PassWhen:      `statusCode == 200 && json.status == "ok"`,
			},
		},
		{
			Name: "error-rate-low",
			Connector: &faberv1beta1.ConnectorPreCheck{
				ConnectorType: faberv1beta1.ConnectorTypePrometheus,
				Query:         `rate(http_errors_total[5m])`,
				PassWhen:      `count > 0 && value < 0.05`,
			},
		},
	}

	res, err := eval.Evaluate(ctx, "faber", checks, nil)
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

	anomRes, err := degradedEval.Evaluate(ctx, "faber", checks, nil)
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

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1: %v", err)
	}

	var plainRequests atomic.Int32
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainRequests.Add(1)
		w.WriteHeader(http.StatusOK)
		writeTestBody(t, w, "ok")
	}))
	defer plainSrv.Close()

	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	plainConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "apps"},
		Spec:       faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeWebhook, URL: plainSrv.URL},
	}
	deadConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "dead", Namespace: "apps"},
		Spec:       faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeWebhook, URL: deadURL},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(plainConn, deadConn).Build()
	eval, err := NewEvaluator(EvaluatorConfig{
		K8sClient:       k8sClient,
		DynamicClient:   newDynamicTestClient(),
		WatchNamespaces: []string{"apps"},
	})
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	// Unwatched namespace must return NamespaceNotWatchedError.
	_, err = eval.Evaluate(ctx, "apps", []faberv1beta1.PlaybookPreCheck{{
		Name: "unwatched-ns",
		Kubernetes: &faberv1beta1.K8sPreCheck{
			APIVersion: "v1",
			Kind:       "Pod",
			Namespace:  "kube-system",
			PassWhen:   `count == 0`,
		},
	}}, nil)
	var nsErr *trigger.NamespaceNotWatchedError
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError, got %v", err)
	}

	plainRes, err := eval.Evaluate(ctx, "apps", []faberv1beta1.PlaybookPreCheck{{
		Name: "plain-health",
		Connector: &faberv1beta1.ConnectorPreCheck{
			ConnectorType: faberv1beta1.ConnectorTypeWebhook,
			ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: "plain"},
			Query:         "/",
			PassWhen:      `statusCode == 200 && body == "ok"`,
		},
	}}, nil)
	if err != nil || !plainRes.Passed {
		t.Fatalf("plain-text HTTP preCheck failed: res=%+v err=%v", plainRes, err)
	}

	for _, query := range []string{plainSrv.URL + "/health", "//" + strings.TrimPrefix(plainSrv.URL, "http://") + "/health"} {
		checks := []faberv1beta1.PlaybookPreCheck{{Name: "health", Connector: &faberv1beta1.ConnectorPreCheck{
			ConnectorType: faberv1beta1.ConnectorTypeWebhook, ConnectorRef: &faberv1beta1.LocalObjectRef{Name: "dead"},
			Query: query, PassWhen: `statusCode == 200`,
		}}}
		if _, err := eval.Evaluate(ctx, "apps", checks, nil); err == nil {
			t.Errorf("Evaluate accepted a query naming another origin: %q", query)
		}
	}

	if got := plainRequests.Load(); got != 1 {
		t.Errorf("HTTP query overrides reached the unrelated origin: got %d requests, want 1", got)
	}

	deadRes, err := eval.Evaluate(ctx, "apps", []faberv1beta1.PlaybookPreCheck{{
		Name: "dead-endpoint",
		Connector: &faberv1beta1.ConnectorPreCheck{
			ConnectorType: faberv1beta1.ConnectorTypeWebhook,
			ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: "dead"},
			Query:         "/",
			PassWhen:      `statusCode == 200`,
		},
	}}, nil)
	if err != nil {
		t.Fatalf("expected connection error to produce failed CheckOutcome, got err=%v", err)
	}
	if deadRes.Passed || len(deadRes.Checks) != 1 || deadRes.Checks[0].Error == "" {
		t.Fatalf("expected failed outcome with error evidence for dead endpoint, got %+v", deadRes)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, evalErr := eval.Evaluate(ctx, "apps", []faberv1beta1.PlaybookPreCheck{{
				Name: "plain-health",
				Connector: &faberv1beta1.ConnectorPreCheck{
					ConnectorType: faberv1beta1.ConnectorTypeWebhook,
					ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: "plain"},
					Query:         "/",
					PassWhen:      `statusCode == 200 && body == "ok"`,
				},
			}}, nil)
			if evalErr != nil || !r.Passed {
				t.Errorf("concurrent evaluate failed: res=%+v err=%v", r, evalErr)
			}
		}()
	}
	wg.Wait()
}
