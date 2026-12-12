package governor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/faberops/faber/internal/engine/llm"
)

const (
	defaultMaxSteps             = 20
	defaultMaxRepeatedToolCalls = 3
	defaultMaxRepeatedErrors    = 3
	maxLoopDetectionPeriod      = 3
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
	// ErrMaxToolCallsExceeded is returned when cumulative tool calls exceed the cap.
	ErrMaxToolCallsExceeded = errors.New("governor: max tool calls exceeded")
	// ErrStalled is returned when the loop repeats the same failing tool error consecutively.
	ErrStalled = errors.New("governor: run stalled on repeated identical error")
)

// IsGovernorError reports whether err matches any hard governor cap sentinel.
func IsGovernorError(err error) bool {
	return errors.Is(err, ErrMaxStepsExceeded) ||
		errors.Is(err, ErrMaxInputTokensExceeded) ||
		errors.Is(err, ErrMaxOutputTokensExceeded) ||
		errors.Is(err, ErrMaxCostExceeded) ||
		errors.Is(err, ErrWallTimeoutExceeded) ||
		errors.Is(err, ErrLoopDetected) ||
		errors.Is(err, ErrMaxToolCallsExceeded) ||
		errors.Is(err, ErrStalled)
}

// Config defines external hard execution caps for a run.
type Config struct {
	MaxSteps             int
	MaxToolCalls         int
	MaxInputTokens       int64
	MaxOutputTokens      int64
	MaxCostUSD           float64
	WallTimeout          time.Duration
	MaxRepeatedToolCalls int
	MaxRepeatedErrors    int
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
	ToolCalls       int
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
	toolCalls       int
	inputTokens     int64
	cachedTokens    int64
	outputTokens    int64
	reasoningTokens int64
	costUSD         float64

	recentToolSigs     []string
	lastErrSig         string
	consecutiveSameErr int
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
	if cfg.MaxRepeatedErrors <= 0 {
		cfg.MaxRepeatedErrors = defaultMaxRepeatedErrors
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

// MaxSteps returns the configured maximum LLM turn count for this governor.
func (g *Governor) MaxSteps() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg.MaxSteps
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

// CheckAfterTurn verifies that a completed LLM turn did not overshoot hard
// token, cost, or wall-clock budgets before finalization side effects execute.
func (g *Governor) CheckAfterTurn(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrWallTimeoutExceeded, ctx.Err())
		}
		return ctx.Err()
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.cfg.WallTimeout > 0 && g.now().Sub(g.startedAt) > g.cfg.WallTimeout {
		return fmt.Errorf("%w (%s > %s)", ErrWallTimeoutExceeded, g.now().Sub(g.startedAt), g.cfg.WallTimeout)
	}
	if g.cfg.MaxInputTokens > 0 && g.inputTokens > g.cfg.MaxInputTokens {
		return fmt.Errorf("%w (%d/%d)", ErrMaxInputTokensExceeded, g.inputTokens, g.cfg.MaxInputTokens)
	}
	if g.cfg.MaxOutputTokens > 0 && g.outputTokens > g.cfg.MaxOutputTokens {
		return fmt.Errorf("%w (%d/%d)", ErrMaxOutputTokensExceeded, g.outputTokens, g.cfg.MaxOutputTokens)
	}
	if g.cfg.MaxCostUSD > 0 && g.costUSD > g.cfg.MaxCostUSD {
		return fmt.Errorf("%w (%.6f/%.6f)", ErrMaxCostExceeded, g.costUSD, g.cfg.MaxCostUSD)
	}
	return nil
}

// CheckBeforeToolCall verifies wall timeout, budgets and the repeated-tool-call
// loop breaker (periods 1 through 3) before executing a tool call.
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
	if g.cfg.MaxToolCalls > 0 && g.toolCalls >= g.cfg.MaxToolCalls {
		return fmt.Errorf("%w (%d/%d)", ErrMaxToolCallsExceeded, g.toolCalls, g.cfg.MaxToolCalls)
	}

	sig := toolSignature(toolName, args)
	g.recentToolSigs = append(g.recentToolSigs, sig)
	maxRep := g.cfg.MaxRepeatedToolCalls
	if maxRep > 0 {
		maxHistory := maxLoopDetectionPeriod * maxRep
		if len(g.recentToolSigs) > maxHistory {
			g.recentToolSigs = append([]string(nil), g.recentToolSigs[len(g.recentToolSigs)-maxHistory:]...)
		}
		if period := detectRepeatingCycle(g.recentToolSigs, maxRep, maxLoopDetectionPeriod); period > 0 {
			if period == 1 {
				return fmt.Errorf("%w: tool %q repeated %d times with identical arguments", ErrLoopDetected, toolName, maxRep)
			}
			return fmt.Errorf("%w: tool %q repeated in period-%d cycle %d times", ErrLoopDetected, toolName, period, maxRep)
		}
	}
	g.toolCalls++
	return nil
}

func detectRepeatingCycle(sigs []string, repeats, maxPeriod int) int {
	for period := 1; period <= maxPeriod; period++ {
		window := period * repeats
		if len(sigs) < window {
			continue
		}
		tail := sigs[len(sigs)-window:]
		matched := true
		for i := period; i < window; i++ {
			if tail[i] != tail[i%period] {
				matched = false
				break
			}
		}
		if matched {
			return period
		}
	}
	return 0
}

// RecordToolOutcome tracks consecutive identical tool errors so a stuck loop
// receives one corrective stall warning and exits cleanly as ErrStalled if it
// repeats the exact same failure again instead of burning the remaining budget.
func (g *Governor) RecordToolOutcome(toolName string, isError bool, output string) (warning string, err error) {
	if g == nil {
		return "", nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	if !isError {
		g.lastErrSig = ""
		g.consecutiveSameErr = 0
		return "", nil
	}
	sig := errorSignature(toolName, output)
	if sig == g.lastErrSig {
		g.consecutiveSameErr++
	} else {
		g.lastErrSig = sig
		g.consecutiveSameErr = 1
	}
	maxErr := g.cfg.MaxRepeatedErrors
	if maxErr <= 0 {
		maxErr = defaultMaxRepeatedErrors
	}
	if g.consecutiveSameErr >= maxErr {
		return "", fmt.Errorf("%w: tool %q failed %d consecutive times with the same error", ErrStalled, toolName, g.consecutiveSameErr)
	}
	if maxErr >= 2 && g.consecutiveSameErr == maxErr-1 {
		return fmt.Sprintf("[STALL WARNING] Tool %q failed %d consecutive times with the same error. Change your approach, inspect mounted context files under /workspace/.faber-context/, or call submit_result with your current evidence instead of retrying the same failing action.", toolName, g.consecutiveSameErr), nil
	}
	return "", nil
}

func errorSignature(toolName, output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return toolName + ":empty"
	}
	fields := strings.Fields(trimmed)
	joined := strings.Join(fields, " ")
	if len(joined) > 160 {
		joined = joined[:160]
	}
	return toolName + ":" + strings.ToLower(joined)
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
		ToolCalls:       g.toolCalls,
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
