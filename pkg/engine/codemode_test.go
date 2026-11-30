package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/pkg/engine"
)

type recordingLLM struct {
	turns []*engine.LLMResponse
	reqs  []engine.LLMRequest
	idx   int
}

func (m *recordingLLM) Generate(_ context.Context, req engine.LLMRequest) (*engine.LLMResponse, error) {
	m.reqs = append(m.reqs, req)
	if m.idx >= len(m.turns) {
		return nil, errors.New("recordingLLM: out of scripted turns")
	}
	resp := m.turns[m.idx]
	m.idx++
	return resp, nil
}

func TestSDKCodeModeThreeToolsInOneTurnTwoTotalTurns(t *testing.T) {
	t.Parallel()

	outSchema, err := engine.NewStrictSchema([]byte(`{
		"type": "object",
		"required": ["service", "errorCount", "latestTag"],
		"properties": {
			"service": {"type": "string"},
			"errorCount": {"type": "integer"},
			"latestTag": {"type": "string"}
		}
	}`))
	if err != nil {
		t.Fatalf("compile output schema: %v", err)
	}

	script := `
pods = k8s.list(resource="pods", namespace="default")
bad = [p["name"] for p in pods["items"] if not p["ready"]]
logs, tags = batch([
    call(k8s.logs, namespace="default", name=bad[0]),
    call(oci.list_tags, repository="ghcr.io/faberops/demo"),
])
errs = [line for line in logs.splitlines() if "ERROR" in line]
result({
    "service": bad[0],
    "errorCount": len(errs),
    "latestTag": tags["tags"][-1],
})
`
	runScriptArgs, err := json.Marshal(map[string]string{
		"script":      script,
		"description": "Collect pod list, logs, and latest OCI tag in one turn",
	})
	if err != nil {
		t.Fatalf("marshal script args: %v", err)
	}

	mock := &recordingLLM{
		turns: []*engine.LLMResponse{
			{
				Model:        "sdk-mock",
				FinishReason: "tool_calls",
				ToolCalls: []engine.ToolCall{
					{
						ID:        "tc_1",
						Name:      engine.ToolNameRunScript,
						Arguments: runScriptArgs,
					},
				},
				Usage: engine.Usage{InputTokens: 120, OutputTokens: 60, CostUSD: 0.001},
			},
			{
				Model:        "sdk-mock",
				FinishReason: "tool_calls",
				ToolCalls: []engine.ToolCall{
					{
						ID:        "tc_2",
						Name:      engine.SubmitResultToolName,
						Arguments: json.RawMessage(`{"service":"demo-0","errorCount":2,"latestTag":"v1.4.0"}`),
					},
				},
				Usage: engine.Usage{InputTokens: 160, OutputTokens: 30, CostUSD: 0.001},
			},
		},
	}

	var events []engine.Event
	r, err := engine.NewRunner(engine.RunnerConfig{
		LLM:      mock,
		CodeMode: engine.DefaultCodeModeConfig(),
		EventSink: engine.EventSinkFunc(func(_ context.Context, ev engine.Event) {
			events = append(events, ev)
		}),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	tools := []engine.Tool{
		engine.FuncTool{
			Def: engine.ToolDefinition{
				Name:        "k8s_list",
				Description: "List Kubernetes resources.",
				Parameters:  json.RawMessage(`{"type":"object","required":["resource"],"properties":{"resource":{"type":"string"},"namespace":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (engine.ToolOutput, error) {
				return engine.ToolOutput{
					Content:     `{"items":[{"name":"demo-0","ready":false},{"name":"demo-1","ready":true}]}`,
					ContentType: "application/json",
				}, nil
			},
		},
		engine.FuncTool{
			Def: engine.ToolDefinition{
				Name:        "k8s_pod_logs",
				Description: "Read pod logs.",
				Parameters:  json.RawMessage(`{"type":"object","required":["namespace","name"],"properties":{"namespace":{"type":"string"},"name":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (engine.ToolOutput, error) {
				return engine.ToolOutput{
					Content:     "INFO start\nERROR failed connect\nERROR retry limit\n",
					ContentType: "text/plain",
				}, nil
			},
		},
		engine.FuncTool{
			Def: engine.ToolDefinition{
				Name:        "oci_list_tags",
				Description: "List OCI tags.",
				Parameters:  json.RawMessage(`{"type":"object","required":["repository"],"properties":{"repository":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (engine.ToolOutput, error) {
				return engine.ToolOutput{
					Content:     `{"tags":["v1.3.0","v1.4.0"]}`,
					ContentType: "application/json",
				}, nil
			},
		},
		engine.FuncTool{
			Def: engine.ToolDefinition{
				Name:        "sandbox_write_file",
				Description: "Write file in sandbox.",
				Parameters:  json.RawMessage(`{"type":"object","required":["path","content"],"properties":{"path":{"type":"string"},"content":{"type":"string"}}}`),
			},
			Fn: func(_ context.Context, _ json.RawMessage) (engine.ToolOutput, error) {
				return engine.ToolOutput{Content: "ok"}, nil
			},
		},
	}

	gov := engine.NewGovernor(engine.GovernorConfig{
		MaxSteps:    4,
		WallTimeout: 10 * time.Second,
	})

	res, err := r.Run(context.Background(), engine.RunRequest{
		RunID:        "sdk-cm-1",
		PolicyName:   "sdk-codemode",
		Model:        "sdk-mock",
		OutputSchema: outSchema,
		Governor:     gov,
		Tools:        tools,
		UserMessage:  "Check failing demo pod and latest tag",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if res.Steps != 2 {
		t.Fatalf("expected 2 total LLM turns, got %d", res.Steps)
	}
	if !strings.Contains(string(res.Output), `"service":"demo-0"`) || !strings.Contains(string(res.Output), `"errorCount":2`) || !strings.Contains(string(res.Output), `"latestTag":"v1.4.0"`) {
		t.Fatalf("unexpected SDK output: %s", string(res.Output))
	}

	// Verify 3 wrapped tools were collapsed behind run_script while
	// sandbox_write_file and submit_result remained exposed.
	if len(mock.reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(mock.reqs))
	}
	if len(mock.reqs[0].Tools) != 3 {
		t.Fatalf("expected 3 exposed tools (run_script, sandbox_write_file, submit_result), got %d: %+v", len(mock.reqs[0].Tools), mock.reqs[0].Tools)
	}

	// Verify governor tracked 1 run_script + 3 nested tool calls.
	if got := gov.Stats().ToolCalls; got != 4 {
		t.Fatalf("expected governor ToolCalls=4, got %d", got)
	}

	// Verify EventSink received Code Mode step metadata with 3 nested calls.
	sawNestedMeta := false
	for _, ev := range events {
		if ev.Type == "run.step" && ev.Payload["name"] == engine.ToolNameRunScript {
			meta, ok := ev.Payload["metadata"].(map[string]any)
			if ok && meta["nestedToolCalls"] == 3 {
				sawNestedMeta = true
			}
		}
	}
	if !sawNestedMeta {
		t.Fatalf("expected EventSink run.step metadata with nestedToolCalls=3, got events: %+v", events)
	}
}

func TestSDKOCIAndHTTPFetchToolkits(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/faberops/demo/tags/list":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"name":"faberops/demo","tags":["v1.4.0"]}`)); err != nil {
				t.Errorf("write tags: %v", err)
			}
		case "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"sdk-1"`)
			if _, err := w.Write([]byte(`{"tag_name":"v1.4.0"}`)); err != nil {
				t.Errorf("write release: %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse mock url: %v", err)
	}

	ociTk, err := engine.NewOCIToolkit(engine.OCIConfig{
		AllowedRegistries:              []string{u.Host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewOCIToolkit: %v", err)
	}
	httpTk, err := engine.NewHTTPFetchToolkit(engine.HTTPFetchConfig{
		AllowedHosts:                   []string{u.Host},
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewHTTPFetchToolkit: %v", err)
	}

	ociTools := engine.ToolsFromOCI(ociTk)
	httpTools := engine.ToolsFromHTTPFetch(httpTk)
	if len(ociTools) != 2 || len(httpTools) != 1 {
		t.Fatalf("unexpected SDK tool counts: oci=%d http=%d", len(ociTools), len(httpTools))
	}

	out, err := httpTools[0].Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/releases/latest"}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, `"statusCode":200`) {
		t.Fatalf("SDK http_fetch unexpected result: out=%+v err=%v", out, err)
	}
}
