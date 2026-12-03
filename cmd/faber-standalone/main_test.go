package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("run --version failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "faber-standalone ") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}
}

func TestValidateFlag(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "faber.yaml")
	t.Setenv("TEST_STANDALONE_API_KEY", "sk-test-value")

	yamlContent := `
namespace: ops
server:
  apiAddr: ":18080"
  publicUrl: "http://localhost:18080"
store:
  driver: sqlite
  sqlitePath: "` + filepath.Join(dir, "faber.db") + `"
connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: TEST_STANDALONE_API_KEY
    config:
      protocol: openai
      defaultModel: gpt-5-mini
playbooks:
  - name: triage
    spec:
      prompt: "Inspect incoming signal."
automations:
  - name: triage-auto
    playbook: triage
    trust: Observe
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := run([]string{"--validate", "--config", cfgPath}, &stdout, &stderr); err != nil {
		t.Fatalf("run --validate failed: %v", err)
	}
	out := stdout.String()
	for _, want := range []string{"Config valid:", "namespace:      ops", "1 connector(s)", "1 playbook(s)", "1 automation(s)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in validate output:\n%s", want, out)
		}
	}
}

func TestValidateUsesFaberConfigEnvAndFailsOnMissingSecret(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "faber.yaml")
	t.Setenv("FABER_CONFIG", cfgPath)
	t.Setenv("MISSING_KEY_FOR_TEST", "")

	yamlContent := `
connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: MISSING_KEY_FOR_TEST
    config:
      model: gpt-5-mini
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	err := run([]string{"--validate"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected validation failure for missing env var, got nil")
	}
	if !strings.Contains(err.Error(), "MISSING_KEY_FOR_TEST") {
		t.Fatalf("expected error mentioning MISSING_KEY_FOR_TEST, got: %v", err)
	}
}

func TestHealthcheckFlag(t *testing.T) {
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"status":"ok"}`)); err != nil {
			t.Errorf("write healthcheck body: %v", err)
		}
	}))
	defer healthySrv.Close()

	var stdout, stderr bytes.Buffer
	if err := run([]string{"--healthcheck", "--healthcheck-url", healthySrv.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("expected healthy probe to succeed, got: %v", err)
	}

	unhealthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthySrv.Close()

	if err := run([]string{"--healthcheck", "--healthcheck-url", unhealthySrv.URL}, &stdout, &stderr); err == nil {
		t.Fatal("expected unhealthy probe to fail, got nil")
	}
}
