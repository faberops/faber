package engine

import (
	"github.com/faberops/faber/internal/engine/governor"
)

var (
	// ErrMaxStepsExceeded is returned when the ReAct step cap is reached.
	ErrMaxStepsExceeded = governor.ErrMaxStepsExceeded
	// ErrMaxInputTokensExceeded is returned when cumulative input tokens exceed the cap.
	ErrMaxInputTokensExceeded = governor.ErrMaxInputTokensExceeded
	// ErrMaxOutputTokensExceeded is returned when cumulative output tokens exceed the cap.
	ErrMaxOutputTokensExceeded = governor.ErrMaxOutputTokensExceeded
	// ErrMaxCostExceeded is returned when cumulative USD spend exceeds the cap.
	ErrMaxCostExceeded = governor.ErrMaxCostExceeded
	// ErrWallTimeoutExceeded is returned when total wall-clock runtime exceeds the cap.
	ErrWallTimeoutExceeded = governor.ErrWallTimeoutExceeded
	// ErrLoopDetected is returned when identical tool calls repeat consecutively.
	ErrLoopDetected = governor.ErrLoopDetected
	// ErrMaxToolCallsExceeded is returned when cumulative tool calls exceed the cap.
	ErrMaxToolCallsExceeded = governor.ErrMaxToolCallsExceeded
)

// Governor enforces external hard caps before every LLM turn and tool call.
type Governor = governor.Governor

// GovernorConfig defines external hard execution caps for a run.
type GovernorConfig = governor.Config

// LimitsSpec carries declarative execution caps translated into a GovernorConfig.
type LimitsSpec = governor.LimitsSpec

// GovernorStats captures a point-in-time snapshot of governor counters.
type GovernorStats = governor.Stats

// NewGovernor creates a Governor initialized with cfg and starts its timer.
func NewGovernor(cfg GovernorConfig) *Governor {
	return governor.New(cfg)
}

// GovernorConfigFromLimits converts a LimitsSpec into a GovernorConfig.
func GovernorConfigFromLimits(limits LimitsSpec) (GovernorConfig, error) {
	return governor.ConfigFromLimits(limits)
}
