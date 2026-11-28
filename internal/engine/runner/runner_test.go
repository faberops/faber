package runner

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/governor"
	"github.com/janpuc/faber/internal/engine/llm"
	"github.com/janpuc/faber/internal/engine/schema"
	"github.com/janpuc/faber/internal/observability"
	"github.com/janpuc/faber/internal/store"
)

type scriptedLLM struct {
	turns []*llm.Response
	reqs  []llm.Request
	idx   int
}

func (s *scriptedLLM) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.reqs = append(s.reqs, req)
	if s.idx >= len(s.turns) {
		return nil, errors.New("scriptedLLM: out of turns")
	}
	resp := s.turns[s.idx]
	s.idx++
	return resp, nil
}

func openTestStore(t *testing.T, runID string) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "runner.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         runID,
		Namespace:  "faber",
		Name:       runID,
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Running",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return st
}

func TestRunnerMultiStepToolTruncationAndSubmitResult(t *testing.T) {
	st := openTestStore(t, "run-1")
	metrics := observability.NewMetrics()
	largePayload := strings.Repeat("metric_line_0123456789\n", 200) // ~4600 bytes

	mockLLM := &scriptedLLM{
		turns: []*llm.Response{
			{
				Model: "deepseek-v4.1-flash",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      "big_tool",
					Arguments: json.RawMessage(`{"q":"mem"}`),
				}},
				Usage: llm.Usage{InputTokens: 500, CachedTokens: 300, OutputTokens: 80, CostUSD: 0.002},
			},
			{
				Model: "deepseek-v4.1-flash",
				ToolCalls: []llm.ToolCall{{
					ID:        "c2",
					Name:      schema.SubmitResultToolName,
					Arguments: json.RawMessage(`{"action":"notify","summary":"found memory anomaly"}`),
				}},
				Usage: llm.Usage{InputTokens: 700, CachedTokens: 450, OutputTokens: 90, CostUSD: 0.003},
			},
		},
	}

	r := &Runner{LLM: mockLLM, Store: st, Metrics: metrics}
	res, err := r.Run(context.Background(), RunRequest{
		RunID:        "run-1",
		PolicyName:   "ops-hygiene",
		Model:        "deepseek-v4.1-flash",
		SystemPrompt: "Inspect metrics",
		UserMessage:  "Run check",
		OutputSchema: []byte(`{
			"type":"object",
			"required":["action","summary"],
			"properties":{
				"action":{"type":"string","enum":["noop","notify"]},
				"summary":{"type":"string"}
			}
		}`),
		Limits: faberv1alpha1.RunLimits{
			MaxSteps:        5,
			ToolOutputBytes: 1024,
		},
		Tools: []Tool{
			FuncTool{
				Def: llm.ToolDefinition{Name: "big_tool", Description: "returns lots of text"},
				Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
					return ToolOutput{Content: largePayload, ContentType: "text/plain"}, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if res.Steps != 2 || res.Tier != 0 {
		t.Fatalf("unexpected steps=%d tier=%d", res.Steps, res.Tier)
	}
	if string(res.Output) != `{"action":"notify","summary":"found memory anomaly"}` {
		t.Errorf("unexpected output: %s", res.Output)
	}

	// Verify the second LLM turn received a truncated inline stub <= 1024 bytes.
	if len(mockLLM.reqs) != 2 {
		t.Fatalf("expected 2 llm calls, got %d", len(mockLLM.reqs))
	}
	var toolMsg string
	for _, m := range mockLLM.reqs[1].Messages {
		if m.Role == llm.RoleTool {
			toolMsg = m.Content
		}
	}
	if len(toolMsg) > 1024 || !strings.Contains(toolMsg, "full output stored in artifact") {
		t.Fatalf("expected truncated inline tool output <=1024 bytes, got len=%d content=%q", len(toolMsg), toolMsg)
	}

	// Verify full raw stdout was persisted as an artifact and referenced by the step.
	steps, err := st.ListSteps(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	var rawBlobID string
	for _, stp := range steps {
		if stp.Kind == store.StepKindToolResult && stp.Name == "big_tool" {
			if !stp.Truncated || stp.RawBlobID == "" {
				t.Fatalf("expected truncated tool_result with rawBlobId, got %+v", stp)
			}
			rawBlobID = stp.RawBlobID
		}
	}
	art, err := st.GetArtifact(context.Background(), rawBlobID)
	if err != nil {
		t.Fatalf("GetArtifact(%q): %v", rawBlobID, err)
	}
	if art.Kind != store.ArtifactKindToolStdout || string(art.Body) != largePayload {
		t.Fatalf("artifact mismatch: kind=%s len=%d want=%d", art.Kind, len(art.Body), len(largePayload))
	}

	events, err := st.ListEvents(context.Background(), store.EventFilter{RunID: "run-1"})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) < 3 {
		t.Errorf("expected run lifecycle and step events, got %d", len(events))
	}
}

func TestRunnerToollessStrictSchemaAndOneRepairTurn(t *testing.T) {
	mockLLM := &scriptedLLM{
		turns: []*llm.Response{
			{Model: "gpt-4o-mini", Content: `{"status":"bad-enum"}`, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20}},
			{Model: "gpt-4o-mini", Content: `{"status":"ok"}`, Usage: llm.Usage{InputTokens: 150, OutputTokens: 20}},
		},
	}

	r := &Runner{LLM: mockLLM}
	res, err := r.Run(context.Background(), RunRequest{
		PolicyName:   "classify",
		Model:        "gpt-4o-mini",
		SystemPrompt: "Classify alert",
		UserMessage:  "Alert payload",
		OutputSchema: []byte(`{"type":"object","required":["status"],"properties":{"status":{"type":"string","enum":["ok","warn"]}}}`),
		Limits:       faberv1alpha1.RunLimits{MaxSteps: 5},
	})
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if !res.Repaired || res.Steps != 2 || string(res.Output) != `{"status":"ok"}` {
		t.Fatalf("unexpected repair result: %+v", res)
	}
	if mockLLM.reqs[0].ResponseFormat == nil || !mockLLM.reqs[0].ResponseFormat.Strict {
		t.Errorf("expected strict json_schema ResponseFormat on toolless run")
	}
}

func TestRunnerGovernorLoopBreakerAndInputValidation(t *testing.T) {
	// Invalid input must fail before any LLM turn.
	mockLLM := &scriptedLLM{}
	r := &Runner{LLM: mockLLM}
	_, err := r.Run(context.Background(), RunRequest{
		Model:       "gpt-4o-mini",
		InputSchema: []byte(`{"type":"object","required":["id"]}`),
		InputJSON:   []byte(`{}`),
	})
	if err == nil || len(mockLLM.reqs) != 0 {
		t.Fatalf("expected input validation error before LLM calls, err=%v calls=%d", err, len(mockLLM.reqs))
	}

	// Repeated identical tool call must trigger ErrLoopDetected.
	loopLLM := &scriptedLLM{
		turns: []*llm.Response{
			{Model: "m", ToolCalls: []llm.ToolCall{{ID: "1", Name: "echo", Arguments: json.RawMessage(`{"x":1}`)}}},
			{Model: "m", ToolCalls: []llm.ToolCall{{ID: "2", Name: "echo", Arguments: json.RawMessage(`{"x":1}`)}}},
			{Model: "m", ToolCalls: []llm.ToolCall{{ID: "3", Name: "echo", Arguments: json.RawMessage(`{"x":1}`)}}},
		},
	}
	r2 := &Runner{LLM: loopLLM}
	_, err = r2.Run(context.Background(), RunRequest{
		Model:          "m",
		UserMessage:    "loop",
		GovernorConfig: &governor.Config{MaxSteps: 10, MaxRepeatedToolCalls: 3},
		Tools: []Tool{
			FuncTool{
				Def: llm.ToolDefinition{Name: "echo"},
				Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
					return ToolOutput{Content: "same"}, nil
				},
			},
		},
	})
	if !errors.Is(err, governor.ErrLoopDetected) {
		t.Fatalf("expected ErrLoopDetected, got %v", err)
	}
}
