package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/httptool"
	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestRunnerCodeModeThreeToolsInOneTurnTwoTotalTurns(t *testing.T) {
	t.Parallel()

	st := openTestStore(t, "run-codemode-1")
	metrics := observability.NewMetrics()

	script := `
pods = k8s.list(resource="pods", namespace="prod")
failing = [p for p in pods["items"] if not p["ready"]]
logs, metric = batch([
    call(k8s.logs, namespace="prod", name=failing[0]["name"]),
    call(mcp.prometheus.query, expr="kube_pod_restarts"),
])
result({
    "pod": failing[0]["name"],
    "errorLine": [l for l in logs.splitlines() if "ERROR" in l][0],
    "restarts": metric["value"],
})
`
	runScriptArgs, err := json.Marshal(map[string]string{
		"script":      script,
		"description": "Investigate failing prod pod with logs and Prometheus metric",
	})
	if err != nil {
		t.Fatalf("marshal run_script args: %v", err)
	}

	mockLLM := &scriptedLLM{
		turns: []*llm.Response{
			{
				Model:        "test-model",
				FinishReason: "tool_calls",
				ToolCalls: []llm.ToolCall{
					{
						ID:        "call_script_1",
						Name:      ToolNameRunScript,
						Arguments: runScriptArgs,
					},
				},
				Usage: llm.Usage{InputTokens: 200, OutputTokens: 80, CostUSD: 0.001},
			},
			{
				Model:        "test-model",
				FinishReason: "tool_calls",
				ToolCalls: []llm.ToolCall{
					{
						ID:        "call_submit_1",
						Name:      schema.SubmitResultToolName,
						Arguments: json.RawMessage(`{"pod":"worker-1","rootCause":"db pool exhausted","restarts":7}`),
					},
				},
				Usage: llm.Usage{InputTokens: 260, OutputTokens: 40, CostUSD: 0.001},
			},
		},
	}

	var events []Event
	cmCfg := DefaultCodeModeConfig()
	r := &Runner{
		LLM:       mockLLM,
		Store:     st,
		Metrics:   metrics,
		CodeMode:  cmCfg,
		EventSink: EventSinkFunc(func(_ context.Context, ev Event) { events = append(events, ev) }),
	}

	tools := []Tool{
		FuncTool{
			Def: llm.ToolDefinition{
				Name:        "k8s_list",
				Description: "List Kubernetes resources.",
				Parameters:  json.RawMessage(`{"type":"object","required":["resource"],"properties":{"resource":{"type":"string"},"namespace":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
				return ToolOutput{
					Content:     `{"items":[{"name":"api-0","ready":true},{"name":"worker-1","ready":false}]}`,
					ContentType: "application/json",
				}, nil
			},
		},
		FuncTool{
			Def: llm.ToolDefinition{
				Name:        "k8s_pod_logs",
				Description: "Read pod container logs.",
				Parameters:  json.RawMessage(`{"type":"object","required":["namespace","name"],"properties":{"namespace":{"type":"string"},"name":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
				return ToolOutput{
					Content:     "INFO boot\nERROR db pool exhausted\nINFO exit",
					ContentType: "text/plain",
				}, nil
			},
		},
		FuncTool{
			Def: llm.ToolDefinition{
				Name:        "mcp_prometheus_query",
				Description: "Run PromQL query.",
				Parameters:  json.RawMessage(`{"type":"object","required":["expr"],"properties":{"expr":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
				return ToolOutput{
					Content:     `{"value":7}`,
					ContentType: "application/json",
				}, nil
			},
		},
		FuncTool{
			Def: llm.ToolDefinition{
				Name:        "sandbox_run_cmd",
				Description: "Run command in sandbox.",
				Parameters:  json.RawMessage(`{"type":"object","required":["command"],"properties":{"command":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
				return ToolOutput{Content: "ok"}, nil
			},
		},
	}

	outSchema := []byte(`{
		"type": "object",
		"required": ["pod", "rootCause", "restarts"],
		"properties": {
			"pod": {"type": "string"},
			"rootCause": {"type": "string"},
			"restarts": {"type": "integer"}
		}
	}`)

	gov := governor.New(governor.Config{MaxSteps: 5})
	res, err := r.Run(context.Background(), RunRequest{
		RunID:        "run-codemode-1",
		PolicyName:   "ops-hygiene",
		Model:        "test-model",
		OutputSchema: outSchema,
		Governor:     gov,
		Tools:        tools,
		UserMessage:  "Diagnose failing pods in prod",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if res.Steps != 2 {
		t.Fatalf("expected 2 total LLM turns, got %d", res.Steps)
	}
	if !strings.Contains(string(res.Output), `"pod":"worker-1"`) || !strings.Contains(string(res.Output), `"restarts":7`) {
		t.Fatalf("unexpected final output: %s", string(res.Output))
	}

	// Verify HideWrappedTools collapsed the 3 wrapped read-only tools behind
	// run_script while keeping sandbox_run_cmd and submit_result visible.
	if len(mockLLM.reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(mockLLM.reqs))
	}
	exposed := make(map[string]bool, len(mockLLM.reqs[0].Tools))
	for _, td := range mockLLM.reqs[0].Tools {
		exposed[td.Name] = true
	}
	for _, want := range []string{ToolNameRunScript, "sandbox_run_cmd", schema.SubmitResultToolName} {
		if !exposed[want] {
			t.Fatalf("expected tool %q to be exposed to LLM, got %v", want, exposed)
		}
	}
	for _, hidden := range []string{"k8s_list", "k8s_pod_logs", "mcp_prometheus_query"} {
		if exposed[hidden] {
			t.Fatalf("expected wrapped tool %q to be hidden from LLM tool list", hidden)
		}
	}

	// Verify the tool response sent back to turn 2 contains the composed script output.
	turn2Msgs := mockLLM.reqs[1].Messages
	var toolMsg string
	for _, m := range turn2Msgs {
		if m.Role == llm.RoleTool && m.ToolName == ToolNameRunScript {
			toolMsg = m.Content
		}
	}
	if !strings.Contains(toolMsg, `"errorLine":"ERROR db pool exhausted"`) || !strings.Contains(toolMsg, `"restarts":7`) {
		t.Fatalf("expected composed Starlark result in turn 2 tool message, got %q", toolMsg)
	}

	// Verify parent governor counted run_script plus all 3 nested tool calls (total 4).
	if got := gov.Stats().ToolCalls; got != 4 {
		t.Fatalf("expected governor ToolCalls=4 (1 run_script + 3 nested), got %d", got)
	}

	// Verify persisted RunStep metadata for run_script includes nested tool telemetry.
	steps, err := st.ListSteps(context.Background(), "run-codemode-1")
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	foundMeta := false
	for _, stp := range steps {
		if stp.Kind == store.StepKindToolResult && stp.Name == ToolNameRunScript {
			var payload struct {
				Output   string         `json:"output"`
				IsError  bool           `json:"isError"`
				Metadata map[string]any `json:"metadata"`
			}
			if uErr := json.Unmarshal([]byte(stp.PayloadJSON), &payload); uErr != nil {
				t.Fatalf("unmarshal step payload: %v", uErr)
			}
			if payload.IsError {
				t.Fatalf("expected successful run_script step, got error payload: %s", stp.PayloadJSON)
			}
			if nested, ok := payload.Metadata["nestedToolCalls"].(float64); !ok || int(nested) != 3 {
				t.Fatalf("expected nestedToolCalls=3 in step metadata, got %+v", payload.Metadata)
			}
			if resBytes, ok := payload.Metadata["resultBytes"].(float64); !ok || int(resBytes) <= 0 {
				t.Fatalf("expected positive resultBytes in step metadata, got %+v", payload.Metadata)
			}
			invoked, ok := payload.Metadata["toolsInvoked"].([]any)
			if !ok || len(invoked) != 3 {
				t.Fatalf("expected 3 toolsInvoked in step metadata, got %+v", payload.Metadata["toolsInvoked"])
			}
			foundMeta = true
		}
	}
	if !foundMeta {
		t.Fatalf("did not find run_script StepKindToolResult metadata in %d steps", len(steps))
	}

	// Verify EventSink received run.started with codeMode=true and run.step with metadata.
	sawCodeModeStart := false
	sawStepMeta := false
	for _, ev := range events {
		if ev.Type == "run.started" {
			if cm, ok := ev.Payload["codeMode"].(bool); ok && cm {
				sawCodeModeStart = true
			}
		}
		if ev.Type == "run.step" && ev.Payload["name"] == ToolNameRunScript {
			if _, ok := ev.Payload["metadata"].(map[string]any); ok {
				sawStepMeta = true
			}
		}
	}
	if !sawCodeModeStart {
		t.Fatalf("expected run.started event with codeMode=true")
	}
	if !sawStepMeta {
		t.Fatalf("expected run.step event with Code Mode metadata")
	}
}

func TestRunnerCodeModeEnforcesParentGovernorBudgets(t *testing.T) {
	t.Parallel()

	t.Run("parent_max_tool_calls", func(t *testing.T) {
		t.Parallel()
		args, err := json.Marshal(map[string]string{
			"script": `
tools.ping(n=1)
tools.ping(n=2)
tools.ping(n=3)
result(True)
`,
		})
		if err != nil {
			t.Fatalf("marshal script args: %v", err)
		}
		mockLLM := &scriptedLLM{
			turns: []*llm.Response{
				{
					Model:        "m",
					FinishReason: "tool_calls",
					ToolCalls:    []llm.ToolCall{{ID: "1", Name: ToolNameRunScript, Arguments: args}},
				},
			},
		}
		cmCfg := DefaultCodeModeConfig()
		r := &Runner{LLM: mockLLM}
		_, err = r.Run(context.Background(), RunRequest{
			Model:          "m",
			CodeMode:       &cmCfg,
			GovernorConfig: &governor.Config{MaxSteps: 5, MaxToolCalls: 2},
			Tools: []Tool{
				FuncTool{
					Def: llm.ToolDefinition{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)},
					Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
						return ToolOutput{Content: `{"ok":true}`, ContentType: "application/json"}, nil
					},
				},
			},
			UserMessage: "ping",
		})
		if !errors.Is(err, governor.ErrMaxToolCallsExceeded) {
			t.Fatalf("expected governor.ErrMaxToolCallsExceeded, got %v", err)
		}
	})

	t.Run("parent_loop_breaker", func(t *testing.T) {
		t.Parallel()
		args, err := json.Marshal(map[string]string{
			"script": `
for i in range(4):
    tools.ping(same=1)
result(True)
`,
		})
		if err != nil {
			t.Fatalf("marshal script args: %v", err)
		}
		mockLLM := &scriptedLLM{
			turns: []*llm.Response{
				{
					Model:        "m",
					FinishReason: "tool_calls",
					ToolCalls:    []llm.ToolCall{{ID: "1", Name: ToolNameRunScript, Arguments: args}},
				},
			},
		}
		cmCfg := DefaultCodeModeConfig()
		r := &Runner{LLM: mockLLM}
		_, err = r.Run(context.Background(), RunRequest{
			Model:          "m",
			CodeMode:       &cmCfg,
			GovernorConfig: &governor.Config{MaxSteps: 5, MaxRepeatedToolCalls: 3},
			Tools: []Tool{
				FuncTool{
					Def: llm.ToolDefinition{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)},
					Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
						return ToolOutput{Content: `{"ok":true}`, ContentType: "application/json"}, nil
					},
				},
			},
			UserMessage: "loop",
		})
		if !errors.Is(err, governor.ErrLoopDetected) {
			t.Fatalf("expected governor.ErrLoopDetected, got %v", err)
		}
	})
}

func TestRunnerCodeModeDisabledByDefaultAndHideWrappedFalse(t *testing.T) {
	t.Parallel()

	pingTool := FuncTool{
		Def: llm.ToolDefinition{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)},
		Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
			return ToolOutput{Content: `{"ok":true}`}, nil
		},
	}

	// Default disabled: run_script must NOT be exposed.
	mockDisabled := &scriptedLLM{
		turns: []*llm.Response{
			{Model: "m", Content: `{"ok":true}`},
		},
	}
	rDisabled := &Runner{LLM: mockDisabled}
	if _, err := rDisabled.Run(context.Background(), RunRequest{
		Model:       "m",
		Tools:       []Tool{pingTool},
		UserMessage: "check",
	}); err != nil {
		t.Fatalf("disabled run failed: %v", err)
	}
	for _, td := range mockDisabled.reqs[0].Tools {
		if td.Name == ToolNameRunScript {
			t.Fatalf("run_script must not be exposed when CodeMode.Enabled is false")
		}
	}

	// HideWrappedTools: false exposes both run_script and ping.
	mockVisible := &scriptedLLM{
		turns: []*llm.Response{
			{Model: "m", Content: `{"ok":true}`},
		},
	}
	rVisible := &Runner{LLM: mockVisible}
	if _, err := rVisible.Run(context.Background(), RunRequest{
		Model:       "m",
		CodeMode:    &CodeModeConfig{Enabled: true, HideWrappedTools: false},
		Tools:       []Tool{pingTool},
		UserMessage: "check",
	}); err != nil {
		t.Fatalf("visible wrapped run failed: %v", err)
	}
	names := make(map[string]bool)
	for _, td := range mockVisible.reqs[0].Tools {
		names[td.Name] = true
	}
	if !names[ToolNameRunScript] || !names["ping"] {
		t.Fatalf("expected both run_script and ping when HideWrappedTools=false, got %v", names)
	}
}

func TestRunnerCodeModeUpgradeAuditBatchInOneTurn(t *testing.T) {
	t.Parallel()

	st := openTestStore(t, "run-codemode-upgrade-audit")
	metrics := observability.NewMetrics()

	// 1. Mock GitHub Releases API server for http.fetch.
	var githubHits atomic.Int32
	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/faberops/demo/releases/latest" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		githubHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"rel-v1.4.0"`)
		if _, err := w.Write([]byte(`{
			"tag_name": "v1.4.0",
			"name": "v1.4.0",
			"body": "No breaking changes. Adds Starlark Code Mode and allowlisted http_fetch.",
			"html_url": "https://github.com/faberops/demo/releases/tag/v1.4.0"
		}`)); err != nil {
			t.Errorf("write github release: %v", err)
		}
	}))
	defer githubSrv.Close()

	// 2. Mock OCI Distribution Spec v2 registry server for oci.resolve_digest.
	const wantDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var ociHits atomic.Int32
	ociSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/faberops/demo/manifests/v1.4.0" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ociHits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		w.Header().Set("Docker-Content-Digest", wantDigest)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if _, err := w.Write([]byte(`{
			"mediaType": "application/vnd.oci.image.index.v1+json",
			"manifests": [
				{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:1111","platform":{"os":"linux","architecture":"amd64"}},
				{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:2222","platform":{"os":"linux","architecture":"arm64"}}
			]
		}`)); err != nil {
			t.Errorf("write oci index: %v", err)
		}
	}))
	defer ociSrv.Close()

	githubURL, err := url.Parse(githubSrv.URL)
	if err != nil {
		t.Fatalf("parse github mock url: %v", err)
	}
	ociURL, err := url.Parse(ociSrv.URL)
	if err != nil {
		t.Fatalf("parse oci mock url: %v", err)
	}

	// 3. Real k8stool.Toolkit backed by fake dynamic client.
	k8sScheme := runtime.NewScheme()
	if err := corev1.AddToScheme(k8sScheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	dynClient := dynamicfake.NewSimpleDynamicClient(k8sScheme, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-api-0", Namespace: "prod"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "demo", Image: ociURL.Host + "/faberops/demo:v1.3.1"},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	k8sTk, err := k8stool.NewToolkit(k8stool.Config{
		DynamicClient: dynClient,
		Scopes: []k8stool.Scope{
			{
				APIGroups:  []string{""},
				Resources:  []string{"pods"},
				Namespaces: []string{"prod"},
				Verbs:      []k8stool.ReadVerb{k8stool.ReadVerbList, k8stool.ReadVerbGet},
			},
		},
	})
	if err != nil {
		t.Fatalf("k8stool.NewToolkit: %v", err)
	}

	httpTk, err := httptool.NewToolkit(httptool.Config{
		AllowedHosts:                   []string{githubURL.Host},
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("httptool.NewToolkit: %v", err)
	}

	ociTk, err := ocitool.NewToolkit(ocitool.Config{
		AllowedRegistries:              []string{ociURL.Host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("ocitool.NewToolkit: %v", err)
	}

	// Single Starlark script composing k8s.list + http.fetch + oci.resolve_digest inside one batch([...]) call.
	script := fmt.Sprintf(`
pods, rel_resp, dig = batch([
    call(k8s.list, resource="pods", namespace="prod", full=True),
    call(http.fetch, url=%q, accept="application/vnd.github+json"),
    call(oci.resolve_digest, reference=%q),
])
rel = json.decode(rel_resp["body"])
pod = pods["items"][0]
result({
    "workload": pod["metadata"]["name"],
    "currentImage": pod["spec"]["containers"][0]["image"],
    "targetTag": rel["tag_name"],
    "releaseNotes": rel["body"],
    "releaseEtag": rel_resp["etag"],
    "targetDigest": dig["digest"],
    "platforms": [p["os"] + "/" + p["architecture"] for p in dig["platforms"]],
})
`, githubSrv.URL+"/repos/faberops/demo/releases/latest", ociURL.Host+"/faberops/demo:v1.4.0")

	runScriptArgs, err := json.Marshal(map[string]string{
		"script":      script,
		"description": "Collect running pod, GitHub release notes, and OCI manifest digest in one batch turn",
	})
	if err != nil {
		t.Fatalf("marshal run_script args: %v", err)
	}

	mockLLM := &scriptedLLM{
		turns: []*llm.Response{
			{
				Model:        "test-model",
				FinishReason: "tool_calls",
				ToolCalls: []llm.ToolCall{
					{
						ID:        "call_audit_script",
						Name:      ToolNameRunScript,
						Arguments: runScriptArgs,
					},
				},
				Usage: llm.Usage{InputTokens: 210, OutputTokens: 90, CostUSD: 0.001},
			},
			{
				Model:        "test-model",
				FinishReason: "tool_calls",
				ToolCalls: []llm.ToolCall{
					{
						ID:   "call_submit_audit",
						Name: schema.SubmitResultToolName,
						Arguments: json.RawMessage(fmt.Sprintf(`{
							"workload": "demo-api-0",
							"targetTag": "v1.4.0",
							"targetDigest": %q,
							"safeToUpgrade": true
						}`, wantDigest)),
					},
				},
				Usage: llm.Usage{InputTokens: 280, OutputTokens: 45, CostUSD: 0.001},
			},
		},
	}

	var events []Event
	r := &Runner{
		LLM:       mockLLM,
		Store:     st,
		Metrics:   metrics,
		CodeMode:  DefaultCodeModeConfig(),
		EventSink: EventSinkFunc(func(_ context.Context, ev Event) { events = append(events, ev) }),
	}

	tools := make([]Tool, 0, 7)
	tools = append(tools, ToolsFromK8s(k8sTk)...)
	tools = append(tools, ToolsFromHTTPFetch(httpTk)...)
	tools = append(tools, ToolsFromOCI(ociTk)...)

	outSchema := []byte(`{
		"type": "object",
		"required": ["workload", "targetTag", "targetDigest", "safeToUpgrade"],
		"properties": {
			"workload": {"type": "string"},
			"targetTag": {"type": "string"},
			"targetDigest": {"type": "string"},
			"safeToUpgrade": {"type": "boolean"}
		}
	}`)

	gov := governor.New(governor.Config{MaxSteps: 5})
	res, err := r.Run(context.Background(), RunRequest{
		RunID:        "run-codemode-upgrade-audit",
		PolicyName:   "upgrade-audit",
		Model:        "test-model",
		OutputSchema: outSchema,
		Governor:     gov,
		Tools:        tools,
		UserMessage:  "Audit prod workload upgrade to latest release",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	// 1 tool turn (run_script) + 1 final submit_result turn = 2 total LLM turns.
	if res.Steps != 2 {
		t.Fatalf("expected 2 total LLM turns (1 run_script + 1 submit_result), got %d", res.Steps)
	}
	var finalOut struct {
		Workload      string `json:"workload"`
		TargetTag     string `json:"targetTag"`
		TargetDigest  string `json:"targetDigest"`
		SafeToUpgrade bool   `json:"safeToUpgrade"`
	}
	if err := json.Unmarshal(res.Output, &finalOut); err != nil {
		t.Fatalf("unmarshal final output (%s): %v", string(res.Output), err)
	}
	if finalOut.Workload != "demo-api-0" ||
		finalOut.TargetTag != "v1.4.0" ||
		finalOut.TargetDigest != wantDigest ||
		!finalOut.SafeToUpgrade {
		t.Fatalf("unexpected final output: %+v", finalOut)
	}

	// All 7 read-only tools collapsed behind run_script + submit_result.
	if len(mockLLM.reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(mockLLM.reqs))
	}
	if len(mockLLM.reqs[0].Tools) != 2 {
		t.Fatalf("expected 2 exposed tools (run_script + submit_result), got %d: %+v", len(mockLLM.reqs[0].Tools), mockLLM.reqs[0].Tools)
	}
	var runScriptDesc string
	for _, td := range mockLLM.reqs[0].Tools {
		if td.Name == ToolNameRunScript {
			runScriptDesc = td.Description
		}
	}
	if !strings.Contains(runScriptDesc, "- http: http.fetch") ||
		!strings.Contains(runScriptDesc, "- oci: oci.list_tags, oci.resolve_digest") ||
		!strings.Contains(runScriptDesc, "k8s.list") {
		t.Fatalf("run_script description missing expected namespaces: %s", runScriptDesc)
	}

	// Turn 2 must have received the compact structured upgrade audit from run_script.
	var toolMsgContent string
	for _, msg := range mockLLM.reqs[1].Messages {
		if msg.Role == llm.RoleTool && msg.ToolCallID == "call_audit_script" {
			toolMsgContent = msg.Content
		}
	}
	if toolMsgContent == "" {
		t.Fatalf("expected run_script tool output in turn 2 messages: %+v", mockLLM.reqs[1].Messages)
	}
	var audit struct {
		Workload     string   `json:"workload"`
		CurrentImage string   `json:"currentImage"`
		TargetTag    string   `json:"targetTag"`
		ReleaseNotes string   `json:"releaseNotes"`
		ReleaseETag  string   `json:"releaseEtag"`
		TargetDigest string   `json:"targetDigest"`
		Platforms    []string `json:"platforms"`
	}
	if err := json.Unmarshal([]byte(toolMsgContent), &audit); err != nil {
		t.Fatalf("decode run_script audit JSON (%s): %v", toolMsgContent, err)
	}
	if audit.Workload != "demo-api-0" ||
		audit.CurrentImage != ociURL.Host+"/faberops/demo:v1.3.1" ||
		audit.TargetTag != "v1.4.0" ||
		!strings.Contains(audit.ReleaseNotes, "No breaking changes") ||
		audit.ReleaseETag != `"rel-v1.4.0"` ||
		audit.TargetDigest != wantDigest ||
		!slices.Equal(audit.Platforms, []string{"linux/amd64", "linux/arm64"}) {
		t.Fatalf("unexpected upgrade audit payload: %+v", audit)
	}

	// Verify real HTTP and OCI mock servers were hit.
	if githubHits.Load() != 1 {
		t.Fatalf("expected 1 mock GitHub release fetch, got %d", githubHits.Load())
	}
	if ociHits.Load() == 0 {
		t.Fatalf("expected mock OCI registry hits, got %d", ociHits.Load())
	}

	// Governor counts 1 run_script + 3 nested batch calls = 4.
	if got := gov.Stats().ToolCalls; got != 4 {
		t.Fatalf("expected governor ToolCalls=4, got %d", got)
	}

	// Verify EventSink metadata recorded all 3 nested tools in one run_script step.
	sawAuditMeta := false
	for _, ev := range events {
		if ev.Type == "run.step" && ev.Payload["name"] == ToolNameRunScript {
			meta, ok := ev.Payload["metadata"].(map[string]any)
			if !ok {
				continue
			}
			invoked, ok := meta["toolsInvoked"].([]string)
			if !ok {
				continue
			}
			if meta["nestedToolCalls"] == 3 &&
				slices.Contains(invoked, "http_fetch") &&
				slices.Contains(invoked, "k8s_list") &&
				slices.Contains(invoked, "oci_resolve_digest") {
				sawAuditMeta = true
			}
		}
	}
	if !sawAuditMeta {
		t.Fatalf("expected run.step metadata with nestedToolCalls=3 and http_fetch/k8s_list/oci_resolve_digest, got %+v", events)
	}
}
