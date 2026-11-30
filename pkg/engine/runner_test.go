package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/faberops/faber/pkg/engine"
)

func TestRunnerGovernorAndStrictSchema(t *testing.T) {
	t.Parallel()

	if _, err := engine.NewRunner(engine.RunnerConfig{}); err == nil {
		t.Fatal("expected error when LLM is nil")
	}

	inSchema, err := engine.NewStrictSchema([]byte(`{
		"type": "object",
		"required": ["service"],
		"properties": {"service": {"type": "string"}}
	}`))
	if err != nil {
		t.Fatalf("compile input schema: %v", err)
	}

	outSchema, err := engine.NewStrictSchema([]byte(`{
		"type": "object",
		"required": ["ok"],
		"properties": {"ok": {"type": "boolean"}}
	}`))
	if err != nil {
		t.Fatalf("compile output schema: %v", err)
	}

	mock := &scriptedLLM{
		turns: []*engine.LLMResponse{
			{
				Model:   "mock-model",
				Content: `{"ok":true}`,
				Usage:   engine.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: 0.001},
			},
		},
	}

	var events []string
	r, err := engine.NewRunner(engine.RunnerConfig{
		LLM: mock,
		EventSink: engine.EventSinkFunc(func(_ context.Context, ev engine.Event) {
			events = append(events, ev.Type)
		}),
	})
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}

	// Invalid input must fail before calling the LLM.
	if _, err := r.Run(context.Background(), engine.RunRequest{
		Model:       "mock-model",
		InputSchema: inSchema,
		InputJSON:   []byte(`{"wrong":1}`),
	}); err == nil {
		t.Fatal("expected input schema validation error")
	}
	if mock.idx != 0 {
		t.Fatalf("expected 0 LLM calls on invalid input, got %d", mock.idx)
	}

	gov := engine.NewGovernor(engine.GovernorConfig{
		MaxSteps:    2,
		MaxCostUSD:  0.05,
		WallTimeout: 5 * time.Second,
	})

	res, err := r.Run(context.Background(), engine.RunRequest{
		RunID:        "sdk-test-1",
		PolicyName:   "sdk-test",
		Model:        "mock-model",
		InputSchema:  inSchema,
		InputJSON:    []byte(`{"service":"api"}`),
		OutputSchema: outSchema,
		Governor:     gov,
		UserMessage:  "check api",
	})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if res.Steps != 1 {
		t.Fatalf("expected 1 step, got %d", res.Steps)
	}
	if gov.Stats().Steps != 1 {
		t.Fatalf("expected governor stats to record 1 step, got %d", gov.Stats().Steps)
	}
	if len(events) == 0 || events[len(events)-1] != "run.completed" {
		t.Fatalf("expected terminal run.completed event, got %v", events)
	}

	// Exhausting MaxSteps on the same governor returns ErrMaxStepsExceeded.
	govCap := engine.NewGovernor(engine.GovernorConfig{MaxSteps: 1})
	govCap.RecordTurn(engine.Usage{InputTokens: 1})
	_, capErr := r.Run(context.Background(), engine.RunRequest{
		Model:       "mock-model",
		Governor:    govCap,
		UserMessage: "blocked",
	})
	if !errors.Is(capErr, engine.ErrMaxStepsExceeded) {
		t.Fatalf("expected ErrMaxStepsExceeded, got %v", capErr)
	}

	rf, err := outSchema.ResponseFormat("verdict")
	if err != nil {
		t.Fatalf("response format: %v", err)
	}
	if !rf.Strict || rf.Type != "json_schema" || !json.Valid(rf.Schema) {
		t.Fatalf("unexpected response format: %+v", rf)
	}
}
