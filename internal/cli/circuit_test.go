package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCLICircuitReset(t *testing.T) {
	t.Parallel()

	var (
		gotMethod string
		gotPath   string
		gotNS     string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotNS = r.URL.Query().Get("namespace")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/policies/missing-auto/circuit/reset" {
			w.WriteHeader(http.StatusNotFound)
			if err := json.NewEncoder(w).Encode(map[string]string{"error": "automation not found"}); err != nil {
				t.Errorf("encode 404 response: %v", err)
			}
			return
		}
		if err := json.NewEncoder(w).Encode(ResetCircuitResponse{
			Reset:      true,
			Automation: "cert-watch",
			Namespace:  "faber",
			WasOpen:    true,
		}); err != nil {
			t.Errorf("encode reset response: %v", err)
		}
	}))
	defer srv.Close()

	// 1. Text output with trailing --namespace flag.
	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), []string{
		"--server", srv.URL,
		"circuit", "reset", "cert-watch", "--namespace", "faber",
	}, Options{Stdout: &stdout, Stderr: &stderr, Version: "test"})
	if err != nil {
		t.Fatalf("circuit reset failed: %v (stderr=%s)", err, stderr.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/policies/cert-watch/circuit/reset" || gotNS != "faber" {
		t.Fatalf("unexpected request: method=%s path=%s ns=%q", gotMethod, gotPath, gotNS)
	}
	if !strings.Contains(stdout.String(), "faber/cert-watch") || !strings.Contains(stdout.String(), "was OPEN, now CLOSED") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	// 2. JSON output with leading --namespace flag.
	stdout.Reset()
	stderr.Reset()
	err = Run(context.Background(), []string{
		"--server", srv.URL, "--json",
		"circuit", "reset", "--namespace", "ops", "cert-watch",
	}, Options{Stdout: &stdout, Stderr: &stderr, Version: "test"})
	if err != nil {
		t.Fatalf("circuit reset --json failed: %v (stderr=%s)", err, stderr.String())
	}
	if gotNS != "ops" {
		t.Fatalf("got namespace=%q, want ops", gotNS)
	}
	var decoded ResetCircuitResponse
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON output: %v (raw=%s)", err, stdout.String())
	}
	if !decoded.Reset || !decoded.WasOpen || decoded.Automation != "cert-watch" {
		t.Fatalf("unexpected decoded JSON: %+v", decoded)
	}

	// 3. Missing automation argument returns error.
	stdout.Reset()
	stderr.Reset()
	if err := Run(context.Background(), []string{"--server", srv.URL, "circuit", "reset"}, Options{Stdout: &stdout, Stderr: &stderr, Version: "test"}); err == nil {
		t.Fatalf("expected error when automation name is omitted")
	}

	// 4. HTTP 404 propagates as error.
	stdout.Reset()
	stderr.Reset()
	if err := Run(context.Background(), []string{"--server", srv.URL, "circuit", "reset", "missing-auto"}, Options{Stdout: &stdout, Stderr: &stderr, Version: "test"}); err == nil {
		t.Fatalf("expected error on 404 response")
	}
}
