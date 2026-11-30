package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/faberops/faber/pkg/engine"
)

type scriptedLLM struct {
	turns []*engine.LLMResponse
	idx   int
}

func (s *scriptedLLM) Generate(_ context.Context, _ engine.LLMRequest) (*engine.LLMResponse, error) {
	if s.idx >= len(s.turns) {
		return nil, fmt.Errorf("unexpected LLM turn %d", s.idx+1)
	}
	resp := s.turns[s.idx]
	s.idx++
	return resp, nil
}

// ExampleRunner_Run demonstrates running an offline bounded ReAct loop with a
// mock LLMClient, a custom Tool, a Governor, a StrictSchema, and an EventSink.
func ExampleRunner_Run() {
	mockLLM := &scriptedLLM{
		turns: []*engine.LLMResponse{
			{
				Model:        "mock-model",
				FinishReason: "tool_calls",
				ToolCalls: []engine.ToolCall{
					{
						ID:        "call-1",
						Name:      "inspect_service",
						Arguments: json.RawMessage(`{"service":"payments"}`),
					},
				},
				Usage: engine.Usage{InputTokens: 120, OutputTokens: 30, CostUSD: 0.0005},
			},
			{
				Model:        "mock-model",
				FinishReason: "tool_calls",
				ToolCalls: []engine.ToolCall{
					{
						ID:        "call-2",
						Name:      engine.SubmitResultToolName,
						Arguments: json.RawMessage(`{"service":"payments","healthy":true,"summary":"payments responded 200 OK"}`),
					},
				},
				Usage: engine.Usage{InputTokens: 180, OutputTokens: 45, CostUSD: 0.0007},
			},
		},
	}

	inspectTool := engine.FuncTool{
		Def: engine.ToolDefinition{
			Name:        "inspect_service",
			Description: "Inspect health status of a named service.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"required": ["service"],
				"properties": {
					"service": {"type": "string"}
				}
			}`),
		},
		Fn: func(_ context.Context, args json.RawMessage) (engine.ToolOutput, error) {
			var in struct {
				Service string `json:"service"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return engine.ToolOutput{Content: err.Error(), IsError: true}, err
			}
			return engine.ToolOutput{
				Content:     fmt.Sprintf(`{"service":%q,"status":"200 OK"}`, in.Service),
				ContentType: "application/json",
			}, nil
		},
	}

	outSchema, err := engine.NewStrictSchema([]byte(`{
		"type": "object",
		"required": ["service", "healthy", "summary"],
		"properties": {
			"service": {"type": "string"},
			"healthy": {"type": "boolean"},
			"summary": {"type": "string"}
		}
	}`))
	if err != nil {
		panic(err)
	}

	gov := engine.NewGovernor(engine.GovernorConfig{
		MaxSteps:    5,
		MaxCostUSD:  0.10,
		WallTimeout: 10 * time.Second,
	})

	var eventTypes []string
	r, err := engine.NewRunner(engine.RunnerConfig{
		LLM: mockLLM,
		EventSink: engine.EventSinkFunc(func(_ context.Context, ev engine.Event) {
			eventTypes = append(eventTypes, ev.Type)
		}),
	})
	if err != nil {
		panic(err)
	}

	res, err := r.Run(context.Background(), engine.RunRequest{
		RunID:        "example-run-1",
		PolicyName:   "service-health-check",
		Model:        "mock-model",
		SystemPrompt: "Inspect the service and call submit_result with your verdict.",
		UserMessage:  "Check payments service health.",
		OutputSchema: outSchema,
		Governor:     gov,
		Tools:        []engine.Tool{inspectTool},
	})
	if err != nil {
		panic(err)
	}

	fmt.Printf("steps=%d healthy_schema_ok=%t\n", res.Steps, outSchema.Validate(res.Output) == nil)
	fmt.Printf("output=%s\n", string(res.Output))
	fmt.Printf("events=%s\n", strings.Join(eventTypes, ","))
	// Output:
	// steps=2 healthy_schema_ok=true
	// output={"service":"payments","healthy":true,"summary":"payments responded 200 OK"}
	// events=run.started,run.step,run.step,run.step,run.step,run.step,run.step,run.completed
}

// ExampleStrictSchema demonstrates compiling and validating payloads against a
// strict JSON Schema with additionalProperties disallowed automatically.
func ExampleStrictSchema() {
	s, err := engine.NewStrictSchema([]byte(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "enum": ["noop", "patch"]}
		}
	}`))
	if err != nil {
		panic(err)
	}

	fmt.Printf("valid=%t\n", s.Validate([]byte(`{"action":"patch"}`)) == nil)
	fmt.Printf("extra_field_rejected=%t\n", s.Validate([]byte(`{"action":"patch","extra":1}`)) != nil)
	// Output:
	// valid=true
	// extra_field_rejected=true
}
