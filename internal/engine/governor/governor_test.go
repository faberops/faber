package governor

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/llm"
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

func TestConfigFromRunLimits(t *testing.T) {
	cfg, err := ConfigFromRunLimits(faberv1alpha1.RunLimits{
		MaxSteps:        12,
		MaxInputTokens:  50000,
		MaxOutputTokens: 8000,
		MaxCostUSD:      "0.10",
		Timeout:         &metav1.Duration{Duration: 2 * time.Minute},
	})
	if err != nil {
		t.Fatalf("ConfigFromRunLimits: %v", err)
	}
	if cfg.MaxSteps != 12 || cfg.MaxInputTokens != 50000 || cfg.MaxOutputTokens != 8000 || cfg.MaxCostUSD != 0.10 || cfg.WallTimeout != 2*time.Minute {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}
