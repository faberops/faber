package cli

import (
	"bytes"
	"context"
	"fmt"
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
