package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
)

type dynamicMockLLM struct {
	calls []llm.Request
	fn    func(ctx context.Context, call int, req llm.Request) (*llm.Response, error)
}

type simpleTool struct {
	def llm.ToolDefinition
	fn  func(context.Context, json.RawMessage) (ToolOutput, error)
}

func (s *simpleTool) Definition() llm.ToolDefinition { return s.def }
func (s *simpleTool) Execute(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	return s.fn(ctx, args)
}

func (m *dynamicMockLLM) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	m.calls = append(m.calls, req)
	return m.fn(ctx, len(m.calls), req)
}

func TestRunner_BeforeSubmit_SelfCorrectsInsideLoop(t *testing.T) {
	var submitChecks int
	mock := &dynamicMockLLM{
		fn: func(_ context.Context, call int, req llm.Request) (*llm.Response, error) {
			switch call {
			case 1:
				return &llm.Response{
					Model: "m-primary",
					ToolCalls: []llm.ToolCall{{
						ID:        "sub-1",
						Name:      "submit_result",
						Arguments: json.RawMessage(`{"action":"open_pr","summary":"first attempt"}`),
					}},
				}, nil
			case 2:
				// Verify the verification feedback was fed back into the conversation.
				last := req.Messages[len(req.Messages)-1]
				if !strings.Contains(last.Content, "disallowed_field") {
					t.Fatalf("expected verification feedback in tool message, got %q", last.Content)
				}
				return &llm.Response{
					Model: "m-primary",
					ToolCalls: []llm.ToolCall{{
						ID:        "sub-2",
						Name:      "submit_result",
						Arguments: json.RawMessage(`{"action":"open_pr","summary":"fixed attempt"}`),
					}},
				}, nil
			default:
				return nil, errors.New("unexpected extra turn")
			}
		},
	}
	r := &Runner{LLM: mock}
	pingTool := &simpleTool{
		def: llm.ToolDefinition{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)},
		fn:  func(context.Context, json.RawMessage) (ToolOutput, error) { return ToolOutput{Content: "pong"}, nil },
	}
	res, err := r.Run(context.Background(), RunRequest{
		Model:       "m-primary",
		UserMessage: "fix deployment",
		Tools:       []Tool{pingTool},
		BeforeSubmit: func(_ context.Context, _ json.RawMessage, _ SandboxSession) (string, error) {
			submitChecks++
			if submitChecks == 1 {
				return "- [disallowed_field] app.yaml: only resources.limits.cpu may change", nil
			}
			return "", nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if submitChecks != 2 || !strings.Contains(string(res.Output), "fixed attempt") {
		t.Fatalf("expected 2 checks and fixed output, got checks=%d output=%s", submitChecks, string(res.Output))
	}
}

func TestRunner_PerTurnTimeoutRetriesOnFallback(t *testing.T) {
	mock := &dynamicMockLLM{
		fn: func(ctx context.Context, call int, req llm.Request) (*llm.Response, error) {
			if call == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if req.Model != "m-fallback" {
				t.Fatalf("expected retry on fallback model, got %q", req.Model)
			}
			return &llm.Response{Model: req.Model, Content: `{"ok":true}`}, nil
		},
	}
	r := &Runner{LLM: mock}
	res, err := r.Run(context.Background(), RunRequest{
		Model:          "m-primary",
		FallbackModel:  "m-fallback",
		PerTurnTimeout: 25 * time.Millisecond,
		UserMessage:    "check",
	})
	if err != nil {
		t.Fatalf("expected fallback retry to succeed, got %v", err)
	}
	if !res.UsedFallback || res.Model != "m-fallback" {
		t.Fatalf("expected UsedFallback=true and Model=m-fallback, got %+v", res)
	}
}

func TestRunner_StallDetectorAbortsRepeatedError(t *testing.T) {
	mock := &dynamicMockLLM{
		fn: func(_ context.Context, call int, _ llm.Request) (*llm.Response, error) {
			// Different argument each turn so loop detector does not fire, only error stall detector.
			return &llm.Response{
				Model: "m-primary",
				ToolCalls: []llm.ToolCall{{
					ID:        "tc",
					Name:      "fail_tool",
					Arguments: json.RawMessage(`{"attempt":` + string(rune('0'+call)) + `}`),
				}},
			}, nil
		},
	}
	failTool := &simpleTool{
		def: llm.ToolDefinition{Name: "fail_tool", Parameters: json.RawMessage(`{"type":"object"}`)},
		fn: func(context.Context, json.RawMessage) (ToolOutput, error) {
			return ToolOutput{Content: "fatal: ambiguous argument HEAD~1", IsError: true}, nil
		},
	}
	r := &Runner{LLM: mock}
	_, err := r.Run(context.Background(), RunRequest{
		Model:       "m-primary",
		UserMessage: "inspect",
		Tools:       []Tool{failTool},
		GovernorConfig: &governor.Config{
			MaxSteps:          10,
			MaxRepeatedErrors: 3,
		},
	})
	if !errors.Is(err, governor.ErrStalled) {
		t.Fatalf("expected governor.ErrStalled, got %v", err)
	}
	if len(mock.calls) != 3 {
		t.Fatalf("expected abort at 3rd identical failure, ran %d turns", len(mock.calls))
	}
}

func TestRunner_BeforeLoop_InjectsDeterministicGatherContext(t *testing.T) {
	mock := &dynamicMockLLM{
		fn: func(_ context.Context, _ int, req llm.Request) (*llm.Response, error) {
			if len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Content, "Offline PR validation PASSED") {
				t.Fatalf("expected deterministic gather context in Turn 1 user message, got %+v", req.Messages)
			}
			return &llm.Response{Model: "m-primary", Content: `{"ok":true}`}, nil
		},
	}
	r := &Runner{LLM: mock}
	_, err := r.Run(context.Background(), RunRequest{
		Model:       "m-primary",
		UserMessage: "Review PR #42",
		BeforeLoop: func(_ context.Context, _ SandboxSession) (string, error) {
			return "## Deterministic Gather Checks\nOffline PR validation PASSED", nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
}
