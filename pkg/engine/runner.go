package engine

import (
	"context"
	"errors"
	"log/slog"

	"github.com/faberops/faber/internal/engine/runner"
)

// DefaultToolOutputBytes is the default byte budget for inline tool output
// before staged head/tail truncation applies.
const DefaultToolOutputBytes = runner.DefaultToolOutputBytes

// ToolNameRunScript is the standard runner tool name for Starlark Code Mode.
const ToolNameRunScript = runner.ToolNameRunScript

// CodeModeConfig configures embedded hermetic Starlark Code Mode.
type CodeModeConfig = runner.CodeModeConfig

// DefaultCodeModeConfig returns the recommended enabled Code Mode configuration
// with default safety budgets and HideWrappedTools enabled.
func DefaultCodeModeConfig() CodeModeConfig {
	return runner.DefaultCodeModeConfig()
}

// Tool is a single callable capability exposed to the Runner ReAct loop.
type Tool = runner.Tool

// ToolOutput carries the raw result returned by a Tool execution.
type ToolOutput = runner.ToolOutput

// FuncTool adapts a ToolDefinition and Go callback into a Tool.
type FuncTool = runner.FuncTool

// Event carries a structured lifecycle or step event emitted during a run.
type Event = runner.Event

// EventSink receives structured Events emitted by Runner.
type EventSink = runner.EventSink

// EventSinkFunc adapts a function into an EventSink.
type EventSinkFunc = runner.EventSinkFunc

// RunResult summarizes the structured output, step count, and token/cost usage
// of a completed or partial run.
type RunResult = runner.RunResult

// VerifyRequest configures an independent second-model verification turn.
type VerifyRequest = runner.VerifyRequest

// VerifyResult holds the strict-schema verdict and token/cost accounting of an
// independent verification turn.
type VerifyResult = runner.VerifyResult

// RunnerConfig configures a public SDK Runner instance.
type RunnerConfig struct {
	// LLM executes single-turn model calls (required).
	LLM LLMClient
	// EventSink optionally receives run.started, run.step, run.completed,
	// run.failed, run.verifying, and verifier.completed events.
	EventSink EventSink
	// Logger optionally overrides the structured logger used for warnings.
	Logger *slog.Logger
	// CodeMode optionally enables embedded hermetic Starlark Code Mode as the
	// default for runs executed by this Runner.
	CodeMode CodeModeConfig
}

// Runner executes bounded ReAct tool loops, toolless strict-schema turns, and
// independent verification turns.
type Runner struct {
	inner *runner.Runner
}

// NewRunner constructs a Runner backed by cfg.LLM.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.LLM == nil {
		return nil, errors.New("engine: LLM client is required")
	}
	return &Runner{
		inner: &runner.Runner{
			LLM:       cfg.LLM,
			EventSink: cfg.EventSink,
			Logger:    cfg.Logger,
			CodeMode:  cfg.CodeMode,
		},
	}, nil
}

// RunRequest carries all inputs and safety caps for executing one agent run.
type RunRequest struct {
	RunID              string
	PolicyName         string
	DedupeKey          string
	Model              string
	FallbackModel      string
	MaxOutputTokens    int
	ReasoningEffort    string
	RepoStandards      string
	SystemPrompt       string
	UserMessage        string
	InputJSON          []byte
	InputSchema        *StrictSchema
	InputSchemaJSON    []byte
	OutputSchema       *StrictSchema
	OutputSchemaJSON   []byte
	Limits             LimitsSpec
	GovernorConfig     *GovernorConfig
	Governor           *Governor
	CodeMode           *CodeModeConfig
	Tools              []Tool
	Sandbox            SandboxProvider
	BeforeSandboxClose func(ctx context.Context, session SandboxSession, res *RunResult) error
	NextSeq            func() int
}

// Run executes a bounded agent loop and returns partial usage stats even on error.
func (r *Runner) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	if r == nil || r.inner == nil {
		return nil, errors.New("engine: runner is nil")
	}
	inSchema := req.InputSchemaJSON
	if req.InputSchema != nil {
		inSchema = req.InputSchema.Bytes()
	}
	outSchema := req.OutputSchemaJSON
	if req.OutputSchema != nil {
		outSchema = req.OutputSchema.Bytes()
	}
	return r.inner.Run(ctx, runner.RunRequest{
		RunID:              req.RunID,
		PolicyName:         req.PolicyName,
		DedupeKey:          req.DedupeKey,
		Model:              req.Model,
		FallbackModel:      req.FallbackModel,
		MaxOutputTokens:    req.MaxOutputTokens,
		ReasoningEffort:    req.ReasoningEffort,
		RepoStandards:      req.RepoStandards,
		SystemPrompt:       req.SystemPrompt,
		UserMessage:        req.UserMessage,
		InputJSON:          req.InputJSON,
		InputSchema:        inSchema,
		OutputSchema:       outSchema,
		Limits:             req.Limits,
		GovernorConfig:     req.GovernorConfig,
		Governor:           req.Governor,
		CodeMode:           req.CodeMode,
		Tools:              req.Tools,
		Sandbox:            req.Sandbox,
		BeforeSandboxClose: req.BeforeSandboxClose,
		NextSeq:            req.NextSeq,
	})
}

// Verify runs a toolless strict-schema verification turn against an independent
// model and returns the structured verdict.
func (r *Runner) Verify(ctx context.Context, req VerifyRequest) (*VerifyResult, error) {
	if r == nil || r.inner == nil {
		return nil, errors.New("engine: runner is nil")
	}
	return r.inner.Verify(ctx, req)
}
