package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestStandaloneEndToEndZeroKubernetes exercises the complete standalone runtime
// with zero Kubernetes cluster:
//   - GET /api/v1/health
//   - GET /api/v1/automations, /connectors, /playbooks, /trustpolicies
//   - Observe run: POST /api/v1/policies/triage-observe/runs -> mock OpenAI -> Succeeded
//   - HITL run: POST /api/v1/policies/escalate-hitl/runs -> WaitingApproval (0 webhook calls)
//     -> POST /api/v1/runs/{id}/approve -> outbound webhook dispatched (1 call, 0 extra LLM calls) -> Succeeded
//   - Inbound webhook trigger dropped into faber.d/*.yaml -> POST /webhooks/alerts -> Succeeded
//   - Live config Reload (valid addition + invalid rejection keeping prior state)
func TestStandaloneEndToEndZeroKubernetes(t *testing.T) {
	var llmCalls atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer sk-e2e-standalone-key" {
			http.Error(w, "invalid bearer token: "+gotAuth, http.StatusUnauthorized)
			return
		}
		rawReq, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		llmCalls.Add(1)

		content := `{"action":"triage","severity":"low","summary":"service is healthy"}`
		if strings.Contains(string(rawReq), "ESCALATE_MODE") {
			content = `{"action":"escalate","severity":"high","summary":"database latency spike detected"}`
		}

		resp := map[string]any{
			"model": "gpt-5-mini",
			"choices": []map[string]any{
				{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": content,
					},
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     80,
				"completion_tokens": 25,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		if encErr := json.NewEncoder(w).Encode(resp); encErr != nil {
			t.Errorf("encode mock LLM response: %v", encErr)
		}
	}))
	defer mockLLM.Close()

	var webhookCalls atomic.Int32
	var lastWebhookSig atomic.Value
	mockWebhookSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookCalls.Add(1)
		lastWebhookSig.Store(r.Header.Get("X-Faber-Signature-256"))
		w.WriteHeader(http.StatusOK)
		if _, wErr := w.Write([]byte(`{"accepted":true}`)); wErr != nil {
			t.Errorf("write mock webhook response: %v", wErr)
		}
	}))
	defer mockWebhookSink.Close()

	workDir := t.TempDir()
	dropInDir := filepath.Join(workDir, "faber.d")
	if err := os.MkdirAll(dropInDir, 0o750); err != nil {
		t.Fatalf("mkdir faber.d: %v", err)
	}
	dbPath := filepath.Join(workDir, "faber.db")
	cfgPath := filepath.Join(workDir, "faber.yaml")

	baseConfigYAML := fmt.Sprintf(`
namespace: faber
server:
  apiAddr: "127.0.0.1:0"
  publicUrl: "http://localhost:8080"
  logLevel: "error"
store:
  driver: sqlite
  sqlitePath: %q
memory:
  enabled: true
  learningEnabled: true
connectors:
  - name: default-llm
    type: llm
    default: true
    url: %q
    apiKeyEnv: E2E_OPENAI_KEY
    config:
      protocol: openai
      defaultModel: gpt-5-mini
  - name: pager-webhook
    type: webhook
    url: %q
    tokenEnv: E2E_WEBHOOK_SECRET
    capabilities:
      - write
trustPolicies:
  - name: standalone-policy
    defaultTrust: HITL
    approvers:
      minVotes: 1
playbooks:
  - name: observe-triage
    spec:
      description: "Read-only service health triage"
      prompt: "Analyze the service status and return JSON with action, severity, summary."
      actions:
        - name: notify-only
          kind: notify
          ceiling: Observe
      routes:
        - name: noop-route
          when: "true"
          action: noop
  - name: hitl-escalate
    spec:
      description: "Escalate incidents via signed outbound webhook after human approval"
      prompt: "ESCALATE_MODE: evaluate incident and return JSON with action=escalate."
      actions:
        - name: dispatch-pager
          kind: webhook
          ceiling: HITL
      routes:
        - name: escalate-route
          when: 'output.action == "escalate"'
          action: dispatch-pager
          target: pager-webhook
automations:
  - name: triage-observe
    playbook: observe-triage
    trust: Observe
  - name: escalate-hitl
    playbook: hitl-escalate
    connectors: ["pager-webhook"]
    trust: HITL
`, dbPath, mockLLM.URL+"/v1", mockWebhookSink.URL)

	if err := os.WriteFile(cfgPath, []byte(baseConfigYAML), 0o600); err != nil {
		t.Fatalf("write faber.yaml: %v", err)
	}

	// Also drop a raw Catalog-style Kubernetes YAML file into faber.d/ with a webhook trigger.
	dropInYAML := `---
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: webhook-triage-pb
spec:
  prompt: "Triage incoming alert webhook and output JSON."
  triggers:
    - name: incoming-alert
      webhook:
        path: /webhooks/alerts
  routes:
    - name: done
      when: "true"
      action: noop
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: webhook-triage
spec:
  playbookRef:
    name: webhook-triage-pb
  trust: Observe
`
	if err := os.WriteFile(filepath.Join(dropInDir, "webhook-triage.yaml"), []byte(dropInYAML), 0o600); err != nil {
		t.Fatalf("write drop-in yaml: %v", err)
	}

	loadOpts := LoadOptions{
		LookupEnv: func(k string) (string, bool) {
			switch k {
			case "E2E_OPENAI_KEY":
				return "sk-e2e-standalone-key", true
			case "E2E_WEBHOOK_SECRET":
				return "whsec-e2e-signing-key", true
			default:
				return "", false
			}
		},
	}

	bundle, err := LoadConfig(cfgPath, loadOpts)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	app, err := NewApp(ctx, bundle, AppOptions{
		Version:                     "test-standalone",
		Logger:                      logger,
		LoadOptions:                 loadOpts,
		AllowPrivateToolsForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	defer func() {
		cancel()
		if closeErr := app.Close(); closeErr != nil {
			t.Errorf("app.Close failed: %v", closeErr)
		}
	}()

	bgDone := make(chan error, 1)
	go func() {
		bgDone <- app.StartBackground(ctx)
	}()

	apiSrv := httptest.NewServer(app.Handler())
	defer apiSrv.Close()
	httpClient := apiSrv.Client()

	// 1. Verify GET /api/v1/health.
	healthResp := doJSONRequest(t, httpClient, http.MethodGet, apiSrv.URL+"/api/v1/health", nil, http.StatusOK)
	if healthResp["status"] != "ok" || healthResp["version"] != "test-standalone" {
		t.Fatalf("unexpected health response: %+v", healthResp)
	}

	// 2. Verify GET /api/v1/automations lists all 3 automations as Ready.
	autosResp := doJSONRequest(t, httpClient, http.MethodGet, apiSrv.URL+"/api/v1/automations", nil, http.StatusOK)
	items, ok := autosResp["items"].([]any)
	if !ok || len(items) != 3 {
		t.Fatalf("expected 3 automations, got %+v", autosResp)
	}
	for _, rawItem := range items {
		item, itemOK := rawItem.(map[string]any)
		if !itemOK {
			t.Fatalf("expected automation object, got %T", rawItem)
		}
		st, stOK := item["status"].(map[string]any)
		if !stOK {
			t.Fatalf("expected status object on %v, got %T", item["name"], item["status"])
		}
		ready, readyOK := st["ready"].(bool)
		if !readyOK || !ready {
			t.Fatalf("expected automation %v ready=true, got status=%+v", item["name"], st)
		}
		if item["effectiveModel"] != "gpt-5-mini" {
			t.Fatalf("expected effectiveModel=gpt-5-mini on %v, got %v", item["name"], item["effectiveModel"])
		}
	}

	// 3. Observe Run E2E: POST /api/v1/policies/triage-observe/runs -> poll until Succeeded.
	triggerResp := doJSONRequest(t, httpClient, http.MethodPost, apiSrv.URL+"/api/v1/policies/triage-observe/runs",
		map[string]any{"input": map[string]any{"service": "payments"}}, http.StatusCreated)
	observeRunID, observeIDOK := triggerResp["runId"].(string)
	if !observeIDOK || observeRunID == "" {
		t.Fatalf("expected non-empty runId from trigger response: %+v", triggerResp)
	}

	observeDetail := pollRunPhase(t, httpClient, apiSrv.URL, observeRunID, "Succeeded", 10*time.Second)
	runObj, runOK := observeDetail["run"].(map[string]any)
	if !runOK {
		t.Fatalf("expected run object in detail response, got %+v", observeDetail)
	}
	if !strings.Contains(fmt.Sprint(runObj["outputJson"]), "service is healthy") {
		t.Fatalf("expected LLM output persisted in store run, got: %+v", runObj["outputJson"])
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected 1 LLM call after Observe run, got %d", llmCalls.Load())
	}

	// 4. HITL Run E2E: trigger -> WaitingApproval -> approve -> Succeeded + webhook dispatched once.
	hitlTrigger := doJSONRequest(t, httpClient, http.MethodPost, apiSrv.URL+"/api/v1/policies/escalate-hitl/runs",
		map[string]any{"input": map[string]any{"alert": "db-latency"}}, http.StatusCreated)
	hitlRunID, hitlIDOK := hitlTrigger["runId"].(string)
	if !hitlIDOK || hitlRunID == "" {
		t.Fatalf("expected non-empty runId for HITL run: %+v", hitlTrigger)
	}

	waitingDetail := pollRunPhase(t, httpClient, apiSrv.URL, hitlRunID, "WaitingApproval", 10*time.Second)
	approvalView, approvalOK := waitingDetail["approval"].(map[string]any)
	if !approvalOK || approvalView == nil || approvalView["state"] != "Pending" {
		t.Fatalf("expected Pending approval checkpoint view, got %+v", waitingDetail["approval"])
	}
	if webhookCalls.Load() != 0 {
		t.Fatalf("expected 0 webhook dispatches before human approval, got %d", webhookCalls.Load())
	}
	llmCallsBeforeApprove := llmCalls.Load()

	// Approve via REST API (identical to Proba and faberctl).
	approveResp := doJSONRequest(t, httpClient, http.MethodPost,
		apiSrv.URL+"/api/v1/runs/"+hitlRunID+"/approve",
		map[string]any{"actor": "alice@example.com", "comment": "Approved escalation"},
		http.StatusOK)
	if approveResp["state"] != "Approved" {
		t.Fatalf("expected Approved state, got %+v", approveResp)
	}

	// Poll until resumed run completes as Succeeded.
	_ = pollRunPhase(t, httpClient, apiSrv.URL, hitlRunID, "Succeeded", 10*time.Second)
	if webhookCalls.Load() != 1 {
		t.Fatalf("expected 1 outbound webhook dispatch after approval, got %d", webhookCalls.Load())
	}
	sig, sigOK := lastWebhookSig.Load().(string)
	if !sigOK || !strings.HasPrefix(sig, "sha256=") {
		t.Fatalf("expected HMAC-SHA256 webhook signature header, got %q", sig)
	}
	if llmCalls.Load() != llmCallsBeforeApprove {
		t.Fatalf("expected zero extra LLM calls on HITL resume, before=%d after=%d", llmCallsBeforeApprove, llmCalls.Load())
	}

	// 5. Inbound Webhook Trigger E2E (from faber.d/webhook-triage.yaml).
	whReq, err := http.NewRequest(http.MethodPost, apiSrv.URL+"/webhooks/alerts", strings.NewReader(`{"alertname":"HighErrorRate"}`))
	if err != nil {
		t.Fatalf("build webhook request: %v", err)
	}
	whReq.Header.Set("Content-Type", "application/json")
	whResp, err := httpClient.Do(whReq)
	if err != nil {
		t.Fatalf("send webhook request: %v", err)
	}
	whBody, readErr := io.ReadAll(whResp.Body)
	if readErr != nil {
		t.Fatalf("read webhook response: %v", readErr)
	}
	if closeErr := whResp.Body.Close(); closeErr != nil {
		t.Fatalf("close webhook response: %v", closeErr)
	}
	if whResp.StatusCode != http.StatusAccepted && whResp.StatusCode != http.StatusCreated && whResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 2xx from webhook trigger, got %d: %s", whResp.StatusCode, string(whBody))
	}
	var whJSON map[string]any
	if err := json.Unmarshal(whBody, &whJSON); err != nil {
		t.Fatalf("decode webhook response %q: %v", string(whBody), err)
	}
	whRunName, whNameOK := whJSON["runName"].(string)
	if !whNameOK || whRunName == "" {
		t.Fatalf("expected runName in webhook response, got %+v", whJSON)
	}
	_ = pollRunPhase(t, httpClient, apiSrv.URL, whRunName, "Succeeded", 10*time.Second)

	// 6. Live Reload (valid addition + invalid rejection preserving state).
	updatedYAML := baseConfigYAML + `
  - name: reloaded-observe
    playbook: observe-triage
    trust: Observe
`
	if err := os.WriteFile(cfgPath, []byte(updatedYAML), 0o600); err != nil {
		t.Fatalf("write updated config: %v", err)
	}
	if err := app.Reload(ctx, cfgPath); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	reloadedAutos := doJSONRequest(t, httpClient, http.MethodGet, apiSrv.URL+"/api/v1/automations", nil, http.StatusOK)
	gotItems, itemsOK := reloadedAutos["items"].([]any)
	if !itemsOK || len(gotItems) != 4 {
		t.Fatalf("expected 4 automations after reload, got %+v", reloadedAutos["items"])
	}

	// Write invalid config and confirm Reload rejects it without losing live automations.
	if err := os.WriteFile(cfgPath, []byte("automations:\n  - name: bad\n    playbook: missing\n"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if err := app.Reload(ctx, cfgPath); err == nil {
		t.Fatal("expected Reload to fail on invalid config, got nil")
	}
	afterBadReload := doJSONRequest(t, httpClient, http.MethodGet, apiSrv.URL+"/api/v1/automations", nil, http.StatusOK)
	preservedItems, preservedOK := afterBadReload["items"].([]any)
	if !preservedOK || len(preservedItems) != 4 {
		t.Fatalf("expected previous 4 automations preserved after failed reload, got %+v", afterBadReload["items"])
	}

	cancel()
	select {
	case err := <-bgDone:
		if err != nil {
			t.Fatalf("StartBackground exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StartBackground shutdown")
	}
}

func doJSONRequest(t *testing.T, hc *http.Client, method, url string, payload any, wantStatus int) map[string]any {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, url, err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read response %s %s: %v", method, url, readErr)
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatalf("close response %s %s: %v", method, url, closeErr)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: expected HTTP %d, got %d: %s", method, url, wantStatus, resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode JSON from %s %s (%s): %v", method, url, string(raw), err)
	}
	return out
}

func pollRunPhase(t *testing.T, hc *http.Client, baseURL, runIDOrName, wantPhase string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastPhase string
	var lastPayload map[string]any
	for time.Now().Before(deadline) {
		resp, err := hc.Get(baseURL + "/api/v1/runs/" + runIDOrName)
		if err == nil {
			raw, readErr := io.ReadAll(resp.Body)
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Errorf("close poll response: %v", closeErr)
			}
			if readErr == nil && resp.StatusCode == http.StatusOK {
				var detail map[string]any
				if json.Unmarshal(raw, &detail) == nil {
					lastPayload = detail
					if runObj, ok := detail["run"].(map[string]any); ok {
						if phaseStr, phaseOK := runObj["phase"].(string); phaseOK {
							lastPhase = phaseStr
						}
						if lastPhase == wantPhase {
							return detail
						}
						if lastPhase == "Failed" && wantPhase != "Failed" {
							t.Fatalf("run %s entered Failed unexpectedly: %+v", runIDOrName, runObj)
						}
					}
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for run %s to reach phase %q (last phase=%q, payload=%+v)", runIDOrName, wantPhase, lastPhase, lastPayload)
	return nil
}
