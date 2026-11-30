package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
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
