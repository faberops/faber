package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/faberops/faber/internal/engine/codemode"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

// Event carries a structured lifecycle or step event emitted during Runner.Run
// or Runner.Verify.
type Event struct {
	RunID      string         `json:"runId,omitempty"`
	PolicyName string         `json:"policyName,omitempty"`
	Type       string         `json:"type"`
	Payload    map[string]any `json:"payload,omitempty"`
	Timestamp  time.Time      `json:"timestamp"`
}

// EventSink receives structured run events emitted by Runner without requiring
// a backing store.
type EventSink interface {
	Emit(ctx context.Context, event Event)
}

// EventSinkFunc adapts a function into an EventSink.
type EventSinkFunc func(ctx context.Context, event Event)

// Emit invokes the underlying function when non-nil.
func (f EventSinkFunc) Emit(ctx context.Context, event Event) {
	if f != nil {
		f(ctx, event)
	}
}

// Runner executes bounded ReAct loops integrating LLM calls, strict schemas,
// external governors, staged tool-output truncation, SQLite steps, SSE events,
// Prometheus metrics and OpenTelemetry spans.
type Runner struct {
	LLM        llm.Client
	Store      store.Store
	EventSink  EventSink
	Metrics    *observability.Metrics
	Logger     *slog.Logger
	CodeMode   CodeModeConfig
	Compaction CompactionConfig
}

// RunRequest carries all inputs for executing a single RemediationRun.
type RunRequest struct {
	RunID                  string
	PolicyName             string
	DedupeKey              string
	Model                  string
	FallbackModel          string
	MaxOutputTokens        int
	ReasoningEffort        string
	RepoStandards          string
	SystemPrompt           string
	UserMessage            string
	InputJSON              []byte
	InputSchema            []byte
	OutputSchema           []byte
	Limits                 governor.LimitsSpec
	GovernorConfig         *governor.Config
	Governor               *governor.Governor
	CodeMode               *CodeModeConfig
	Compaction             *CompactionConfig
	Tools                  []Tool
	Sandbox                SandboxProvider
	BeforeLoop             func(ctx context.Context, session SandboxSession) (extraContext string, err error)
	BeforeSubmit           func(ctx context.Context, output json.RawMessage, session SandboxSession) (feedback string, err error)
	MaxSelfCorrectAttempts int
	PerTurnTimeout         time.Duration
	BeforeSandboxClose     func(ctx context.Context, session SandboxSession, res *RunResult) error
	NextSeq                func() int
}

// RunResult summarizes the outcome, structured output and resource usage of a run.
type RunResult struct {
	Output           json.RawMessage
	Steps            int
	Tier             int
	SandboxClaimName string
	Usage            llm.Usage
	UsedFallback     bool
	Repaired         bool
	Model            string
	CompactionCount  int
}

// Run executes the bounded ReAct loop and returns partial usage stats even on failure.
func (r *Runner) Run(ctx context.Context, req RunRequest) (result *RunResult, err error) {
	if r.LLM == nil {
		return nil, errors.New("runner: LLM client is required")
	}
	if req.Model == "" {
		return nil, errors.New("runner: model is required")
	}

	logger := observability.WithRunContext(r.Logger, ctx, observability.RunLogAttrs{
		RunID:     req.RunID,
		Policy:    req.PolicyName,
		DedupeKey: req.DedupeKey,
	})

	ctx, rootSpan := observability.Tracer().Start(ctx, "faber.run",
		trace.WithAttributes(
			attribute.String("faber.run_id", req.RunID),
			attribute.String("faber.policy", req.PolicyName),
			attribute.String("faber.dedupe_key", req.DedupeKey),
			attribute.String("faber.model", req.Model),
		),
	)
	defer func() {
		if err != nil {
			rootSpan.RecordError(err)
			rootSpan.SetStatus(codes.Error, err.Error())
		} else {
			rootSpan.SetStatus(codes.Ok, "completed")
		}
		rootSpan.End()
	}()

	res := &RunResult{Model: req.Model}

	// Validate structured input BEFORE spending any LLM tokens.
	if err := schema.ValidateInput(req.InputSchema, req.InputJSON); err != nil {
		r.publishEvent(ctx, req, "run.failed", map[string]any{"error": err.Error()})
		return res, fmt.Errorf("runner: %w", err)
	}

	gov := req.Governor
	var wallTimeout time.Duration
	if gov == nil {
		govCfg, err := resolveGovernorConfig(req)
		if err != nil {
			return res, err
		}
		gov = governor.New(govCfg)
		wallTimeout = govCfg.WallTimeout
	} else {
		wallTimeout = gov.WallTimeout()
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if wallTimeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, wallTimeout)
		defer cancel()
	}

	// Optional Stage 2 Tier 1 sandbox hook.
	tools := make([]Tool, 0, len(req.Tools)+5)
	tools = append(tools, req.Tools...)
	var sandboxSession SandboxSession
	if req.Sandbox != nil {
		session, acqErr := req.Sandbox.Acquire(runCtx, req.RunID)
		if acqErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": acqErr.Error()})
			return res, fmt.Errorf("runner: acquire sandbox: %w", acqErr)
		}
		sandboxSession = session
		res.Tier = 1
		res.SandboxClaimName = session.ClaimName()
		tools = append(tools, session.Tools()...)
		defer func() {
			closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer closeCancel()
			if closeErr := session.Close(closeCtx); closeErr != nil {
				logger.Warn("close sandbox session failed", slog.Any("error", closeErr))
			}
		}()
	}

	finalizeSandbox := func() error {
		if sandboxSession == nil || req.BeforeSandboxClose == nil {
			return nil
		}
		return req.BeforeSandboxClose(runCtx, sandboxSession, res)
	}

	codeModeCfg := r.CodeMode
	if req.CodeMode != nil {
		codeModeCfg = *req.CodeMode
	}

	compactionCfg := r.Compaction
	if req.Compaction != nil {
		compactionCfg = *req.Compaction
	}

	toolMap := make(map[string]Tool, len(tools)+1)
	toolDefs := make([]llm.ToolDefinition, 0, len(tools)+2)
	codeModeActive := false

	var codeModeRT *codemode.Runtime
	if codeModeCfg.Enabled && len(tools) > 0 {
		codeModeRT = r.buildCodeModeRuntime(codeModeCfg, req, gov, tools)
		if codeModeRT.WrappedCount() > 0 {
			codeModeActive = true
			runScript := NewRunScriptTool(codeModeRT)
			runScriptDef := runScript.Definition()
			toolMap[runScriptDef.Name] = runScript
			toolDefs = append(toolDefs, runScriptDef)
		}
	}

	for _, t := range tools {
		def := t.Definition()
		toolMap[def.Name] = t
		if codeModeActive && codeModeCfg.HideWrappedTools && codeModeRT.IsWrapped(def.Name) {
			continue
		}
		toolDefs = append(toolDefs, def)
	}

	toolless := len(toolMap) == 0
	var responseFormat *llm.ResponseFormat
	if toolless {
		if len(req.OutputSchema) > 0 {
			rf, rfErr := schema.BuildResponseFormat(sanitizeToolSegment(req.PolicyName)+"_output", req.OutputSchema)
			if rfErr != nil {
				return res, fmt.Errorf("runner: %w", rfErr)
			}
			responseFormat = rf
		}
	} else {
		submitDef, subErr := schema.BuildSubmitResultTool(req.OutputSchema)
		if subErr != nil {
			return res, fmt.Errorf("runner: %w", subErr)
		}
		toolDefs = append(toolDefs, submitDef)
	}

	toolOutputBytes := int(req.Limits.ToolOutputBytes)
	if toolOutputBytes <= 0 {
		toolOutputBytes = DefaultToolOutputBytes
	}

	startPayload := map[string]any{
		"model": req.Model,
		"tier":  res.Tier,
		"tools": len(toolMap),
	}
	if codeModeActive {
		startPayload["codeMode"] = true
	}
	r.publishEvent(runCtx, req, "run.started", startPayload)

	userMsg := req.UserMessage
	if req.BeforeLoop != nil {
		extraCtx, gatherErr := req.BeforeLoop(runCtx, sandboxSession)
		if gatherErr != nil {
			logger.Warn("deterministic gather hook failed, continuing into worker loop", slog.Any("error", gatherErr))
		} else if strings.TrimSpace(extraCtx) != "" {
			userMsg = strings.TrimSpace(userMsg) + "\n\n" + strings.TrimSpace(extraCtx)
		}
	}
	messages := []llm.Message{
		{Role: llm.RoleUser, Content: userMsg},
	}
	seq := 0
	nextSeq := func() int {
		if req.NextSeq != nil {
			return req.NextSeq()
		}
		seq++
		return seq
	}
	forcedSubmit := false

	syncStats := func() {
		st := gov.Stats()
		res.Steps = st.Steps
		res.Usage = llm.Usage{
			InputTokens:     st.InputTokens,
			CachedTokens:    st.CachedTokens,
			OutputTokens:    st.OutputTokens,
			ReasoningTokens: st.ReasoningTokens,
			CostUSD:         st.CostUSD,
		}
	}

	perTurnTimeout := req.PerTurnTimeout
	if perTurnTimeout <= 0 {
		perTurnTimeout = defaultPerTurnTimeout
	}
	callLLM := func(turnCtx context.Context, msgs []llm.Message, choice *llm.ToolChoice, rf *llm.ResponseFormat) (*llm.Response, error) {
		if err := gov.CheckBeforeTurn(turnCtx); err != nil {
			return nil, err
		}

		tCtx, span := observability.Tracer().Start(turnCtx, "faber.llm_turn",
			trace.WithAttributes(attribute.String("faber.model", req.Model)),
		)
		start := time.Now()
		turnSysPrompt := req.SystemPrompt
		if codeModeActive {
			turnSysPrompt = strings.TrimSpace(turnSysPrompt) + "\n\nStarlark Code Mode (run_script) is active for read-only Kubernetes, metrics, logs, OCI, and memory tools. Use batch([call(fn, ...), ...]) inside one run_script invocation to gather and filter evidence in parallel rather than calling tools one by one. For sandbox inspection, edits, and offline validation, batch related commands into a single sandbox_run_cmd call instead of issuing many small sequential commands."
		}
		if budgetNotice := formatTurnBudgetNotice(turnCtx, gov); budgetNotice != "" {
			turnSysPrompt = strings.TrimSpace(turnSysPrompt) + "\n\n" + budgetNotice
		}
		invokeOnce := func(model, fallback string) (*llm.Response, error) {
			attemptCtx := tCtx
			var cancelAttempt context.CancelFunc
			if perTurnTimeout > 0 {
				if dl, hasDL := tCtx.Deadline(); !hasDL || time.Until(dl) > perTurnTimeout {
					attemptCtx, cancelAttempt = context.WithTimeout(tCtx, perTurnTimeout)
				}
			}
			if cancelAttempt != nil {
				defer cancelAttempt()
			}
			return r.LLM.Generate(attemptCtx, llm.Request{
				Model:           model,
				FallbackModel:   fallback,
				RepoStandards:   req.RepoStandards,
				SystemPrompt:    turnSysPrompt,
				Messages:        msgs,
				Tools:           toolDefs,
				ToolChoice:      choice,
				ResponseFormat:  rf,
				MaxOutputTokens: req.MaxOutputTokens,
				ReasoningEffort: req.ReasoningEffort,
			})
		}
		resp, callErr := invokeOnce(req.Model, req.FallbackModel)
		if callErr != nil && turnCtx.Err() == nil && isRetryableLLMTurnError(callErr) {
			retryModel := req.Model
			usedFallbackRetry := false
			if fb := strings.TrimSpace(req.FallbackModel); fb != "" && fb != req.Model {
				retryModel = fb
				usedFallbackRetry = true
			}
			logger.Warn("llm turn failed transiently, retrying turn",
				slog.String("run_id", req.RunID),
				slog.String("model", req.Model),
				slog.String("retry_model", retryModel),
				slog.Any("error", callErr),
			)
			r.publishEvent(turnCtx, req, "run.llm_retry", map[string]any{
				"model":      req.Model,
				"retryModel": retryModel,
				"error":      singleLineSnippet(callErr.Error(), 200),
			})
			resp, callErr = invokeOnce(retryModel, "")
			if callErr == nil && resp != nil && usedFallbackRetry {
				resp.UsedFallback = true
			}
		}
		dur := time.Since(start)
		if callErr != nil {
			span.RecordError(callErr)
			span.SetStatus(codes.Error, callErr.Error())
			span.End()
			return nil, callErr
		}

		gov.RecordTurn(resp.Usage)
		syncStats()
		res.Model = resp.Model
		if resp.UsedFallback {
			res.UsedFallback = true
		}

		if r.Metrics != nil {
			r.Metrics.AddTokens(req.PolicyName, resp.Model, observability.TokenKindInput, resp.Usage.InputTokens)
			r.Metrics.AddTokens(req.PolicyName, resp.Model, observability.TokenKindCached, resp.Usage.CachedTokens)
			r.Metrics.AddTokens(req.PolicyName, resp.Model, observability.TokenKindOutput, resp.Usage.OutputTokens)
			r.Metrics.AddTokens(req.PolicyName, resp.Model, observability.TokenKindReasoning, resp.Usage.ReasoningTokens)
			r.Metrics.AddCostUSD(req.PolicyName, resp.Model, resp.Usage.CostUSD)
		}

		span.SetAttributes(
			attribute.String("faber.effective_model", resp.Model),
			attribute.Int64("faber.input_tokens", resp.Usage.InputTokens),
			attribute.Int64("faber.cached_tokens", resp.Usage.CachedTokens),
			attribute.Int64("faber.output_tokens", resp.Usage.OutputTokens),
			attribute.Float64("faber.cost_usd", resp.Usage.CostUSD),
		)
		span.End()

		r.recordStep(turnCtx, req, &store.RunStep{
			RunID:        req.RunID,
			Seq:          nextSeq(),
			Kind:         store.StepKindLLMTurn,
			Model:        resp.Model,
			Name:         fmt.Sprintf("turn-%d", res.Steps),
			PayloadJSON:  mustJSON(map[string]any{"finishReason": resp.FinishReason, "toolCalls": len(resp.ToolCalls), "content": resp.Content, "reasoning": resp.ReasoningContent}),
			DurationMs:   dur.Milliseconds(),
			InputTokens:  resp.Usage.InputTokens,
			CachedTokens: resp.Usage.CachedTokens,
			OutputTokens: resp.Usage.OutputTokens,
			CostUSD:      resp.Usage.CostUSD,
		})
		return resp, nil
	}

	validateOutput := func(candidate []byte, useSubmitTool bool, submitCall *llm.ToolCall, extraSubmitCalls []llm.ToolCall) ([]byte, error) {
		validated, repaired, valErr := schema.ValidateOrRepair(runCtx, req.OutputSchema, candidate, func(repairCtx context.Context, repairPrompt string) ([]byte, error) {
			repairMsgs := append([]llm.Message(nil), messages...)
			if useSubmitTool && submitCall != nil {
				// Pair every pending submit_result tool_call_id with a RoleTool
				// response carrying the schema validation error before the repair turn.
				repairMsgs = append(repairMsgs, llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: submitCall.ID,
					ToolName:   submitCall.Name,
					Content:    repairPrompt,
				})
				for _, extra := range extraSubmitCalls {
					repairMsgs = append(repairMsgs, llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: extra.ID,
						ToolName:   extra.Name,
						Content:    "Ignored duplicate submit_result tool call.",
					})
				}
			} else {
				repairMsgs = append(repairMsgs, llm.Message{
					Role:    llm.RoleUser,
					Content: repairPrompt,
				})
			}
			var choice *llm.ToolChoice
			var rf *llm.ResponseFormat
			if useSubmitTool {
				choice = &llm.ToolChoice{Mode: "tool", Name: schema.SubmitResultToolName}
			} else {
				rf = responseFormat
			}
			repairResp, repErr := callLLM(repairCtx, repairMsgs, choice, rf)
			if repErr != nil {
				return nil, repErr
			}
			if useSubmitTool {
				for _, tc := range repairResp.ToolCalls {
					if tc.Name == schema.SubmitResultToolName {
						return tc.Arguments, nil
					}
				}
			}
			return []byte(strings.TrimSpace(repairResp.Content)), nil
		})
		if repaired {
			res.Repaired = true
		}
		return validated, valErr
	}

	// Toolless execution path: native strict json_schema response_format + 1 optional repair turn.
	if toolless {
		resp, callErr := callLLM(runCtx, messages, nil, responseFormat)
		if callErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": callErr.Error()})
			return res, callErr
		}
		if budgetErr := gov.CheckAfterTurn(runCtx); budgetErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": budgetErr.Error()})
			return res, budgetErr
		}
		messages = append(messages, llm.Message{
			Role:             llm.RoleAssistant,
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
		})
		validated, valErr := validateOutput([]byte(strings.TrimSpace(resp.Content)), false, nil, nil)
		if valErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": valErr.Error()})
			return res, valErr
		}
		if budgetErr := gov.CheckAfterTurn(runCtx); budgetErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": budgetErr.Error()})
			return res, budgetErr
		}
		res.Output = json.RawMessage(validated)
		if hookErr := finalizeSandbox(); hookErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": hookErr.Error()})
			return res, hookErr
		}
		r.publishEvent(ctx, req, "run.completed", map[string]any{"steps": res.Steps, "costUsd": res.Usage.CostUSD})
		return res, nil
	}

	// Multi-step ReAct loop with tools + forced submit_result tool.
	const maxConsecutiveSandboxUnavailable = 3
	consecutiveSandboxUnavailable := 0
	maxSelfCorrect := req.MaxSelfCorrectAttempts
	if maxSelfCorrect <= 0 {
		maxSelfCorrect = defaultMaxSelfCorrectAttempts
	}
	selfCorrectAttempts := 0
	for {
		if compactionCfg.Enabled {
			var didCompact bool
			var cStats CompactionStats
			messages, didCompact, cStats = CompactMessages(messages, compactionCfg)
			if didCompact {
				res.CompactionCount++
				r.publishEvent(runCtx, req, "run.compacted", map[string]any{
					"beforeMessages":        cStats.BeforeMessages,
					"afterMessages":         cStats.AfterMessages,
					"beforeEstimatedTokens": cStats.BeforeEstimatedTokens,
					"afterEstimatedTokens":  cStats.AfterEstimatedTokens,
					"compactedTurns":        cStats.CompactedTurns,
					"compactedToolResults":  cStats.CompactedToolResults,
				})
			}
		}

		var choice *llm.ToolChoice
		if forcedSubmit {
			choice = &llm.ToolChoice{Mode: "tool", Name: schema.SubmitResultToolName}
		} else {
			choice = &llm.ToolChoice{Mode: "auto"}
		}

		resp, callErr := callLLM(runCtx, messages, choice, nil)
		if callErr != nil {
			r.publishEvent(ctx, req, "run.failed", map[string]any{"error": callErr.Error()})
			return res, callErr
		}

		messages = append(messages, llm.Message{
			Role:             llm.RoleAssistant,
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
		})

		if len(resp.ToolCalls) == 0 {
			trimmed := []byte(strings.TrimSpace(resp.Content))
			if len(trimmed) > 0 && schema.ValidateOutput(req.OutputSchema, trimmed) == nil {
				if budgetErr := gov.CheckAfterTurn(runCtx); budgetErr != nil {
					r.publishEvent(ctx, req, "run.failed", map[string]any{"error": budgetErr.Error()})
					return res, budgetErr
				}
				res.Output = json.RawMessage(trimmed)
				if hookErr := finalizeSandbox(); hookErr != nil {
					r.publishEvent(ctx, req, "run.failed", map[string]any{"error": hookErr.Error()})
					return res, hookErr
				}
				r.publishEvent(ctx, req, "run.completed", map[string]any{"steps": res.Steps, "costUsd": res.Usage.CostUSD})
				return res, nil
			}
			forcedSubmit = true
			messages = append(messages, llm.Message{
				Role:    llm.RoleUser,
				Content: "Call the submit_result tool now with your final structured JSON output.",
			})
			continue
		}

		// Execute non-submit tool calls first so every companion tool call runs
		// and produces a paired RoleTool message before validating submit_result.
		otherCalls := make([]llm.ToolCall, 0, len(resp.ToolCalls))
		var submitCalls []llm.ToolCall
		for _, tc := range resp.ToolCalls {
			if tc.Name == schema.SubmitResultToolName {
				submitCalls = append(submitCalls, tc)
			} else {
				otherCalls = append(otherCalls, tc)
			}
		}

		for _, tc := range otherCalls {
			if err := gov.CheckBeforeToolCall(runCtx, tc.Name, tc.Arguments); err != nil {
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": err.Error()})
				return res, err
			}

			r.recordStep(runCtx, req, &store.RunStep{
				RunID:       req.RunID,
				Seq:         nextSeq(),
				Kind:        store.StepKindToolCall,
				Name:        tc.Name,
				PayloadJSON: string(tc.Arguments),
			})

			toolCtx, toolSpan := observability.Tracer().Start(runCtx, "faber.tool_call",
				trace.WithAttributes(attribute.String("faber.tool", tc.Name)),
			)
			toolStart := time.Now()
			toolOut, toolErr := r.executeTool(toolCtx, toolMap, tc)
			toolDur := time.Since(toolStart)
			attachToolSpanMetadata(toolSpan, toolOut.Metadata)
			statusLabel := "ok"
			if toolErr != nil || toolOut.IsError {
				statusLabel = "error"
				if toolErr != nil {
					toolSpan.RecordError(toolErr)
					toolSpan.SetStatus(codes.Error, toolErr.Error())
				}
			} else {
				toolSpan.SetStatus(codes.Ok, "ok")
			}
			toolSpan.End()

			if r.Metrics != nil {
				r.Metrics.IncToolCall(req.PolicyName, tc.Name, statusLabel)
			}

			inlineContent := toolOut.Content
			truncated := false
			artifactID := ""
			if len(inlineContent) > toolOutputBytes {
				if r.Store != nil && req.RunID != "" {
					ct := toolOut.ContentType
					if ct == "" {
						ct = "text/plain"
					}
					art := &store.Artifact{
						RunID:       req.RunID,
						Kind:        store.ArtifactKindToolStdout,
						ContentType: ct,
						Body:        []byte(inlineContent),
					}
					if putErr := r.Store.PutArtifact(runCtx, art); putErr != nil {
						logger.Warn("failed to store tool stdout artifact", slog.String("tool", tc.Name), slog.Any("error", putErr))
					} else {
						artifactID = art.ID
					}
				}
				inlineContent, truncated = TruncateToolOutput(inlineContent, toolOutputBytes, artifactID)
			}

			stepPayload := map[string]any{
				"output":  inlineContent,
				"isError": toolErr != nil || toolOut.IsError,
			}
			if len(toolOut.Metadata) > 0 {
				stepPayload["metadata"] = toolOut.Metadata
			}

			r.recordStepWithMetadata(runCtx, req, &store.RunStep{
				RunID:       req.RunID,
				Seq:         nextSeq(),
				Kind:        store.StepKindToolResult,
				Name:        tc.Name,
				PayloadJSON: mustJSON(stepPayload),
				Truncated:   truncated,
				RawBlobID:   artifactID,
				DurationMs:  toolDur.Milliseconds(),
			}, toolOut.Metadata)

			if governor.IsGovernorError(toolErr) {
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": toolErr.Error()})
				return res, toolErr
			}

			if strings.HasPrefix(tc.Name, "sandbox_") {
				if (toolErr != nil || toolOut.IsError) && isSandboxUnavailableError(inlineContent) {
					consecutiveSandboxUnavailable++
					if consecutiveSandboxUnavailable >= maxConsecutiveSandboxUnavailable {
						sbErr := fmt.Errorf("sandbox unavailable after %d consecutive transport errors: %s",
							consecutiveSandboxUnavailable, singleLineSnippet(inlineContent, 200))
						r.publishEvent(ctx, req, "run.failed", map[string]any{"error": sbErr.Error()})
						return res, sbErr
					}
				} else {
					consecutiveSandboxUnavailable = 0
				}
			}

			stallWarn, stallErr := gov.RecordToolOutcome(tc.Name, toolErr != nil || toolOut.IsError, inlineContent)
			if stallErr != nil {
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": stallErr.Error()})
				return res, stallErr
			}
			if stallWarn != "" {
				inlineContent = inlineContent + "\n\n" + stallWarn
			}

			messages = append(messages, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    inlineContent,
			})
		}

		if len(submitCalls) > 0 {
			tc := submitCalls[0]
			if budgetErr := gov.CheckAfterTurn(runCtx); budgetErr != nil {
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": budgetErr.Error()})
				return res, budgetErr
			}
			r.recordStep(runCtx, req, &store.RunStep{
				RunID:       req.RunID,
				Seq:         nextSeq(),
				Kind:        store.StepKindToolCall,
				Name:        tc.Name,
				PayloadJSON: string(tc.Arguments),
			})
			validated, valErr := validateOutput(tc.Arguments, true, &tc, submitCalls[1:])
			if valErr != nil {
				if r.Metrics != nil {
					r.Metrics.IncToolCall(req.PolicyName, tc.Name, "error")
				}
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": valErr.Error()})
				return res, valErr
			}
			if budgetErr := gov.CheckAfterTurn(runCtx); budgetErr != nil {
				if r.Metrics != nil {
					r.Metrics.IncToolCall(req.PolicyName, tc.Name, "error")
				}
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": budgetErr.Error()})
				return res, budgetErr
			}
			if req.BeforeSubmit != nil && selfCorrectAttempts < maxSelfCorrect {
				feedback, checkErr := req.BeforeSubmit(runCtx, validated, sandboxSession)
				if checkErr != nil {
					r.publishEvent(ctx, req, "run.failed", map[string]any{"error": checkErr.Error()})
					return res, checkErr
				}
				if strings.TrimSpace(feedback) != "" {
					selfCorrectAttempts++
					if r.Metrics != nil {
						r.Metrics.IncToolCall(req.PolicyName, tc.Name, "error")
					}
					msg := fmt.Sprintf("Verification gate failed (attempt %d/%d). Fix these issues in the sandbox before calling submit_result again:\n%s",
						selfCorrectAttempts, maxSelfCorrect, strings.TrimSpace(feedback))
					r.recordStep(runCtx, req, &store.RunStep{
						RunID:       req.RunID,
						Seq:         nextSeq(),
						Kind:        store.StepKindToolResult,
						Name:        tc.Name,
						PayloadJSON: mustJSON(map[string]any{"accepted": false, "isError": true, "output": msg}),
					})
					messages = append(messages, llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: tc.ID,
						ToolName:   tc.Name,
						Content:    msg,
					})
					for _, extra := range submitCalls[1:] {
						messages = append(messages, llm.Message{
							Role:       llm.RoleTool,
							ToolCallID: extra.ID,
							ToolName:   extra.Name,
							Content:    "Skipped duplicate submit_result while fixing verification findings.",
						})
					}
					forcedSubmit = false
					continue
				}
			}
			if r.Metrics != nil {
				r.Metrics.IncToolCall(req.PolicyName, tc.Name, "ok")
			}
			r.recordStep(runCtx, req, &store.RunStep{
				RunID:       req.RunID,
				Seq:         nextSeq(),
				Kind:        store.StepKindToolResult,
				Name:        tc.Name,
				PayloadJSON: `{"accepted":true}`,
			})
			res.Output = json.RawMessage(validated)
			if hookErr := finalizeSandbox(); hookErr != nil {
				r.publishEvent(ctx, req, "run.failed", map[string]any{"error": hookErr.Error()})
				return res, hookErr
			}
			r.publishEvent(ctx, req, "run.completed", map[string]any{"steps": res.Steps, "costUsd": res.Usage.CostUSD})
			return res, nil
		}
	}
}

const (
	defaultPerTurnTimeout         = 90 * time.Second
	defaultMaxSelfCorrectAttempts = 2
)

func formatTurnBudgetNotice(ctx context.Context, gov *governor.Governor) string {
	if gov == nil {
		return ""
	}
	st := gov.Stats()
	maxSteps := gov.MaxSteps()
	nearStepCap := maxSteps >= 5 && st.Steps*10 >= maxSteps*6
	var remaining time.Duration
	nearTimeCap := false
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			remaining = time.Until(dl)
			if remaining > 0 && remaining <= 2*time.Minute {
				nearTimeCap = true
			}
		}
	}
	if !nearStepCap && !nearTimeCap {
		return ""
	}
	var parts []string
	if maxSteps > 0 {
		parts = append(parts, fmt.Sprintf("turn %d/%d", st.Steps+1, maxSteps))
	}
	if remaining > 0 {
		parts = append(parts, fmt.Sprintf("%s remaining", remaining.Round(time.Second)))
	}
	return fmt.Sprintf("Budget notice (%s): stop exploratory reads, batch any remaining edit or validation into one command, and call submit_result now.", strings.Join(parts, ", "))
}

func isRetryableLLMTurnError(err error) bool {
	if err == nil || governor.IsGovernorError(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"context deadline exceeded",
		"i/o timeout",
		"unexpected eof",
		"connection reset",
		"status 429",
		"http 429",
		"status 500",
		"status 502",
		"status 503",
		"status 504",
		"http 502",
		"http 503",
		"http 504",
		"bad gateway",
		"service unavailable",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (r *Runner) executeTool(ctx context.Context, toolMap map[string]Tool, tc llm.ToolCall) (ToolOutput, error) {
	t, ok := toolMap[tc.Name]
	if !ok {
		err := fmt.Errorf("unknown tool %q", tc.Name)
		return ToolOutput{Content: err.Error(), IsError: true}, err
	}
	out, err := t.Execute(ctx, tc.Arguments)
	if err != nil && out.Content == "" {
		out.Content = err.Error()
		out.IsError = true
	}
	return out, err
}

func (r *Runner) recordStep(ctx context.Context, req RunRequest, step *store.RunStep) {
	r.recordStepWithMetadata(ctx, req, step, nil)
}

func (r *Runner) recordStepWithMetadata(ctx context.Context, req RunRequest, step *store.RunStep, metadata map[string]any) {
	if r.Store != nil && req.RunID != "" {
		if err := r.Store.AppendStep(ctx, step); err != nil && r.Logger != nil {
			r.Logger.Warn("append step failed", slog.String("run_id", req.RunID), slog.Int("seq", step.Seq), slog.Any("error", err))
		}
	}
	payload := map[string]any{
		"seq":       step.Seq,
		"kind":      step.Kind,
		"name":      step.Name,
		"truncated": step.Truncated,
		"rawBlobId": step.RawBlobID,
	}
	if len(metadata) > 0 {
		payload["metadata"] = metadata
		payload["durationMs"] = step.DurationMs
	}
	r.publishEvent(ctx, req, "run.step", payload)
}

func (r *Runner) buildCodeModeRuntime(cfg CodeModeConfig, req RunRequest, gov *governor.Governor, tools []Tool) *codemode.Runtime {
	bindings := make([]codemode.ToolBinding, 0, len(tools))
	for _, t := range tools {
		origTool := t
		def := origTool.Definition()
		rawName := def.Name
		var mcpSrv, mcpTool string
		if meta, ok := origTool.(mcpToolMetadata); ok {
			mcpSrv, mcpTool = meta.MCPCoordinates()
		}
		bindings = append(bindings, codemode.ToolBinding{
			Definition: def,
			MCPServer:  mcpSrv,
			MCPTool:    mcpTool,
			Execute: func(callCtx context.Context, args json.RawMessage) (codemode.ToolOutput, error) {
				tCtx, tSpan := observability.Tracer().Start(callCtx, "faber.tool_call",
					trace.WithAttributes(
						attribute.String("faber.tool", rawName),
						attribute.Bool("faber.codemode.nested", true),
					),
				)
				out, callErr := origTool.Execute(tCtx, args)
				statusLabel := "ok"
				if callErr != nil || out.IsError {
					statusLabel = "error"
					if callErr != nil {
						tSpan.RecordError(callErr)
						tSpan.SetStatus(codes.Error, callErr.Error())
					}
				} else {
					tSpan.SetStatus(codes.Ok, "ok")
				}
				tSpan.End()
				if r.Metrics != nil {
					r.Metrics.IncToolCall(req.PolicyName, rawName, statusLabel)
				}
				return codemode.ToolOutput{
					Content:     out.Content,
					ContentType: out.ContentType,
					IsError:     out.IsError,
				}, callErr
			},
		})
	}

	hooks := codemode.Hooks{
		BeforeToolCall: func(callCtx context.Context, rawToolName string, args json.RawMessage) error {
			return gov.CheckBeforeToolCall(callCtx, rawToolName, args)
		},
		IsAbortError: governor.IsGovernorError,
	}
	return codemode.NewRuntime(cfg, bindings, hooks)
}

func attachToolSpanMetadata(span trace.Span, meta map[string]any) {
	if len(meta) == 0 {
		return
	}
	if v, ok := meta["durationMs"].(int64); ok {
		span.SetAttributes(attribute.Int64("faber.codemode.duration_ms", v))
	}
	if v, ok := meta["executionSteps"].(uint64); ok {
		span.SetAttributes(attribute.Int64("faber.codemode.execution_steps", int64(min(v, uint64(1<<62)))))
	}
	if v, ok := meta["nestedToolCalls"].(int); ok {
		span.SetAttributes(attribute.Int("faber.codemode.nested_tool_calls", v))
	}
	if v, ok := meta["resultBytes"].(int); ok {
		span.SetAttributes(attribute.Int("faber.codemode.result_bytes", v))
	}
	if v, ok := meta["toolsInvoked"].([]string); ok && len(v) > 0 {
		span.SetAttributes(attribute.StringSlice("faber.codemode.tools_invoked", v))
	}
}

func (r *Runner) publishEvent(ctx context.Context, req RunRequest, eventType string, payload map[string]any) {
	if r.EventSink != nil {
		r.EventSink.Emit(ctx, Event{
			RunID:      req.RunID,
			PolicyName: req.PolicyName,
			Type:       eventType,
			Payload:    payload,
			Timestamp:  time.Now().UTC(),
		})
	}
	if r.Store == nil || req.RunID == "" {
		return
	}
	if _, err := r.Store.Publish(ctx, store.RunEvent{
		RunID:       req.RunID,
		PolicyName:  req.PolicyName,
		Type:        eventType,
		PayloadJSON: mustJSON(payload),
	}); err != nil && r.Logger != nil {
		r.Logger.Warn("publish run event failed", slog.String("run_id", req.RunID), slog.String("type", eventType), slog.Any("error", err))
	}
}

func resolveGovernorConfig(req RunRequest) (governor.Config, error) {
	if req.GovernorConfig != nil {
		return *req.GovernorConfig, nil
	}
	return governor.ConfigFromLimits(req.Limits)
}

func isSandboxUnavailableError(out string) bool {
	lower := strings.ToLower(out)
	for _, needle := range []string{
		"code = unavailable",
		"produced zero addresses",
		"no such host",
		"connection refused",
		"error while dialing",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
