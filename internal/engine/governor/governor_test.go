package governor

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/faberops/faber/internal/engine/llm"
)

func TestGovernorMaxSteps(t *testing.T) {
	g := New(Config{MaxSteps: 2})
	ctx := context.Background()

	if err := g.CheckBeforeTurn(ctx); err != nil {
		t.Fatalf("turn 1 unexpected err: %v", err)
	}
	g.RecordTurn(llm.Usage{InputTokens: 10})
	if err := g.CheckBeforeTurn(ctx); err != nil {
		t.Fatalf("turn 2 unexpected err: %v", err)
	}
	g.RecordTurn(llm.Usage{InputTokens: 10})

	err := g.CheckBeforeTurn(ctx)
	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("expected ErrMaxStepsExceeded, got %v", err)
	}
}

func TestGovernorMaxInputTokens(t *testing.T) {
	g := New(Config{MaxInputTokens: 100})
	g.RecordTurn(llm.Usage{InputTokens: 60})
	if err := g.CheckBeforeTurn(context.Background()); err != nil {
		t.Fatalf("unexpected err below cap: %v", err)
	}
	g.RecordTurn(llm.Usage{InputTokens: 40})
	if err := g.CheckBeforeTurn(context.Background()); !errors.Is(err, ErrMaxInputTokensExceeded) {
		t.Fatalf("expected ErrMaxInputTokensExceeded, got %v", err)
	}
	if err := g.CheckBeforeToolCall(context.Background(), "t", nil); !errors.Is(err, ErrMaxInputTokensExceeded) {
		t.Fatalf("expected ErrMaxInputTokensExceeded before tool call, got %v", err)
	}
}

func TestGovernorMaxOutputTokens(t *testing.T) {
	g := New(Config{MaxOutputTokens: 50})
	g.RecordTurn(llm.Usage{OutputTokens: 50})
	if err := g.CheckBeforeTurn(context.Background()); !errors.Is(err, ErrMaxOutputTokensExceeded) {
		t.Fatalf("expected ErrMaxOutputTokensExceeded, got %v", err)
	}
}

func TestGovernorMaxCostUSD(t *testing.T) {
	g := New(Config{MaxCostUSD: 0.10})
	g.RecordTurn(llm.Usage{CostUSD: 0.06})
	if err := g.CheckBeforeTurn(context.Background()); err != nil {
		t.Fatalf("unexpected err below cost cap: %v", err)
	}
	g.RecordTurn(llm.Usage{CostUSD: 0.05})
	if err := g.CheckBeforeTurn(context.Background()); !errors.Is(err, ErrMaxCostExceeded) {
		t.Fatalf("expected ErrMaxCostExceeded, got %v", err)
	}
}

func TestGovernorWallTimeout(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	g := New(Config{
		WallTimeout: 30 * time.Second,
		Now:         func() time.Time { return now },
	})
	if err := g.CheckBeforeTurn(context.Background()); err != nil {
		t.Fatalf("unexpected err at t=0: %v", err)
	}
	now = now.Add(30 * time.Second)
	if err := g.CheckBeforeTurn(context.Background()); !errors.Is(err, ErrWallTimeoutExceeded) {
		t.Fatalf("expected ErrWallTimeoutExceeded at t=30s, got %v", err)
	}
	if err := g.CheckBeforeToolCall(context.Background(), "k8s_get", nil); !errors.Is(err, ErrWallTimeoutExceeded) {
		t.Fatalf("expected ErrWallTimeoutExceeded before tool call, got %v", err)
	}
}

func TestGovernorLoopBreaker(t *testing.T) {
	g := New(Config{MaxRepeatedToolCalls: 3})
	ctx := context.Background()

	// Key order differs, but canonical JSON is identical.
	if err := g.CheckBeforeToolCall(ctx, "prom_query", json.RawMessage(`{"a":1,"b":2}`)); err != nil {
		t.Fatalf("call 1 failed: %v", err)
	}
	if err := g.CheckBeforeToolCall(ctx, "prom_query", json.RawMessage(`{"b":2,"a":1}`)); err != nil {
		t.Fatalf("call 2 failed: %v", err)
	}
	if err := g.CheckBeforeToolCall(ctx, "prom_query", json.RawMessage(`{"a":1, "b":2}`)); !errors.Is(err, ErrLoopDetected) {
		t.Fatalf("expected ErrLoopDetected on 3rd identical call, got %v", err)
	}

	// Different args reset the streak.
	if err := g.CheckBeforeToolCall(ctx, "prom_query", json.RawMessage(`{"a":2,"b":2}`)); err != nil {
		t.Fatalf("expected streak reset on different args, got %v", err)
	}
}

func TestConfigFromLimits(t *testing.T) {
	cfg, err := ConfigFromLimits(LimitsSpec{
		MaxSteps:        12,
		MaxInputTokens:  50000,
		MaxOutputTokens: 8000,
		MaxCostUSD:      "0.10",
		Timeout:         2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("ConfigFromLimits: %v", err)
	}
	if cfg.MaxSteps != 12 || cfg.MaxInputTokens != 50000 || cfg.MaxOutputTokens != 8000 || cfg.MaxCostUSD != 0.10 || cfg.WallTimeout != 2*time.Minute {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestGovernorPeriod2And3LoopDetection(t *testing.T) {
	ctx := context.Background()

	// Period-2 alternating loop: A, B, A, B, A, B must trigger ErrLoopDetected.
	g2 := New(Config{MaxRepeatedToolCalls: 3})
	for i := 0; i < 2; i++ {
		if err := g2.CheckBeforeToolCall(ctx, "k8s_get", json.RawMessage(`{"name":"a"}`)); err != nil {
			t.Fatalf("period-2 iteration %d A failed unexpectedly: %v", i, err)
		}
		if err := g2.CheckBeforeToolCall(ctx, "k8s_get", json.RawMessage(`{"name":"b"}`)); err != nil {
			t.Fatalf("period-2 iteration %d B failed unexpectedly: %v", i, err)
		}
	}
	if err := g2.CheckBeforeToolCall(ctx, "k8s_get", json.RawMessage(`{"name":"a"}`)); err != nil {
		t.Fatalf("period-2 3rd A failed early: %v", err)
	}
	if err := g2.CheckBeforeToolCall(ctx, "k8s_get", json.RawMessage(`{"name":"b"}`)); !errors.Is(err, ErrLoopDetected) {
		t.Fatalf("expected ErrLoopDetected on period-2 3rd B, got %v", err)
	}

	// Period-3 loop: A, B, C repeated 3 times must trigger ErrLoopDetected.
	g3 := New(Config{MaxRepeatedToolCalls: 3})
	cycle := []string{`{"n":1}`, `{"n":2}`, `{"n":3}`}
	for rep := 0; rep < 3; rep++ {
		for idx, args := range cycle {
			err := g3.CheckBeforeToolCall(ctx, "k8s_get", json.RawMessage(args))
			if rep == 2 && idx == 2 {
				if !errors.Is(err, ErrLoopDetected) {
					t.Fatalf("expected ErrLoopDetected on period-3 completion, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("period-3 rep %d idx %d failed early: %v", rep, idx, err)
			}
		}
	}
}

func TestGovernorCheckAfterTurnRejectsBudgetOvershoot(t *testing.T) {
	ctx := context.Background()
	g := New(Config{MaxCostUSD: 0.05})
	g.RecordTurn(llm.Usage{CostUSD: 0.05})
	if err := g.CheckAfterTurn(ctx); err != nil {
		t.Fatalf("exact cap should pass CheckAfterTurn, got %v", err)
	}
	g.RecordTurn(llm.Usage{CostUSD: 0.01})
	if err := g.CheckAfterTurn(ctx); !errors.Is(err, ErrMaxCostExceeded) {
		t.Fatalf("expected ErrMaxCostExceeded after overshoot, got %v", err)
	}
}

func TestGovernorMaxToolCallsAndStats(t *testing.T) {
	ctx := context.Background()
	g := New(Config{MaxToolCalls: 2})

	if err := g.CheckBeforeToolCall(ctx, "k8s_list", json.RawMessage(`{"resource":"pods"}`)); err != nil {
		t.Fatalf("first tool call failed: %v", err)
	}
	if err := g.CheckBeforeToolCall(ctx, "k8s_get", json.RawMessage(`{"resource":"pods","name":"a"}`)); err != nil {
		t.Fatalf("second tool call failed: %v", err)
	}
	if got := g.Stats().ToolCalls; got != 2 {
		t.Fatalf("expected ToolCalls=2, got %d", got)
	}
	err := g.CheckBeforeToolCall(ctx, "k8s_pod_logs", json.RawMessage(`{"namespace":"default","name":"a"}`))
	if !errors.Is(err, ErrMaxToolCallsExceeded) {
		t.Fatalf("expected ErrMaxToolCallsExceeded, got %v", err)
	}
	if !IsGovernorError(err) {
		t.Fatalf("expected IsGovernorError to return true for %v", err)
	}
}
