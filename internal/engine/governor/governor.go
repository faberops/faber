package governor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/janpuc/faber/internal/engine/llm"
)

const (
	defaultMaxSteps             = 20
	defaultMaxRepeatedToolCalls = 3
)

var (
	// ErrMaxStepsExceeded is returned when the ReAct step cap is reached.
	ErrMaxStepsExceeded = errors.New("governor: max steps exceeded")
	// ErrMaxInputTokensExceeded is returned when cumulative input tokens exceed the cap.
	ErrMaxInputTokensExceeded = errors.New("governor: max input tokens exceeded")
	// ErrMaxOutputTokensExceeded is returned when cumulative output tokens exceed the cap.
	ErrMaxOutputTokensExceeded = errors.New("governor: max output tokens exceeded")
	// ErrMaxCostExceeded is returned when cumulative USD spend exceeds the cap.
	ErrMaxCostExceeded = errors.New("governor: max cost USD exceeded")
	// ErrWallTimeoutExceeded is returned when total wall-clock runtime exceeds the cap.
	ErrWallTimeoutExceeded = errors.New("governor: wall timeout exceeded")
	// ErrLoopDetected is returned when the same tool call and arguments repeat consecutively.
	ErrLoopDetected = errors.New("governor: repeated tool call loop detected")
)

// Config defines external hard execution caps for a run.
type Config struct {
	MaxSteps             int
	MaxInputTokens       int64
	MaxOutputTokens      int64
	MaxCostUSD           float64
	WallTimeout          time.Duration
	MaxRepeatedToolCalls int
	Now                  func() time.Time
}

// LimitsSpec carries CRD-agnostic execution caps translated into a Governor Config.
type LimitsSpec struct {
	MaxSteps        int32
	MaxInputTokens  int64
	MaxOutputTokens int64
	MaxCostUSD      string
	Timeout         time.Duration
	ToolOutputBytes int32
}

// ConfigFromLimits converts a LimitsSpec into a Governor Config.
func ConfigFromLimits(limits LimitsSpec) (Config, error) {
	cfg := Config{
		MaxSteps:             int(limits.MaxSteps),
		MaxInputTokens:       limits.MaxInputTokens,
		MaxOutputTokens:      limits.MaxOutputTokens,
		MaxRepeatedToolCalls: defaultMaxRepeatedToolCalls,
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = defaultMaxSteps
	}
	if limits.Timeout > 0 {
		cfg.WallTimeout = limits.Timeout
	}
	if limits.MaxCostUSD != "" {
		cost, err := strconv.ParseFloat(limits.MaxCostUSD, 64)
		if err != nil || cost < 0 {
			return Config{}, fmt.Errorf("governor: invalid maxCostUsd %q", limits.MaxCostUSD)
		}
		cfg.MaxCostUSD = cost
	}
	return cfg, nil
}

// Stats captures a point-in-time snapshot of governor counters.
type Stats struct {
	Steps           int
	InputTokens     int64
	CachedTokens    int64
	OutputTokens    int64
	ReasoningTokens int64
	CostUSD         float64
	Elapsed         time.Duration
}

// Governor enforces external hard caps before every LLM turn and tool call.
type Governor struct {
	mu  sync.Mutex
	cfg Config
	now func() time.Time

	startedAt       time.Time
	steps           int
	inputTokens     int64
	cachedTokens    int64
	outputTokens    int64
	reasoningTokens int64
	costUSD         float64

	lastToolSig   string
	repeatedCount int
}

// New creates a Governor initialized with cfg and starts the wall-clock timer.
func New(cfg Config) *Governor {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if cfg.MaxRepeatedToolCalls <= 0 {
		cfg.MaxRepeatedToolCalls = defaultMaxRepeatedToolCalls
	}
	return &Governor{
		cfg:       cfg,
		now:       nowFn,
		startedAt: nowFn(),
	}
}

// WallTimeout returns the configured wall-clock timeout for this governor.
func (g *Governor) WallTimeout() time.Duration {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg.WallTimeout
}

// CheckBeforeTurn verifies all hard caps before issuing an LLM turn.
func (g *Governor) CheckBeforeTurn(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrWallTimeoutExceeded, ctx.Err())
		}
		return ctx.Err()
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.checkWallTimeoutLocked(); err != nil {
		return err
	}
	if g.cfg.MaxSteps > 0 && g.steps >= g.cfg.MaxSteps {
		return fmt.Errorf("%w (%d/%d)", ErrMaxStepsExceeded, g.steps, g.cfg.MaxSteps)
	}
	return g.checkBudgetsLocked()
}

// CheckBeforeToolCall verifies wall timeout, budgets and the repeated-tool-call
// loop breaker before executing a tool call.
func (g *Governor) CheckBeforeToolCall(ctx context.Context, toolName string, args json.RawMessage) error {
	if ctx != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrWallTimeoutExceeded, ctx.Err())
		}
		return ctx.Err()
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.checkWallTimeoutLocked(); err != nil {
		return err
	}
	if err := g.checkBudgetsLocked(); err != nil {
		return err
	}

	sig := toolSignature(toolName, args)
	if sig == g.lastToolSig {
		g.repeatedCount++
	} else {
		g.lastToolSig = sig
		g.repeatedCount = 1
	}
	if g.cfg.MaxRepeatedToolCalls > 0 && g.repeatedCount >= g.cfg.MaxRepeatedToolCalls {
		return fmt.Errorf("%w: tool %q repeated %d times with identical arguments", ErrLoopDetected, toolName, g.repeatedCount)
	}
	return nil
}

// RecordTurn updates cumulative step, token and cost counters after an LLM turn.
func (g *Governor) RecordTurn(usage llm.Usage) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.steps++
	g.inputTokens += usage.InputTokens
	g.cachedTokens += usage.CachedTokens
	g.outputTokens += usage.OutputTokens
	g.reasoningTokens += usage.ReasoningTokens
	g.costUSD += usage.CostUSD
}

// Stats returns a consistent snapshot of accumulated counters and elapsed time.
func (g *Governor) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()

	return Stats{
		Steps:           g.steps,
		InputTokens:     g.inputTokens,
		CachedTokens:    g.cachedTokens,
		OutputTokens:    g.outputTokens,
		ReasoningTokens: g.reasoningTokens,
		CostUSD:         g.costUSD,
		Elapsed:         g.now().Sub(g.startedAt),
	}
}

func (g *Governor) checkWallTimeoutLocked() error {
	if g.cfg.WallTimeout > 0 && g.now().Sub(g.startedAt) >= g.cfg.WallTimeout {
		return fmt.Errorf("%w (%s >= %s)", ErrWallTimeoutExceeded, g.now().Sub(g.startedAt), g.cfg.WallTimeout)
	}
	return nil
}

func (g *Governor) checkBudgetsLocked() error {
	if g.cfg.MaxInputTokens > 0 && g.inputTokens >= g.cfg.MaxInputTokens {
		return fmt.Errorf("%w (%d/%d)", ErrMaxInputTokensExceeded, g.inputTokens, g.cfg.MaxInputTokens)
	}
	if g.cfg.MaxOutputTokens > 0 && g.outputTokens >= g.cfg.MaxOutputTokens {
		return fmt.Errorf("%w (%d/%d)", ErrMaxOutputTokensExceeded, g.outputTokens, g.cfg.MaxOutputTokens)
	}
	if g.cfg.MaxCostUSD > 0 && g.costUSD >= g.cfg.MaxCostUSD {
		return fmt.Errorf("%w (%.6f/%.6f)", ErrMaxCostExceeded, g.costUSD, g.cfg.MaxCostUSD)
	}
	return nil
}

func toolSignature(name string, args json.RawMessage) string {
	if len(args) == 0 {
		return name + ":{}"
	}
	var parsed any
	if err := json.Unmarshal(args, &parsed); err != nil {
		return name + ":" + string(args)
	}
	canonical, err := json.Marshal(parsed)
	if err != nil {
		return name + ":" + string(args)
	}
	return name + ":" + string(canonical)
}
