package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/faberops/faber/internal/catalog"
)

func opsAPI(t *testing.T, connectorsReady bool, paused bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode: %v", err)
		}
	}
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"status": "ok", "version": "v2.0.0-test"})
	})
	mux.HandleFunc("GET /api/v1/whoami", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"authMode": "none", "authenticated": false, "uiEnabled": true})
	})
	mux.HandleFunc("GET /api/v1/system/pause", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"paused": paused, "actor": "jan", "reason": "change freeze"})
	})
	mux.HandleFunc("GET /api/v1/connectors", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"items": []map[string]any{
			{"name": "llm", "namespace": "faber", "type": "llm", "ready": true, "spec": map[string]any{"url": "http://litellm.ai.svc:4000"}},
			{"name": "slack", "namespace": "faber", "type": "slack", "ready": connectorsReady, "spec": map[string]any{"url": "https://slack.com/api"}},
		}})
	})
	mux.HandleFunc("GET /api/v1/policies", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"items": []map[string]any{{"name": "oomkill", "namespace": "faber", "spec": map[string]any{"suspended": false}}}, "count": 1})
	})
	mux.HandleFunc("GET /api/v1/overview", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"activeRuns": 2, "runs30d": map[string]any{"total": 28, "byPhase": map[string]int{"Succeeded": 24, "Failed": 1, "WaitingApproval": 1}}})
	})
	mux.HandleFunc("GET /api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("policy") != "oomkill" {
			t.Errorf("observe did not pass --automation as policy: %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload := `{"trustDecision":{"effective":"HITL","reason":"TrustPolicy ceiling"},"evidence":{"verdictDigest":"sha256:9f3a81c0"},"phase":"WaitingApproval"}`
		ev, err := json.Marshal(map[string]any{"id": 7, "runId": "frun-8c1a", "policyName": "oomkill", "type": "run.waiting_approval", "payloadJson": payload})
		if err != nil {
			t.Errorf("marshal event: %v", err)
			return
		}
		if _, err := fmt.Fprintf(w, "id: 7\nevent: run.waiting_approval\ndata: %s\n\n", ev); err != nil {
			t.Errorf("write sse event: %v", err)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func healthyKube() kubernetes.Interface {
	replicas := int32(1)
	objs := []runtime.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "faber", Namespace: "faber", Labels: map[string]string{"app.kubernetes.io/name": "faber"}},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
		&networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "faber-operator", Namespace: "faber"},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "faber"}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{}, {}},
			},
		},
	}
	cs := k8sfake.NewClientset(objs...)
	cs.Resources = []*metav1.APIResourceList{{GroupVersion: faberAPIGroupVersion}}
	for _, r := range faberCRDResources[:6] {
		cs.Resources[0].APIResources = append(cs.Resources[0].APIResources, metav1.APIResource{Name: r})
	}
	if fd, ok := cs.Discovery().(*fakediscovery.FakeDiscovery); ok {
		fd.Resources = cs.Resources
	}
	cs.PrependReactor("create", "subjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	return cs
}

func TestStatusEmptyAutomationsRecommendsBundledPlaybook(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := json.NewEncoder(w).Encode(map[string]any{"status": "ok", "items": []any{}}); err != nil {
			t.Errorf("encode: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := NewClient(ClientConfig{ServerURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	report := collectStatus(t.Context(), client, Options{KubeClient: func(context.Context) (kubernetes.Interface, error) {
		return healthyKube(), nil
	}}, "faber", "")
	for _, check := range report.Checks {
		if check.Name != "automations" {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(check.Hint, "install one with faberctl catalog install "), " --apply")
		if _, ok := catalog.EmbeddedCoreCatalog().Get(id); !ok {
			t.Fatalf("status recommends an unbundled playbook: %q", check.Hint)
		}
		return
	}
	t.Fatal("no automations check in status")
}

func TestStatusReportsSubsystemsAndFailsOnNotReadyWait(t *testing.T) {
	srv := opsAPI(t, false, true)
	var out, errOut bytes.Buffer
	kube := healthyKube()
	err := Run(context.Background(), []string{"--server", srv.URL, "status"}, Options{
		Stdout: &out, Stderr: &errOut,
		EnvLookup:  func(string) (string, bool) { return "", false },
		KubeClient: func(context.Context) (kubernetes.Interface, error) { return kube, nil },
	})
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{"controller", "v2.0.0-test", "1 of 1 controller replicas ready", "PAUSED", "change freeze", "1 of 2 ready, not ready: faber/slack", "kubectl -n faber describe fconn slack", "1 configured, 0 suspended", "2 active, 1 awaiting approval"} {
		if !strings.Contains(text, want) {
			t.Errorf("status output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\x1b[") {
		t.Errorf("status wrote ANSI color to a non-TTY writer")
	}

	out.Reset()
	err = Run(context.Background(), []string{"--server", srv.URL, "status", "-o", "json", "--wait", "--wait-duration", "50ms", "--interval", "10ms"}, Options{
		Stdout: &out, Stderr: &errOut,
		EnvLookup:  func(string) (string, bool) { return "", false },
		KubeClient: func(context.Context) (kubernetes.Interface, error) { return kube, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("expected --wait timeout with a not ready Connector, got %v", err)
	}
	var report HealthReport
	if jerr := json.Unmarshal(out.Bytes(), &report); jerr != nil {
		t.Fatalf("status -o json is not JSON: %v\n%s", jerr, out.String())
	}
	if report.Autonomy != "PAUSED" || report.check("connectors").Level != LevelWarn {
		t.Fatalf("unexpected json report: %+v", report)
	}
}

func TestDoctorFlagsMissingCRDAndSandbox(t *testing.T) {
	srv := opsAPI(t, true, false)
	var out, errOut bytes.Buffer
	kube := healthyKube()
	err := Run(context.Background(), []string{"--server", srv.URL, "doctor"}, Options{
		Stdout: &out, Stderr: &errOut,
		EnvLookup:  func(string) (string, bool) { return "", false },
		KubeClient: func(context.Context) (kubernetes.Interface, error) { return kube, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "1 of") {
		t.Fatalf("expected one failing doctor check, got %v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{"6 of 7 faberops.dev/v1beta1 kinds installed, missing trustpolicies", "kubectl apply --server-side -f charts/faber/crds/", "can reconcile all 5 probed verbs", "agent-sandbox not installed", "no default-deny egress for sandbox pods", "2 declared egress hosts"} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor output missing %q:\n%s", want, text)
		}
	}
}

func TestObserveStreamsTrustAndVerdict(t *testing.T) {
	srv := opsAPI(t, true, false)
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"--server", srv.URL, "observe", "--automation", "oomkill", "--once"}, Options{
		Stdout: &out, Stderr: &errOut,
		EnvLookup: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	line := out.String()
	for _, want := range []string{"run.waiting_approval", "frun-8c1a", "oomkill", "trust HITL", "(TrustPolicy ceiling)", "verdict sha256:9f3a81c0"} {
		if !strings.Contains(line, want) {
			t.Errorf("observe line missing %q: %s", want, line)
		}
	}
}

func TestProbaAliasPortForwardsAndPrintsURL(t *testing.T) {
	for _, cmd := range []string{"proba", "ui"} {
		var out bytes.Buffer
		var got PortForwardRequest
		err := Run(context.Background(), []string{cmd, "--namespace", "ops", "-o", "json"}, Options{
			Stdout: &out, Stderr: &out,
			EnvLookup: func(string) (string, bool) { return "", false },
			PortForward: func(_ context.Context, req PortForwardRequest, ready func(string) error) error {
				got = req
				return ready(fmt.Sprintf("http://127.0.0.1:%d", req.LocalPort))
			},
		})
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if got.Namespace != "ops" || got.Service != "faber-proba" || got.LocalPort != 8090 || got.RemotePort != 80 {
			t.Fatalf("%s: unexpected port-forward request %+v", cmd, got)
		}
		if !strings.Contains(out.String(), `"url": "http://127.0.0.1:8090"`) {
			t.Fatalf("%s: unexpected output %s", cmd, out.String())
		}
	}
}

func TestPaletteHonorsNoColor(t *testing.T) {
	if newPalette(&bytes.Buffer{}, func(string) (string, bool) { return "", false }).on {
		t.Fatalf("palette must stay off for non-TTY writers")
	}
	p := palette{on: true}
	if got := p.level(LevelWarn); !strings.Contains(got, "WARN") || !strings.HasPrefix(got, ansiYellow) {
		t.Fatalf("unexpected colored level %q", got)
	}
	if newPalette(nil, func(k string) (string, bool) { return "1", k == "NO_COLOR" }).on {
		t.Fatalf("NO_COLOR must disable color")
	}
}
