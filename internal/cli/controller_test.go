package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes"
)

func TestControllerAutoConnect(t *testing.T) {
	ops := opsAPI(t, true, false)
	scorecard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/scorecard" || r.URL.Query().Get("namespace") != "sandbox" {
			t.Errorf("unexpected scorecard request: %s", r.URL)
		}
		if _, err := fmt.Fprint(w, `{"shadowRuns":5}`); err != nil {
			t.Errorf("write scorecard: %v", err)
		}
	}))
	t.Cleanup(scorecard.Close)

	for _, tc := range []struct {
		name      string
		args      []string
		namespace string
		context   string
		url       string
		output    string
		wantError string
	}{
		{"status defaults", []string{"status"}, "faber", "", ops.URL, "v2.0.0-test", ""},
		{"doctor context", []string{"doctor", "--context", "isolated", "--namespace", "sandbox"}, "sandbox", "isolated", ops.URL, "GET /api/v1/health ok", "doctor: 1 of"},
		{"scorecard context", []string{"scorecard", "--context", "isolated", "--namespace", "sandbox", "-o", "json"}, "sandbox", "isolated", scorecard.URL, `"shadowRuns": 5`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			var forwarded bool
			err := Run(context.Background(), tc.args, Options{
				Stdout: &out, Stderr: &out,
				EnvLookup:  func(string) (string, bool) { return "", false },
				KubeClient: func(context.Context) (kubernetes.Interface, error) { return healthyKube(), nil },
				PortForward: func(ctx context.Context, req PortForwardRequest, ready func(string) error) error {
					forwarded = true
					want := PortForwardRequest{Kubectl: "kubectl", Context: tc.context, Namespace: tc.namespace, Service: "faber", RemotePort: 8080}
					if req != want {
						t.Errorf("forward request = %+v, want %+v", req, want)
					}
					err := ready(tc.url)
					if ctx.Err() == nil {
						t.Error("forward still open after command")
					}
					return err
				},
			})
			if (tc.wantError == "" && err != nil) || (tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError))) {
				t.Fatalf("unexpected error: %v", err)
			}
			if !forwarded || !strings.Contains(out.String(), tc.output) {
				t.Errorf("forwarded = %t, output = %s", forwarded, &out)
			}
		})
	}
}

func TestControllerAutoConnectDailyCommands(t *testing.T) {
	mockServer, mock := newMockFaberAPI(t)
	mock.mu.Lock()
	mock.sseEvents = []string{"id: 1\nevent: run.updated\ndata: {\"id\":1,\"runId\":\"run-w1\",\"type\":\"run.updated\",\"payloadJson\":\"{\\\"phase\\\":\\\"Succeeded\\\"}\"}\n\n"}
	mock.mu.Unlock()
	for _, tc := range []struct {
		args []string
		path string
		body string
		want string
	}{
		{[]string{"version"}, "/api/v1/health", `{"status":"ok","version":"connected"}`, "connected"},
		{[]string{"overview"}, "/api/v1/overview", `{"activeRuns":1337}`, "1337"},
		{[]string{"audit", "export", "--namespace", "tenant", "--since", "168h"}, "/api/v1/audit", "{\"runId\":\"run-1\"}\n", "run-1"},
		{[]string{"memory", "list"}, "/api/v1/memory", `{"entries":[{"id":"0123456789ab-full-id","summary":"a memory"}]}`, "0123456789ab-full-id"},
		{[]string{"upgrades", "list"}, "/api/v1/upgrades", `{"items":[]}`, "Upgrades summary"},
		{[]string{"runs", "watch", "run-w1"}, "", "", "run.updated"},
		{[]string{"observe", "--run", "run-w1", "--once"}, "", "", "run.updated"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			endpoint := mockServer.URL
			if tc.path != "" {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != tc.path {
						t.Errorf("request path = %q, want %q", r.URL.Path, tc.path)
					}
					if tc.path == "/api/v1/audit" && r.URL.Query().Get("namespace") != "tenant" {
						t.Errorf("audit lost tenant filter: %s", r.URL)
					}
					w.Header().Set("Content-Type", "application/json")
					if _, err := io.WriteString(w, tc.body); err != nil {
						t.Errorf("write response: %v", err)
					}
				}))
				t.Cleanup(srv.Close)
				endpoint = srv.URL
			}
			var out bytes.Buffer
			forwardCalls := 0
			args := append([]string{"--controller-namespace", "controller", "--kube-context", "test-context"}, tc.args...)
			err := Run(t.Context(), args, Options{
				Stdout: &out, Stderr: io.Discard,
				EnvLookup: func(string) (string, bool) { return "", false },
				PortForward: func(ctx context.Context, req PortForwardRequest, ready func(string) error) error {
					forwardCalls++
					if req.Namespace != "controller" || req.Context != "test-context" {
						t.Errorf("wrong controller target: %+v", req)
					}
					err := ready(endpoint)
					if ctx.Err() == nil {
						t.Error("port-forward still open after command")
					}
					return err
				},
			})
			if err != nil || forwardCalls != 1 || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("forward calls = %d, output = %q, error = %v", forwardCalls, &out, err)
			}
		})
	}
}

func TestControllerPortForwardFailureHasRecoveryHint(t *testing.T) {
	wantErr := errors.New("kubectl unavailable")
	err := Run(t.Context(), []string{"overview"}, Options{
		Stdout: io.Discard, Stderr: io.Discard,
		EnvLookup:   func(string) (string, bool) { return "", false },
		PortForward: func(context.Context, PortForwardRequest, func(string) error) error { return wantErr },
	})
	if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "FABER_SERVER") {
		t.Fatalf("want kubectl error with recovery hint, got %v", err)
	}
}

func TestVersionClientOnly(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		var out bytes.Buffer
		args := []string{"version", "--client"}
		if jsonMode {
			args = append(args, "--json")
		}
		err := Run(t.Context(), args, Options{
			Version: "offline-test", Stdout: &out, Stderr: io.Discard,
			EnvLookup: func(string) (string, bool) { return "", false },
			PortForward: func(context.Context, PortForwardRequest, func(string) error) error {
				t.Fatal("client-only version tried to connect")
				return nil
			},
		})
		if err != nil || !strings.Contains(out.String(), "offline-test") || strings.Contains(strings.ToLower(out.String()), "server") {
			t.Fatalf("client-only output = %q, error = %v", &out, err)
		}
	}
}

func TestControllerExplicitServerBypassesPortForward(t *testing.T) {
	srv := opsAPI(t, true, false)
	for _, tc := range []struct {
		name string
		args []string
		env  string
	}{
		{"global flag", []string{"--server", srv.URL, "status"}, ""},
		{"command flag", []string{"status", "--server", srv.URL}, ""},
		{"environment", []string{"status"}, srv.URL},
		{"daily command with explicit server", []string{"version", "--server", srv.URL}, "http://unused.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := Run(context.Background(), tc.args, Options{
				Stdout: &out, Stderr: &out,
				EnvLookup:  func(key string) (string, bool) { return tc.env, key == "FABER_SERVER" && tc.env != "" },
				KubeClient: func(context.Context) (kubernetes.Interface, error) { return healthyKube(), nil },
				PortForward: func(context.Context, PortForwardRequest, func(string) error) error {
					t.Fatal("explicit server should bypass forwarding")
					return nil
				},
			}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "v2.0.0-test") {
				t.Errorf("unexpected output: %s", &out)
			}
		})
	}
}
