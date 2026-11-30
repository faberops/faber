package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/faberops/faber/internal/engine/llm"
)

const (
	// ToolNameRunScript is the standard runner tool name for Starlark Code Mode.
	ToolNameRunScript = "run_script"

	// DefaultMaxSteps is the default Starlark bytecode step budget per script.
	DefaultMaxSteps uint64 = 100_000
	// DefaultTimeout is the default wall-clock timeout per script execution.
	DefaultTimeout = 15 * time.Second
	// DefaultMaxToolCalls is the default nested tool call cap per script execution.
	DefaultMaxToolCalls = 25
	// DefaultMaxOutputBytes is the default serialized byte cap for result().
	DefaultMaxOutputBytes = 32 * 1024
	// DefaultMaxBatchConcurrency is the default worker pool size for batch().
	DefaultMaxBatchConcurrency = 4
	// MaxAllowedBatchConcurrency is the hard upper bound on batch() workers.
	MaxAllowedBatchConcurrency = 8

	maxScriptBytes = 64 * 1024
	maxPrintBytes  = 4 * 1024
)

var (
	// ErrEmptyScript is returned when run_script receives an empty script.
	ErrEmptyScript = errors.New("codemode: script is required")
	// ErrScriptTooLarge is returned when the input script exceeds the size cap.
	ErrScriptTooLarge = errors.New("codemode: script exceeds maximum size")
	// ErrMaxStepsExceeded is returned when a script exceeds its Starlark step budget.
	ErrMaxStepsExceeded = errors.New("codemode: max execution steps exceeded")
	// ErrTimeoutExceeded is returned when a script exceeds its wall-clock timeout.
	ErrTimeoutExceeded = errors.New("codemode: script timeout exceeded")
	// ErrMaxToolCallsExceeded is returned when nested tool calls exceed the per-script cap.
	ErrMaxToolCallsExceeded = errors.New("codemode: max nested tool calls exceeded")
	// ErrOutputTooLarge is returned when serialized result() output exceeds MaxOutputBytes.
	ErrOutputTooLarge = errors.New("codemode: result payload exceeds max output bytes")
	// ErrMissingResult is returned when a script finishes without calling result().
	ErrMissingResult = errors.New("codemode: script completed without calling result(value)")
	// ErrLoadDisabled is returned when a script attempts to invoke load().
	ErrLoadDisabled = errors.New("codemode: load() is disabled in hermetic scripts")
)

// Config configures Starlark Code Mode budgets, visibility, and tool filtering.
type Config struct {
	// Enabled activates Starlark Code Mode when true. Defaults to false.
	Enabled bool
	// HideWrappedTools removes wrapped read-only tools from the top-level LLM
	// tool list while keeping run_script, submit_result, and sandbox tools
	// directly callable. DefaultConfig sets this to true.
	HideWrappedTools bool
	// MaxSteps bounds Starlark execution steps via thread.SetMaxExecutionSteps.
	MaxSteps uint64
	// Timeout bounds wall-clock execution duration for one script invocation.
	Timeout time.Duration
	// MaxToolCalls bounds nested tool invocations within one script execution.
	MaxToolCalls int
	// MaxOutputBytes bounds the serialized JSON byte length of result().
	MaxOutputBytes int
	// MaxBatchConcurrency bounds concurrent Go tool executions inside batch().
	// Values above MaxAllowedBatchConcurrency are clamped to 8.
	MaxBatchConcurrency int
	// AllowedTools optionally restricts Starlark bindings to the listed raw
	// tool names (hard-denied mutating and shell tools remain excluded).
	AllowedTools []string
	// DeniedTools specifies additional raw tool names excluded from Starlark.
	DeniedTools []string
}

// DefaultConfig returns the recommended enabled Code Mode configuration with
// all default safety budgets and HideWrappedTools enabled.
func DefaultConfig() Config {
	return Config{
		Enabled:             true,
		HideWrappedTools:    true,
		MaxSteps:            DefaultMaxSteps,
		Timeout:             DefaultTimeout,
		MaxToolCalls:        DefaultMaxToolCalls,
		MaxOutputBytes:      DefaultMaxOutputBytes,
		MaxBatchConcurrency: DefaultMaxBatchConcurrency,
	}
}

func (c Config) normalized() Config {
	out := c
	if out.MaxSteps == 0 {
		out.MaxSteps = DefaultMaxSteps
	}
	if out.Timeout <= 0 {
		out.Timeout = DefaultTimeout
	}
	if out.MaxToolCalls <= 0 {
		out.MaxToolCalls = DefaultMaxToolCalls
	}
	if out.MaxOutputBytes <= 0 {
		out.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if out.MaxBatchConcurrency <= 0 {
		out.MaxBatchConcurrency = DefaultMaxBatchConcurrency
	}
	if out.MaxBatchConcurrency > MaxAllowedBatchConcurrency {
		out.MaxBatchConcurrency = MaxAllowedBatchConcurrency
	}
	return out
}

// ToolOutput mirrors the raw payload returned by an underlying Go tool handler.
type ToolOutput struct {
	Content     string
	ContentType string
	IsError     bool
}

// ToolBinding adapts any runner tool for inclusion in a Code Mode runtime.
type ToolBinding struct {
	Definition llm.ToolDefinition
	// MCPServer and MCPTool optionally supply exact MCP coordinates when the
	// tool originates from ToolsFromMCP, avoiding ambiguous underscore splits.
	MCPServer string
	MCPTool   string
	Execute   func(ctx context.Context, args json.RawMessage) (ToolOutput, error)
}

// Hooks lets callers observe and gate nested tool calls (for example enforcing
// a parent run governor budget and recording telemetry).
type Hooks struct {
	// BeforeToolCall runs immediately before each nested Go tool invocation.
	// Returning an error aborts the call (and, when IsAbortError reports true,
	// aborts the entire script immediately).
	BeforeToolCall func(ctx context.Context, rawToolName string, args json.RawMessage) error
	// IsAbortError reports whether an error from BeforeToolCall or Execute is a
	// hard fatal error (such as a parent governor cap) that must cancel any
	// concurrent batch siblings and abort script execution immediately.
	IsAbortError func(err error) bool
}

// ToolCallRecord captures audit telemetry for one nested tool invocation.
type ToolCallRecord struct {
	ToolName     string `json:"tool"`
	StarlarkName string `json:"starlarkName"`
	DurationMs   int64  `json:"durationMs"`
	IsError      bool   `json:"isError,omitempty"`
}

// ExecResult summarizes one completed or failed Starlark script execution.
type ExecResult struct {
	ResultJSON     json.RawMessage
	Duration       time.Duration
	ExecutionSteps uint64
	ToolCalls      []ToolCallRecord
	Logs           []string
}

// ToolsInvoked returns the sorted, deduplicated list of raw tool names invoked
// during the script execution.
func (r ExecResult) ToolsInvoked() []string {
	if len(r.ToolCalls) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(r.ToolCalls))
	names := make([]string, 0, len(r.ToolCalls))
	for _, tc := range r.ToolCalls {
		if _, ok := seen[tc.ToolName]; ok {
			continue
		}
		seen[tc.ToolName] = struct{}{}
		names = append(names, tc.ToolName)
	}
	sort.Strings(names)
	return names
}
