package test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

// TestTier0OfflineEndToEnd proves the complete Tier 0 pipeline offline:
// CloudEvent webhook -> CEL match/input/dedupeKey -> AutomationRun -> Running ->
// Streamable HTTP MCP tool call (SSE + session ID) -> staged output truncation
// to SQLite artifact -> forced submit_result strict schema validation -> compact
// status (<64 KiB) + SQLite steps + live SSE events + Prometheus metrics +
// deterministic post-run notify CEL route.
func TestTier0OfflineEndToEnd(t *testing.T) {
	ctx := context.Background()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "tier0-e2e.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})
	metrics := observability.NewMetrics()

	// Seed a prior completed run for layer 3 context injection verification.
	prevFinished := time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "prior-run-1",
		Namespace:  "faber",
		Name:       "ops-hygiene-prior",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		DedupeKey:  "observability/silences",
		Phase:      "Succeeded",
		PRNumber:   108,
		PRState:    "closed",
		Lesson:     "Do not touch silences with label permanent=true.",
		FinishedAt: &prevFinished,
	}); err != nil {
		t.Fatalf("seed prior run: %v", err)
	}

	// Mock Streamable HTTP MCP server returning an oversized payload (> toolOutputBytes)
	// via text/event-stream with Mcp-Session-Id.
	oversizedMetrics := strings.Repeat("container_memory_working_set_bytes{namespace=\"observability\",pod=\"prom-0\"} 536870912\n", 120)
	var (
		mcpMu           sync.Mutex
		mcpSeenSessions []string
		mcpCalledTools  []string
	)
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mcp-token-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mcpMu.Lock()
		mcpSeenSessions = append(mcpSeenSessions, r.Header.Get(mcp.HeaderSessionID))
		mcpMu.Unlock()

		var rpcReq struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpcReq); err != nil {
			t.Errorf("decode mcp rpc: %v", err)
			return
		}

		w.Header().Set(mcp.HeaderSessionID, "mcp-sess-42")
		switch rpcReq.Method {
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			if _, err := fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[
				{"name":"prom_query","description":"Query Prometheus metrics","inputSchema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
				{"name":"prom_admin_delete","description":"Disallowed tool"}
			]}}`, rpcReq.ID); err != nil {
				t.Errorf("write tools/list: %v", err)
			}
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(rpcReq.Params, &p); err != nil {
				t.Errorf("unmarshal tools/call params: %v", err)
			}
			mcpMu.Lock()
			mcpCalledTools = append(mcpCalledTools, p.Name)
			mcpMu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			escaped, err := json.Marshal(oversizedMetrics)
			if err != nil {
				t.Errorf("marshal oversized metrics: %v", err)
				return
			}
			if _, err := fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":%s}]}}\n\n", rpcReq.ID, string(escaped)); err != nil {
				t.Errorf("write sse tools/call: %v", err)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer mcpSrv.Close()

	var (
		llmMu   sync.Mutex
		llmTurn int
		llmReqs []map[string]any
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer litellm-virtual-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode llm request: %v", err)
			return
		}

		llmMu.Lock()
		llmTurn++
		turn := llmTurn
		llmReqs = append(llmReqs, body)
		llmMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			w.Header().Set("x-litellm-response-cost", "0.0042")
			if _, err := w.Write([]byte(`{
				"model": "opencode-go/deepseek-v4.1-flash",
				"choices": [{
					"finish_reason": "tool_calls",
					"message": {
						"role": "assistant",
						"content": "",
						"reasoning_content": "Querying prometheus working set first.",
						"tool_calls": [{
							"id": "call_prom_1",
							"type": "function",
							"function": {
								"name": "mcp_prometheus_prom_query",
								"arguments": "{\"query\":\"container_memory_working_set_bytes\"}"
							}
						}]
					}
				}],
				"usage": {
					"prompt_tokens": 1500,
					"completion_tokens": 120,
					"prompt_tokens_details": {"cached_tokens": 1000},
					"completion_tokens_details": {"reasoning_tokens": 60}
				}
			}`)); err != nil {
				t.Errorf("write llm turn 1: %v", err)
			}
			return
		}

		w.Header().Set("x-litellm-response-cost", "0.0058")
		if _, err := w.Write([]byte(`{
			"model": "opencode-go/deepseek-v4.1-flash",
			"choices": [{
				"finish_reason": "tool_calls",
				"message": {
					"role": "assistant",
					"content": "",
					"tool_calls": [{
						"id": "call_submit_1",
						"type": "function",
						"function": {
							"name": "submit_result",
							"arguments": "{\"action\":\"notify\",\"summary\":\"Expired silence detected in observability\",\"rootCause\":\"silence expired 2d ago\",\"lesson\":\"Preserve permanent silences\",\"suggestedRule\":\"Require explicit expiry labels on silences.\"}"
						}
					}]
				}
			}],
			"usage": {
				"prompt_tokens": 1800,
				"completion_tokens": 160,
				"prompt_tokens_details": {"cached_tokens": 1400},
				"completion_tokens_details": {"reasoning_tokens": 80}
			}
		}`)); err != nil {
			t.Errorf("write llm turn 2: %v", err)
		}
	}))
	defer llmSrv.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	now := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&faberv1beta1.Repository{},
			&faberv1beta1.Playbook{},
			&faberv1beta1.Automation{},
			&faberv1beta1.AutomationRun{},
			&faberv1beta1.Connector{},
		).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
				Data:       map[string][]byte{"privateKey": []byte("dummy-pem")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-mcp-auth", Namespace: "faber"},
				Data:       map[string][]byte{"token": []byte("mcp-token-123")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-webhook-auth", Namespace: "faber"},
				Data:       map[string][]byte{"secret": []byte("wh-hmac-secret")},
			},
			&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "home-ops-standards", Namespace: "faber"},
				Data:       map[string]string{"standards.md": "Never reduce memory on GPU pods (bge-embedding, llmkube, plex)."},
			},
			&faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
				Spec: faberv1beta1.ConnectorSpec{
					Type:         faberv1beta1.ConnectorTypeLLM,
					URL:          llmSrv.URL,
					Default:      true,
					Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
					SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
					Config: map[string]string{
						"protocol":        "openai",
						"model":           "opencode-go/deepseek-v4.1-flash",
						"reasoningEffort": "medium",
					},
				},
			},
			&faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Name: "prometheus", Namespace: "faber"},
				Spec: faberv1beta1.ConnectorSpec{
					Type:         faberv1beta1.ConnectorTypeMCP,
					URL:          mcpSrv.URL,
					Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
					SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-mcp-auth", Key: "token"},
					AllowedTools: []string{"prom_query"},
				},
			},
			&faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Name: "hygiene-webhook", Namespace: "faber"},
				Spec: faberv1beta1.ConnectorSpec{
					Type:         faberv1beta1.ConnectorTypeWebhook,
					URL:          "https://webhook.internal.example/inbound",
					Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityTrigger},
					SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-webhook-auth", Key: "secret"},
				},
			},
			&faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber", Generation: 1},
				Spec: faberv1beta1.RepositorySpec{
					Kind: faberv1beta1.RepositoryKindGitOps,
					URL:  "https://github.com/janpuc/home-ops",
					Forge: faberv1beta1.ForgeConfig{
						Provider:      faberv1beta1.ForgeProviderGitHub,
						Owner:         "janpuc",
						Repo:          "home-ops",
						DefaultBranch: "main",
						GitHubApp: &faberv1beta1.GitHubAppAuth{
							AppID:          12345,
							InstallationID: 67890,
							SecretRef:      faberv1beta1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
						},
					},
					Context: &faberv1beta1.RepoContextConfig{
						Inline:       "Repository uses Flux v2 under kubernetes/apps.",
						ConfigMapRef: &faberv1beta1.ConfigMapKeyRef{Name: "home-ops-standards", Key: "standards.md"},
					},
				},
			},
			&faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber", Generation: 1},
				Spec: faberv1beta1.PlaybookSpec{
					Version: "2.0.0",
					Prompt:  "Investigate Alertmanager silences and memory usage, then call submit_result.",
					Triggers: []faberv1beta1.PlaybookTrigger{
						{
							Name: "cloudevent-audit",
							Webhook: &faberv1beta1.WebhookTrigger{
								Path:         "/ops-hygiene",
								CloudEvent:   true,
								ConnectorRef: &faberv1beta1.LocalObjectRef{Name: "hygiene-webhook"},
								Match:        `event.type == "homelab.hygiene.requested"`,
								Input:        `{"namespace": event.data.namespace, "target": event.data.target}`,
							},
						},
					},
					Limits: &faberv1beta1.RunLimits{
						MaxSteps:        6,
						MaxCostUSD:      "0.10",
						ToolOutputBytes: 2048,
					},
					Requires: &faberv1beta1.PlaybookRequirements{
						Connectors: []faberv1beta1.ConnectorType{faberv1beta1.ConnectorTypeMCP},
					},
					InputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
						"type": "object",
						"required": ["namespace", "target"],
						"properties": {
							"namespace": {"type": "string", "minLength": 1},
							"target": {"type": "string", "minLength": 1}
						}
					}`)},
					OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
						"type": "object",
						"required": ["action", "summary"],
						"properties": {
							"action": {"type": "string", "enum": ["noop", "notify", "open_pr"]},
							"summary": {"type": "string"},
							"rootCause": {"type": "string"},
							"lesson": {"type": "string"},
							"suggestedRule": {"type": "string"}
						}
					}`)},
					Actions: []faberv1beta1.PlaybookAction{
						{
							Name:    "notify-ops",
							Kind:    faberv1beta1.ActionKindNotify,
							Ceiling: faberv1beta1.TrustLevelAuto,
						},
					},
					Routes: []faberv1beta1.PlaybookRoute{
						{
							Name:   "notify-on-finding",
							When:   `output.action == "notify"`,
							Action: "notify-ops",
							Target: "ops-channel",
						},
					},
				},
			},
			&faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber", Generation: 1},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
					RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
					ConnectorRefs: []faberv1beta1.LocalObjectRef{
						{Name: "prometheus"},
						{Name: "hygiene-webhook"},
					},
					Trust: faberv1beta1.TrustLevelObserve,
					Overrides: &faberv1beta1.AutomationOverrides{
						DedupeKey:       `input.namespace + "/" + input.target`,
						MaxOutputTokens: 4096,
					},
				},
			},
		).
		Build()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	whHandler, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{
		K8sClient: k8sClient,
		Store:     st,
		CEL:       celEval,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	repoRec := &controller.RepositoryReconciler{Client: k8sClient, Scheme: scheme}
	if _, err := repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "home-ops"}}); err != nil {
		t.Fatalf("reconcile repo: %v", err)
	}
	autoRec := &controller.AutomationReconciler{
		Client:  k8sClient,
		Scheme:  scheme,
		CEL:     celEval,
		Webhook: whHandler,
	}
	if _, err := autoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene"}}); err != nil {
		t.Fatalf("reconcile automation: %v", err)
	}

	uiSrv, err := ui.NewServer(ui.ServerConfig{
		Version:        "e2e-test",
		Store:          st,
		WebhookHandler: whHandler,
	})
	if err != nil {
		t.Fatalf("ui.NewServer: %v", err)
	}
	appSrv := httptest.NewServer(uiSrv.Handler())
	defer appSrv.Close()

	// Connect live SSE subscriber before the run executes.
	sseCtx, cancelSSE := context.WithCancel(ctx)
	defer cancelSSE()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, appSrv.URL+"/api/v1/events?policy=ops-hygiene", nil)
	if err != nil {
		t.Fatalf("build sse req: %v", err)
	}
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("connect sse: %v", err)
	}
	defer func() {
		if closeErr := sseResp.Body.Close(); closeErr != nil {
			t.Errorf("close sse body: %v", closeErr)
		}
	}()

	var (
		sseMu     sync.Mutex
		sseEvents []string
		sseDone   = make(chan struct{})
	)
	go func() {
		defer close(sseDone)
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				evType := strings.TrimPrefix(line, "event: ")
				sseMu.Lock()
				sseEvents = append(sseEvents, evType)
				sseMu.Unlock()
				if evType == "run.completed" {
					return
				}
			}
		}
	}()

	// Send signed CloudEvent v1.0 POST to /webhooks/ops-hygiene.
	ceBody := []byte(`{
		"specversion": "1.0",
		"id": "ce-hygiene-1",
		"source": "home-ops/scheduler",
		"type": "homelab.hygiene.requested",
		"data": {"namespace": "observability", "target": "silences"}
	}`)
	mac := hmac.New(sha256.New, []byte("wh-hmac-secret"))
	mac.Write(ceBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	whReq, err := http.NewRequestWithContext(ctx, http.MethodPost, appSrv.URL+"/webhooks/ops-hygiene", bytes.NewReader(ceBody))
	if err != nil {
		t.Fatalf("build webhook req: %v", err)
	}
	whReq.Header.Set("Content-Type", "application/cloudevents+json")
	whReq.Header.Set("X-Hub-Signature-256", sig)

	whResp, err := http.DefaultClient.Do(whReq)
	if err != nil {
		t.Fatalf("POST /webhooks/ops-hygiene: %v", err)
	}
	defer func() {
		if closeErr := whResp.Body.Close(); closeErr != nil {
			t.Errorf("close webhook resp: %v", closeErr)
		}
	}()
	if whResp.StatusCode != http.StatusCreated {
		t.Fatalf("webhook status = %d, want 201", whResp.StatusCode)
	}
	var whAck struct {
		RunName   string `json:"runName"`
		DedupeKey string `json:"dedupeKey"`
	}
	if err := json.NewDecoder(whResp.Body).Decode(&whAck); err != nil {
		t.Fatalf("decode webhook ack: %v", err)
	}
	if whAck.RunName == "" || whAck.DedupeKey != "observability/silences" {
		t.Fatalf("unexpected webhook ack: %+v", whAck)
	}

	runKey := types.NamespacedName{Namespace: "faber", Name: whAck.RunName}
	var createdRun faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, runKey, &createdRun); err != nil {
		t.Fatalf("get created run: %v", err)
	}
	createdRun.CreationTimestamp = metav1.NewTime(now)
	if err := k8sClient.Update(ctx, &createdRun); err != nil {
		t.Fatalf("stamp creationTimestamp: %v", err)
	}

	var (
		notifyMu   sync.Mutex
		notifyReqs []controller.NotifyRequest
	)
	runRec := &controller.AutomationRunReconciler{
		Client:                      k8sClient,
		Scheme:                      scheme,
		Store:                       st,
		Metrics:                     metrics,
		CEL:                         celEval,
		AllowPrivateToolsForTesting: true,
		RouteExecutor: &controller.RouteExecutor{
			K8sClient: k8sClient,
			CEL:       celEval,
			Store:     st,
			Metrics:   metrics,
			Notifier: notifierFunc(func(_ context.Context, req controller.NotifyRequest) error {
				notifyMu.Lock()
				notifyReqs = append(notifyReqs, req)
				notifyMu.Unlock()
				return nil
			}),
		},
		Assembler: &gitopscontext.Assembler{
			K8sReader: k8sClient,
			Store:     st,
		},
		Now: func() time.Time { return now },
	}

	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: runKey}); err != nil {
		t.Fatalf("reconcile run execution: %v", err)
	}

	var finalRun faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, runKey, &finalRun); err != nil {
		t.Fatalf("get final run: %v", err)
	}
	if finalRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("final phase = %q (error=%q), want Succeeded", finalRun.Status.Phase, finalRun.Status.Error)
	}
	if err := faberv1beta1.ValidateAutomationRunStatusSize(&finalRun.Status); err != nil {
		t.Fatalf("status violates 64 KiB etcd cap: %v", err)
	}
	if finalRun.Status.Steps != 2 || finalRun.Status.TranscriptRef == "" {
		t.Fatalf("unexpected run metadata: steps=%d transcriptRef=%q", finalRun.Status.Steps, finalRun.Status.TranscriptRef)
	}
	if finalRun.Status.Usage == nil || finalRun.Status.Usage.CachedTokens != 2400 || finalRun.Status.Usage.CostUSD != "0.0100" {
		t.Fatalf("unexpected usage: %+v", finalRun.Status.Usage)
	}
	if storedRun, sErr := st.GetRun(ctx, finalRun.Status.TranscriptRef); sErr != nil || storedRun.SuggestedRule != "Require explicit expiry labels on silences." {
		t.Errorf("unexpected stored suggestedRule: run=%+v err=%v", storedRun, sErr)
	}
	if err := schema.ValidateOutput(
		[]byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string","enum":["noop","notify","open_pr"]},"summary":{"type":"string"}}}`),
		finalRun.Status.Output.Raw,
	); err != nil {
		t.Fatalf("final status output failed schema validation: %v", err)
	}

	mcpMu.Lock()
	if len(mcpCalledTools) != 1 || mcpCalledTools[0] != "prom_query" {
		t.Errorf("unexpected mcp called tools: %v", mcpCalledTools)
	}
	if len(mcpSeenSessions) < 2 || mcpSeenSessions[1] != "mcp-sess-42" {
		t.Errorf("expected Mcp-Session-Id propagation, got %v", mcpSeenSessions)
	}
	mcpMu.Unlock()

	llmMu.Lock()
	if len(llmReqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(llmReqs))
	}
	req1JSON, err := json.Marshal(llmReqs[0])
	if err != nil {
		t.Fatalf("marshal llm req 1: %v", err)
	}
	if !strings.Contains(string(req1JSON), "Never reduce memory on GPU pods") ||
		!strings.Contains(string(req1JSON), "pr=#108(closed)") ||
		!strings.Contains(string(req1JSON), "prompt_cache_key") ||
		strings.Contains(string(req1JSON), "prom_admin_delete") {
		t.Errorf("turn 1 request missing expected context/allowlist invariants: %s", string(req1JSON))
	}
	llmMu.Unlock()

	steps, err := st.ListSteps(ctx, finalRun.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	var artifactID string
	for _, stp := range steps {
		if stp.Kind == store.StepKindToolResult && stp.Name == "mcp_prometheus_prom_query" {
			if !stp.Truncated || stp.RawBlobID == "" {
				t.Fatalf("expected truncated MCP step with artifact reference, got %+v", stp)
			}
			artifactID = stp.RawBlobID
		}
	}
	if artifactID == "" {
		t.Fatalf("no truncated tool_result step recorded; steps=%+v", steps)
	}
	art, err := st.GetArtifact(ctx, artifactID)
	if err != nil {
		t.Fatalf("GetArtifact(%q): %v", artifactID, err)
	}
	if art.Kind != store.ArtifactKindToolStdout || string(art.Body) != oversizedMetrics {
		t.Fatalf("stored artifact mismatch: kind=%s len=%d want=%d", art.Kind, len(art.Body), len(oversizedMetrics))
	}

	select {
	case <-sseDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE run.completed event")
	}
	sseMu.Lock()
	joinedSSE := strings.Join(sseEvents, ",")
	sseMu.Unlock()
	if !strings.Contains(joinedSSE, "run.started") || !strings.Contains(joinedSSE, "run.step") || !strings.Contains(joinedSSE, "run.completed") {
		t.Errorf("SSE stream missing expected lifecycle events: %s", joinedSSE)
	}

	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	if v := counterValue(mfs, "faber_runs_total", map[string]string{"policy": "ops-hygiene", "phase": "Succeeded", "tier": "0", "trigger": "cloudevent"}); v != 1 {
		t.Errorf("faber_runs_total = %v, want 1", v)
	}
	if v := counterValue(mfs, "faber_tokens_total", map[string]string{"policy": "ops-hygiene", "kind": "cached"}); v != 2400 {
		t.Errorf("faber_tokens_total(cached) = %v, want 2400", v)
	}
	if v := counterValue(mfs, "faber_tool_calls_total", map[string]string{"policy": "ops-hygiene", "tool": "mcp_prometheus_prom_query", "status": "ok"}); v != 1 {
		t.Errorf("faber_tool_calls_total(prom_query) = %v, want 1", v)
	}
	if v := gaugeValue(mfs, "faber_active_runs", map[string]string{"policy": "ops-hygiene", "tier": "0"}); v != 0 {
		t.Errorf("faber_active_runs = %v, want 0", v)
	}

	notifyMu.Lock()
	gotNotifies := len(notifyReqs)
	notifyMu.Unlock()
	if gotNotifies != 1 {
		t.Errorf("expected 1 post-run notify dispatch, got %d", gotNotifies)
	}
}

type notifierFunc func(ctx context.Context, req controller.NotifyRequest) error

func (f notifierFunc) Notify(ctx context.Context, req controller.NotifyRequest) error {
	return f(ctx, req)
}

func counterValue(mfs []*dto.MetricFamily, name string, wantLabels map[string]string) float64 {
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), wantLabels) {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

func gaugeValue(mfs []*dto.MetricFamily, name string, wantLabels map[string]string) float64 {
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), wantLabels) {
				return m.GetGauge().GetValue()
			}
		}
	}
	return -1
}

func labelsMatch(pairs []*dto.LabelPair, want map[string]string) bool {
	got := make(map[string]string, len(pairs))
	for _, p := range pairs {
		got[p.GetName()] = p.GetValue()
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
