package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunMainSuccessAndErrorExitCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			if got := r.Header.Get("Authorization"); got != "Bearer cli-test-secret" {
				t.Errorf("Authorization = %q, want Bearer cli-test-secret", got)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "v0.5.0"}); err != nil {
				t.Errorf("encode health: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "not found"}); err != nil {
			t.Errorf("encode 404: %v", err)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"--server", srv.URL, "--token", "cli-test-secret", "version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "v0.5.0") {
		t.Fatalf("expected server version in stdout, got:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), "cli-test-secret") || strings.Contains(stderr.String(), "cli-test-secret") {
		t.Fatal("token must never appear in stdout or stderr")
	}

	stdout.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"--server", srv.URL, "runs", "get", "does-not-exist"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("expected non-zero exit code for 404")
	}
	if !strings.Contains(stderr.String(), "faberctl:") || !strings.Contains(stderr.String(), "not found") {
		t.Fatalf("unexpected stderr:\n%s", stderr.String())
	}
}
