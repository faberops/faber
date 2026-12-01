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

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

// TestTier0OfflineEndToEnd proves the complete Stage 1 Tier 0 pipeline offline:
// CloudEvent webhook -> CEL match/input/dedupeKey -> RemediationRun -> Settling ->
// Running -> Streamable HTTP MCP tool call (SSE + session ID) -> staged output
// truncation to SQLite artifact -> forced submit_result strict schema validation ->
// compact status (<64 KiB) + SQLite steps + live SSE events + Prometheus metrics +
// deterministic post-run CEL route.
func TestTier0OfflineEndToEnd(t *testing.T) {
	ctx := context.Background()

	// 1. Real SQLite WAL store + isolated Prometheus registry.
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

	// 2. Mock Streamable HTTP MCP server returning an oversized payload (> toolOutputBytes)
	//    via text/event-stream with Mcp-Session-Id.
	oversizedMetrics := strings.Repeat("container_memory_working_set_bytes{namespace=\"observability\",pod=\"prom-0\"} 536870912\n", 120) // ~10 KiB > 2048 cap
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

	// 3. Mock LiteLLM OpenAI-compatible server driving 2 turns:
	//    Turn 1: calls mcp_prometheus_prom_query after checking prefix cache key, repo standards and layer 3 history.
	//    Turn 2: verifies truncated inline tool stub and submits schema-valid result via submit_result.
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

	// 4. Fake Kubernetes cluster with GitOpsRepository, MaintenancePolicy, Secrets and ConfigMap.
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1alpha1: %v", err)
	}

	now := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&faberv1alpha1.GitOpsRepository{},
			&faberv1alpha1.MaintenancePolicy{},
			&faberv1alpha1.RemediationRun{},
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
			&faberv1alpha1.GitOpsRepository{
				ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber", Generation: 1},
				Spec: faberv1alpha1.GitOpsRepositorySpec{
					GitHub: &faberv1alpha1.GitHubConfig{
						Owner:               "janpuc",
						Repo:                "home-ops",
						DefaultBranch:       "main",
						AppID:               12345,
						InstallationID:      67890,
						PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
					},
					Context: &faberv1alpha1.RepoContextConfig{
						Inline:       "Repository uses Flux v2 under kubernetes/apps.",
						ConfigMapRef: &faberv1alpha1.ConfigMapKeyRef{Name: "home-ops-standards", Key: "standards.md"},
					},
				},
			},
			&faberv1alpha1.MaintenancePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber", Generation: 1},
				Spec: faberv1alpha1.MaintenancePolicySpec{
					RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
					Model: faberv1alpha1.ModelConfig{
						EndpointRef: &faberv1alpha1.ModelEndpointConfig{
							BaseURL:         llmSrv.URL,
							Protocol:        faberv1alpha1.ModelProtocolOpenAI,
							APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
						},
						Primary:         "opencode-go/deepseek-v4.1-flash",
						ReasoningEffort: "medium",
						MaxOutputTokens: 4096,
					},
					Triggers: []faberv1alpha1.TriggerSpec{
						{
							Name: "cloudevent-audit",
							Webhook: &faberv1alpha1.WebhookTrigger{
								Path:          "/ops-hygiene",
								CloudEvent:    true,
								AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "faber-webhook-auth", Key: "secret"},
								Match:         `event.type == "homelab.hygiene.requested"`,
								Input:         `{"namespace": event.data.namespace, "target": event.data.target}`,
							},
						},
					},
					Policy: faberv1alpha1.ExecutionPolicy{
						DedupeKey:     `input.namespace + "/" + input.target`,
						SettleWindow:  &metav1.Duration{Duration: 15 * time.Second},
						MaxConcurrent: 1,
					},
					Limits: faberv1alpha1.RunLimits{
						MaxSteps:        6,
						MaxCostUSD:      "0.10",
						ToolOutputBytes: 2048,
					},
					SystemPrompt: "Investigate Alertmanager silences and memory usage, then call submit_result.",
					Tools: faberv1alpha1.ToolsConfig{
						MCP: []faberv1alpha1.MCPServerConfig{
							{
								Name:          "prometheus",
								URL:           mcpSrv.URL,
								AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "faber-mcp-auth", Key: "token"},
								AllowTools:    []string{"prom_query"},
							},
						},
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
					Routes: []faberv1alpha1.RouteRule{
						{
							Name:   "notify-on-finding",
							When:   `output.action == "notify"`,
							Action: faberv1alpha1.RouteActionNotify,
							Target: "ops-channel",
						},
						{
							Name:     "trigger-followup",
							When:     `output.action == "notify"`,
							Action:   faberv1alpha1.RouteActionTriggerPolicy,
							Target:   "ops-followup",
							MaxDepth: 1,
						},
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

	// Reconcile GitOpsRepository and MaintenancePolicy so webhook routes register cleanly.
	repoRec := &controller.GitOpsRepositoryReconciler{Client: k8sClient, Scheme: scheme}
	if _, err := repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "home-ops"}}); err != nil {
		t.Fatalf("reconcile repo: %v", err)
	}
	polRec := &controller.MaintenancePolicyReconciler{
		Client:  k8sClient,
		Scheme:  scheme,
		CEL:     celEval,
		Webhook: whHandler,
	}
	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene"}}); err != nil {
		t.Fatalf("reconcile policy: %v", err)
	}

	// 5. Mount WebhookHandler onto real ui.Server and start an HTTP server for both
	//    POST /webhooks/ops-hygiene and live GET /api/v1/events SSE streaming.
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

	// 6. Send signed CloudEvent v1.0 POST to /webhooks/ops-hygiene.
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

	// Ensure CreationTimestamp is set on the fake CR for deterministic settleWindow testing.
	runKey := types.NamespacedName{Namespace: "faber", Name: whAck.RunName}
	var createdRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, runKey, &createdRun); err != nil {
		t.Fatalf("get created run: %v", err)
	}
	createdRun.CreationTimestamp = metav1.NewTime(now)
	if err := k8sClient.Update(ctx, &createdRun); err != nil {
		t.Fatalf("stamp creationTimestamp: %v", err)
	}

	// 7. Reconcile RemediationRun: Settling -> advance clock -> Running -> Succeeded.
	runRec := &controller.RemediationRunReconciler{
		Client:  k8sClient,
		Scheme:  scheme,
		Store:   st,
		Metrics: metrics,
		CEL:     celEval,
		Assembler: &gitopscontext.Assembler{
			K8sReader: k8sClient,
			Store:     st,
		},
		Now: func() time.Time { return now },
	}

	settleRes, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: runKey})
	if err != nil {
		t.Fatalf("reconcile settle: %v", err)
	}
	if settleRes.RequeueAfter <= 0 {
		t.Fatalf("expected settle requeue, got %+v", settleRes)
	}

	now = now.Add(20 * time.Second)
	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: runKey}); err != nil {
		t.Fatalf("reconcile run execution: %v", err)
	}

	// 8. Verify RemediationRun compact status (<64 KiB etcd cap) and structured output.
	var finalRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, runKey, &finalRun); err != nil {
		t.Fatalf("get final run: %v", err)
	}
	if finalRun.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("final phase = %q (error=%q), want Succeeded", finalRun.Status.Phase, finalRun.Status.Error)
	}
	if err := faberv1alpha1.ValidateStatusSize(&finalRun.Status); err != nil {
		t.Fatalf("status violates 64 KiB etcd cap: %v", err)
	}
	if finalRun.Status.Steps != 2 || finalRun.Status.Tier != 0 || finalRun.Status.TranscriptRef == "" {
		t.Fatalf("unexpected run metadata: steps=%d tier=%d transcriptRef=%q", finalRun.Status.Steps, finalRun.Status.Tier, finalRun.Status.TranscriptRef)
	}
	if finalRun.Status.Usage == nil || finalRun.Status.Usage.CachedTokens != 2400 || finalRun.Status.Usage.CostUSD != "0.010000" {
		t.Fatalf("unexpected usage: %+v", finalRun.Status.Usage)
	}
	if finalRun.Status.SuggestedRule != "Require explicit expiry labels on silences." {
		t.Errorf("unexpected suggestedRule: %q", finalRun.Status.SuggestedRule)
	}
	if err := schema.ValidateOutput(
		[]byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string","enum":["noop","notify","open_pr"]},"summary":{"type":"string"}}}`),
		finalRun.Status.Output.Raw,
	); err != nil {
		t.Fatalf("final status output failed schema validation: %v", err)
	}

	// 9. Verify MCP allowlist + session propagation + oversized output truncation to SQLite artifact.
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
	// Verify curated repo standards + layer 3 prior run history + prompt_cache_key + allowlisted tool only.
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

	// 10. Verify live SSE subscriber received run.started, run.step and run.completed.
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

	// 11. Verify Prometheus metrics updated accurately.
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

	// 12. Verify deterministic post-run TriggerPolicy route spawned ops-followup at depth 1.
	var allRuns faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &allRuns); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	foundFollowUp := false
	for i := range allRuns.Items {
		r := &allRuns.Items[i]
		if r.Spec.PolicyRef.Name == "ops-followup" && r.Annotations[controller.AnnotationTriggerDepth] == "1" {
			foundFollowUp = true
		}
	}
	if !foundFollowUp {
		t.Error("expected post-run TriggerPolicy route to create ops-followup RemediationRun at depth 1")
	}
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
