package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPilotRunsReadOnlyCheck(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprint("json=", jsonOutput), func(t *testing.T) {
			testPilotRun(t, jsonOutput)
		})
	}
}

func testPilotRun(t *testing.T, jsonOutput bool) {
	t.Helper()
	var healthy, triggered atomic.Bool
	var reads atomic.Int32
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, text string) {
		t.Helper()
		if _, err := fmt.Fprint(w, text); err != nil {
			t.Errorf("respond: %v", err)
		}
	}
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		healthy.Store(true)
		write(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("POST /api/v1/policies/pilot-pod-readiness/runs", func(w http.ResponseWriter, r *http.Request) {
		var req TriggerRunRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Namespace != "test-pilot" {
			t.Errorf("trigger: %+v, %v", req, err)
		}
		triggered.Store(true)
		write(w, `{"runId":"test-run","name":"test-resource"}`)
	})
	mux.HandleFunc("GET /api/v1/runs/test-run", func(w http.ResponseWriter, r *http.Request) {
		if !triggered.Load() {
			t.Error("polled before trigger")
		}
		if !jsonOutput && reads.Add(1) == 1 {
			http.NotFound(w, r)
			return
		}
		write(w, `{"run":{"id":"test-run","phase":"Succeeded","outputJson":"{\"action\":\"noop\",\"preCheckPassed\":true}"}}`)
	})
	mux.HandleFunc("GET /api/v1/scorecard", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("days") != "7" || r.URL.Query().Get("namespace") != "test-pilot" {
			t.Errorf("scorecard query: %s", r.URL)
		}
		write(w, `{"shadowRuns":1,"preCheckSkipRate":1,"modelSpendUsd":0}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	var out bytes.Buffer
	var operations []string
	var created []string
	args := []string{"pilot", "--context", "isolated", "--namespace", "test-pilot"}
	if jsonOutput {
		args = append(args, "-o", "json")
	}
	err := Run(context.Background(), args, Options{
		Stdout: &out, Stderr: &out,
		EnvLookup: func(string) (string, bool) { return "", false },
		PortForward: func(ctx context.Context, req PortForwardRequest, ready func(string) error) error {
			want := PortForwardRequest{Kubectl: "kubectl", Context: "isolated", Namespace: "test-pilot", Service: "faber", RemotePort: 8080}
			if req != want {
				t.Errorf("forward request = %+v, want %+v", req, want)
			}
			err := ready(srv.URL)
			if ctx.Err() == nil {
				t.Error("forward still open after pilot")
			}
			return err
		},
		Kubectl: func(_ context.Context, stdin string, args ...string) (string, error) {
			if args[2] != "rollout" && (!healthy.Load() || triggered.Load()) {
				t.Error("pilot resources should be read or changed after the health check and before the trigger")
			}
			if !reflect.DeepEqual(args[:2], []string{"--namespace=test-pilot", "--context=isolated"}) {
				t.Errorf("unscoped kubectl call: %v", args)
			}
			operations = append(operations, args[2])
			switch args[2] {
			case "rollout":
				if healthy.Load() || !reflect.DeepEqual(args[3:], []string{"status", "deployment/faber", "--timeout=1m30s"}) {
					t.Errorf("kubectl rollout: %v", args)
				}
			case "get":
				if jsonOutput {
					return "Kind/name faberctl-pilot", nil
				}
			case "create":
				created = append(created, stdin)
			case "wait":
				want := "pod/pilot-ready"
				if len(operations) > 1 && operations[len(operations)-2] == "wait" {
					want = "automation/pilot-pod-readiness"
				}
				if !reflect.DeepEqual(args[3:], []string{"--for=condition=Ready", want, "--timeout=1m30s"}) {
					t.Errorf("kubectl wait: %v", args)
				}
			default:
				t.Errorf("unexpected kubectl call: %v", args)
			}
			return "", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if jsonOutput {
		want := []string{"rollout", "get", "get", "get", "wait", "wait"}
		if !reflect.DeepEqual(operations, want) {
			t.Errorf("repeat operations = %v, want %v", operations, want)
		}
		var report pilotReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.ModelUsed || report.CostUSD != 0 ||
			report.RunID != "test-run" || report.Scorecard == nil || report.Scorecard.ShadowRuns != 1 {
			t.Errorf("report: %+v, %v", report, err)
		}
		return
	}

	wantOps := []string{"rollout", "get", "get", "get", "create", "create", "create", "wait", "wait"}
	if !reflect.DeepEqual(operations, wantOps) {
		t.Errorf("operations = %v, want %v", operations, wantOps)
	}
	wantKinds := []string{"Pod", "Playbook", "Automation"}
	if len(created) != len(wantKinds) {
		t.Fatalf("created %d documents, want %d", len(created), len(wantKinds))
	}
	for i, doc := range created {
		if !strings.Contains(doc, "kind: "+wantKinds[i]+"\n") || !strings.Contains(doc, "app.kubernetes.io/managed-by: faberctl-pilot") {
			t.Errorf("wrong manifest: %s", doc)
		}
	}
	if !strings.Contains(created[1], "namespace: test-pilot") {
		t.Errorf("playbook pre-check did not use the target namespace: %s", created[1])
	}
	wantOutput := "Checked Pod readiness: test-pilot/pilot-ready\nResult: Ready (pre-check passed)\nNo model was used.\nRun cost: $0.00\n" +
		"7-day scorecard: 1 shadow run, 100.0% pre-check skip rate, $0.0000 model spend\nNext: faberctl scorecard --days 7\n"
	if out.String() != wantOutput {
		t.Errorf("output = %q, want %q", out.String(), wantOutput)
	}
}

func TestPilotCleanSelectsOnlyManagedResources(t *testing.T) {
	var out bytes.Buffer
	called := false
	err := Run(context.Background(), []string{"pilot", "clean", "--context", "isolated", "--namespace", "test-pilot"}, Options{
		Stdout: &out, Stderr: &out,
		EnvLookup: func(string) (string, bool) { return "", false },
		PortForward: func(context.Context, PortForwardRequest, func(string) error) error {
			t.Fatal("clean must not connect to the controller")
			return nil
		},
		Kubectl: func(_ context.Context, stdin string, args ...string) (string, error) {
			called = true
			want := []string{"--namespace=test-pilot", "--context=isolated", "delete",
				"automations.faberops.dev,playbooks.faberops.dev,pods",
				"--selector=app.kubernetes.io/managed-by=faberctl-pilot", "--ignore-not-found", "--timeout=1m30s", "-o", "name"}
			if stdin != "" || !reflect.DeepEqual(args, want) {
				t.Fatalf("kubectl got stdin %q and args %v, want args %v", stdin, args, want)
			}
			return "pod/pilot-ready\n", nil
		},
	})
	if err != nil || !called || out.String() != "Deleted pilot resources in test-pilot:\npod/pilot-ready\n" {
		t.Fatalf("clean: called=%t, err=%v, output=%q", called, err, out.String())
	}
}

func TestPilotRefusesUnmanagedResource(t *testing.T) {
	err := ensurePilotResources(context.Background(), Options{
		Kubectl: func(_ context.Context, _ string, args ...string) (string, error) {
			if args[1] != "get" {
				t.Fatalf("unexpected kubectl call: %v", args)
			}
			return "Pod/pilot-ready", nil
		},
	}, "faber", "")
	if err == nil || !strings.Contains(err.Error(), "Pod/pilot-ready already exists") {
		t.Fatalf("error = %v, want ownership collision", err)
	}
}
