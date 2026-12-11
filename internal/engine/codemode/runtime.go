package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	starlarkjson "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// Runtime is an immutable, goroutine-safe hermetic Starlark script runner
// bound to a fixed set of read-only Go tools.
type Runtime struct {
	cfg        Config
	bound      []*boundTool
	wrappedRaw map[string]bool
	hooks      Hooks
}

// NewRuntime constructs a hermetic Starlark Runtime over the allowed subset of
// bindings. Excluded tools (mutating, sandbox, or denied tools) are omitted.
func NewRuntime(cfg Config, bindings []ToolBinding, hooks Hooks) *Runtime {
	norm := cfg.normalized()
	bound := buildBoundTools(norm, bindings)
	wrapped := make(map[string]bool, len(bound))
	for _, bt := range bound {
		wrapped[bt.binding.Definition.Name] = true
	}
	return &Runtime{
		cfg:        norm,
		bound:      bound,
		wrappedRaw: wrapped,
		hooks:      hooks,
	}
}

// Config returns the normalized configuration enforced by this Runtime.
func (rt *Runtime) Config() Config {
	return rt.cfg
}

// WrappedCount returns the number of tools exposed inside Starlark namespaces.
func (rt *Runtime) WrappedCount() int {
	return len(rt.bound)
}

// IsWrapped reports whether rawToolName is bound into this Starlark Runtime.
func (rt *Runtime) IsWrapped(rawToolName string) bool {
	return rt.wrappedRaw[rawToolName]
}

// WrappedToolNames returns the sorted raw names of all bound tools.
func (rt *Runtime) WrappedToolNames() []string {
	out := make([]string, 0, len(rt.wrappedRaw))
	for name := range rt.wrappedRaw {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (rt *Runtime) namespaceNames() []string {
	seen := make(map[string]bool, len(rt.bound))
	out := make([]string, 0)
	for _, bt := range rt.bound {
		if !seen[bt.namespace] {
			seen[bt.namespace] = true
			out = append(out, bt.namespace)
		}
	}
	sort.Strings(out)
	return out
}

func (rt *Runtime) toolsInNamespace(ns string) []*boundTool {
	out := make([]*boundTool, 0)
	for _, bt := range rt.bound {
		if bt.namespace == ns {
			out = append(out, bt)
		}
	}
	return out
}

// Execute runs a single Starlark script hermetically under the configured
// step, timeout, tool-call, output-size, and batch-concurrency budgets.
func (rt *Runtime) Execute(ctx context.Context, script string) (*ExecResult, error) {
	start := time.Now()
	if strings.TrimSpace(script) == "" {
		return &ExecResult{}, ErrEmptyScript
	}
	if len(script) > maxScriptBytes {
		return &ExecResult{}, fmt.Errorf("%w (%d > %d bytes)", ErrScriptTooLarge, len(script), maxScriptBytes)
	}

	execCtx, cancel := context.WithTimeout(ctx, rt.cfg.Timeout)
	defer cancel()

	state := &execState{
		ctx: execCtx,
		rt:  rt,
	}

	var hitMaxSteps atomic.Bool
	thread := &starlark.Thread{
		Name: "codemode",
		Print: func(_ *starlark.Thread, msg string) {
			state.recordLog(msg)
		},
		Load: func(_ *starlark.Thread, module string) (starlark.StringDict, error) {
			return nil, fmt.Errorf("%w: %q", ErrLoadDisabled, module)
		},
		OnMaxSteps: func(t *starlark.Thread) {
			hitMaxSteps.Store(true)
			t.Cancel("max execution steps exceeded")
		},
	}
	thread.SetMaxExecutionSteps(rt.cfg.MaxSteps)

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-execCtx.Done():
			if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
				thread.Cancel("script timeout exceeded")
			} else {
				thread.Cancel("script context canceled")
			}
		case <-done:
		}
	}()

	predeclared := state.buildPredeclared()
	fileOpts := &syntax.FileOptions{
		Set:             true,
		While:           false,
		TopLevelControl: true,
		GlobalReassign:  true,
		Recursion:       false,
	}

	_, execErr := starlark.ExecFileOptions(fileOpts, thread, "script.star", script, predeclared)
	close(done)
	<-watcherDone

	res := &ExecResult{
		Duration:       time.Since(start),
		ExecutionSteps: thread.ExecutionSteps(),
		ToolCalls:      state.snapshotToolCalls(),
		Logs:           state.snapshotLogs(),
	}

	if abortErr := state.getAbortErr(); abortErr != nil {
		return res, abortErr
	}
	if hitMaxSteps.Load() {
		return res, fmt.Errorf("%w (%d/%d)", ErrMaxStepsExceeded, res.ExecutionSteps, rt.cfg.MaxSteps)
	}
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return res, fmt.Errorf("%w: %w", ErrTimeoutExceeded, execCtx.Err())
	}
	if execCtx.Err() != nil {
		return res, execCtx.Err()
	}
	if execErr != nil {
		return res, execErr
	}
	if !state.hasResult {
		return res, ErrMissingResult
	}
	res.ResultJSON = state.resultJSON
	return res, nil
}

type execState struct {
	ctx context.Context
	rt  *Runtime

	mu        sync.Mutex
	toolCalls []ToolCallRecord
	toolCount int
	abortErr  error
	logs      []string
	logBytes  int

	// Mutated only on the single Starlark execution thread.
	hasResult  bool
	resultJSON json.RawMessage
}

func (s *execState) recordLog(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logBytes >= maxPrintBytes {
		return
	}
	remaining := maxPrintBytes - s.logBytes
	if len(msg) > remaining {
		msg = msg[:remaining]
	}
	s.logs = append(s.logs, msg)
	s.logBytes += len(msg)
}

func (s *execState) snapshotToolCalls() []ToolCallRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.toolCalls) == 0 {
		return nil
	}
	out := make([]ToolCallRecord, len(s.toolCalls))
	copy(out, s.toolCalls)
	return out
}

func (s *execState) snapshotLogs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.logs) == 0 {
		return nil
	}
	out := make([]string, len(s.logs))
	copy(out, s.logs)
	return out
}

func (s *execState) getAbortErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortErr
}

func (s *execState) setAbortErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.abortErr == nil {
		s.abortErr = err
	}
}

func (s *execState) isAbortError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMaxToolCallsExceeded) ||
		errors.Is(err, ErrTimeoutExceeded) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) {
		return true
	}
	if s.rt.hooks.IsAbortError != nil {
		return s.rt.hooks.IsAbortError(err)
	}
	return false
}

func (s *execState) invokeTool(callCtx context.Context, bt *boundTool, rawArgs json.RawMessage) (ToolOutput, error) {
	if err := callCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return ToolOutput{Content: err.Error(), IsError: true}, fmt.Errorf("%w: %w", ErrTimeoutExceeded, err)
		}
		return ToolOutput{Content: err.Error(), IsError: true}, err
	}

	s.mu.Lock()
	if s.abortErr != nil {
		err := s.abortErr
		s.mu.Unlock()
		return ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if s.toolCount >= s.rt.cfg.MaxToolCalls {
		err := fmt.Errorf("%w (%d/%d)", ErrMaxToolCallsExceeded, s.toolCount, s.rt.cfg.MaxToolCalls)
		s.abortErr = err
		s.mu.Unlock()
		return ToolOutput{Content: err.Error(), IsError: true}, err
	}
	s.toolCount++
	s.mu.Unlock()

	if s.rt.hooks.BeforeToolCall != nil {
		if err := s.rt.hooks.BeforeToolCall(callCtx, bt.binding.Definition.Name, rawArgs); err != nil {
			if s.isAbortError(err) {
				s.setAbortErr(err)
			}
			return ToolOutput{Content: err.Error(), IsError: true}, err
		}
	}

	callStart := time.Now()
	out, callErr := bt.binding.Execute(callCtx, rawArgs)
	callDur := time.Since(callStart)

	isErr := callErr != nil || out.IsError
	s.mu.Lock()
	s.toolCalls = append(s.toolCalls, ToolCallRecord{
		ToolName:     bt.binding.Definition.Name,
		StarlarkName: bt.starlarkName,
		DurationMs:   callDur.Milliseconds(),
		IsError:      isErr,
	})
	s.mu.Unlock()

	if callErr != nil {
		if errors.Is(callErr, context.DeadlineExceeded) && !errors.Is(callErr, ErrTimeoutExceeded) &&
			(s.rt.hooks.IsAbortError == nil || !s.rt.hooks.IsAbortError(callErr)) {
			callErr = fmt.Errorf("%w: %w", ErrTimeoutExceeded, callErr)
		}
		if s.isAbortError(callErr) {
			s.setAbortErr(callErr)
		}
		return out, fmt.Errorf("%s: %w", bt.starlarkName, callErr)
	}
	if out.IsError {
		msg := strings.TrimSpace(out.Content)
		if msg == "" {
			msg = "tool returned an error"
		}
		return out, fmt.Errorf("%s: %s", bt.starlarkName, msg)
	}
	return out, nil
}

func (s *execState) buildPredeclared() starlark.StringDict {
	globals := starlark.StringDict{
		"result": starlark.NewBuiltin("result", s.builtinResult),
		"help":   starlark.NewBuiltin("help", s.builtinHelp),
		"call":   starlark.NewBuiltin("call", s.builtinCall),
		"batch":  starlark.NewBuiltin("batch", s.builtinBatch),
		"json":   starlarkjson.Module,
	}

	topModules := make(map[string]starlark.StringDict)
	mcpSubModules := make(map[string]starlark.StringDict)

	for _, bt := range s.rt.bound {
		callable := &boundToolValue{
			state: s,
			tool:  bt,
		}
		if bt.topModule == "mcp" && bt.subModule != "" {
			sub, ok := mcpSubModules[bt.subModule]
			if !ok {
				sub = make(starlark.StringDict)
				mcpSubModules[bt.subModule] = sub
			}
			sub[bt.attrName] = callable
			continue
		}
		mod, ok := topModules[bt.topModule]
		if !ok {
			mod = make(starlark.StringDict)
			topModules[bt.topModule] = mod
		}
		mod[bt.attrName] = callable
	}

	if len(mcpSubModules) > 0 {
		mcpMembers := make(starlark.StringDict, len(mcpSubModules))
		for srv, members := range mcpSubModules {
			mod := &starlarkstruct.Module{
				Name:    "mcp." + srv,
				Members: members,
			}
			mod.Freeze()
			mcpMembers[srv] = mod
		}
		mcpMod := &starlarkstruct.Module{
			Name:    "mcp",
			Members: mcpMembers,
		}
		mcpMod.Freeze()
		globals["mcp"] = mcpMod
	}

	for name, members := range topModules {
		mod := &starlarkstruct.Module{
			Name:    name,
			Members: members,
		}
		mod.Freeze()
		globals[name] = mod
	}

	return globals
}

func (s *execState) builtinResult(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var val starlark.Value
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &val); err != nil {
		return nil, err
	}
	encoded, err := starlarkToJSON(val)
	if err != nil {
		return nil, fmt.Errorf("result: %w", err)
	}
	if len(encoded) > s.rt.cfg.MaxOutputBytes {
		return nil, fmt.Errorf("%w (%d > %d bytes): filter or summarize the payload before calling result()",
			ErrOutputTooLarge, len(encoded), s.rt.cfg.MaxOutputBytes)
	}
	s.hasResult = true
	s.resultJSON = json.RawMessage(encoded)
	return starlark.None, nil
}

func (s *execState) builtinHelp(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var topicVal starlark.Value = starlark.String("")
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "topic?", &topicVal); err != nil {
		return nil, err
	}
	var topic string
	switch v := topicVal.(type) {
	case starlark.String:
		topic = string(v)
	case *boundToolValue:
		topic = v.tool.starlarkName
	case *starlarkstruct.Module:
		topic = v.Name
	default:
		return nil, fmt.Errorf("help: topic must be a string, module, or bound tool, got %s", topicVal.Type())
	}
	return starlark.String(s.rt.formatHelp(topic)), nil
}

func (s *execState) builtinCall(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(args) == 0 {
		return nil, errors.New("call: first positional argument must be a bound tool function")
	}
	var target *boundTool
	switch first := args[0].(type) {
	case *boundToolValue:
		target = first.tool
	case starlark.String:
		name := strings.TrimSpace(first.GoString())
		for _, bt := range s.rt.bound {
			if bt.starlarkName == name || bt.binding.Definition.Name == name {
				target = bt
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("call: unknown bound tool %q (call help() to inspect available tools)", name)
		}
	default:
		return nil, fmt.Errorf("call: first argument must be a bound tool function or tool name string (for example k8s.list), got %s", args[0].Type())
	}
	rawArgs, err := extractCallArgsJSON(target.starlarkName, args[1:], kwargs)
	if err != nil {
		return nil, err
	}
	return &callDescriptor{
		tool: target,
		args: rawArgs,
	}, nil
}

type batchGoJob struct {
	index int
	tool  *boundTool
	args  json.RawMessage
}

type batchStarlarkJob struct {
	index int
	fn    starlark.Callable
}

type batchSlot struct {
	output      ToolOutput
	err         error
	starlarkVal starlark.Value
}

func (s *execState) builtinBatch(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var callsVal starlark.Value
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &callsVal); err != nil {
		return nil, err
	}

	var items []starlark.Value
	switch seq := callsVal.(type) {
	case *starlark.List:
		items = make([]starlark.Value, seq.Len())
		for i := 0; i < seq.Len(); i++ {
			items[i] = seq.Index(i)
		}
	case starlark.Tuple:
		items = make([]starlark.Value, len(seq))
		copy(items, seq)
	default:
		return nil, fmt.Errorf("batch: expected a list or tuple of call descriptors, got %s", callsVal.Type())
	}

	if len(items) == 0 {
		return starlark.NewList(nil), nil
	}

	goJobs := make([]batchGoJob, 0, len(items))
	starlarkJobs := make([]batchStarlarkJob, 0)

	for i, item := range items {
		switch v := item.(type) {
		case *callDescriptor:
			goJobs = append(goJobs, batchGoJob{
				index: i,
				tool:  v.tool,
				args:  v.args,
			})
		case *boundToolValue:
			goJobs = append(goJobs, batchGoJob{
				index: i,
				tool:  v.tool,
				args:  json.RawMessage(`{}`),
			})
		case starlark.Tuple:
			if len(v) != 2 {
				return nil, fmt.Errorf("batch: item %d tuple must have 2 elements (fn, kwargs_dict), got %d", i, len(v))
			}
			btv, ok := v[0].(*boundToolValue)
			if !ok {
				return nil, fmt.Errorf("batch: item %d tuple[0] must be a bound tool function, got %s", i, v[0].Type())
			}
			var tupleArgs starlark.Tuple
			if v[1] != starlark.None {
				tupleArgs = starlark.Tuple{v[1]}
			}
			rawArgs, err := extractCallArgsJSON(btv.tool.starlarkName, tupleArgs, nil)
			if err != nil {
				return nil, fmt.Errorf("batch: item %d: %w", i, err)
			}
			goJobs = append(goJobs, batchGoJob{
				index: i,
				tool:  btv.tool,
				args:  rawArgs,
			})
		case starlark.Callable:
			starlarkJobs = append(starlarkJobs, batchStarlarkJob{
				index: i,
				fn:    v,
			})
		default:
			return nil, fmt.Errorf("batch: item %d must be call(fn, **kwargs), (fn, kwargs_dict), or a zero-arg callable, got %s", i, item.Type())
		}
	}

	slots := make([]batchSlot, len(items))

	// Execute all Go-host bound tool descriptors concurrently without ever
	// touching the Starlark thread from worker goroutines.
	if len(goJobs) > 0 {
		batchCtx, cancelBatch := context.WithCancel(s.ctx)
		defer cancelBatch()

		workers := s.rt.cfg.MaxBatchConcurrency
		if workers > len(goJobs) {
			workers = len(goJobs)
		}

		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					if batchCtx.Err() != nil {
						return
					}
					jobIdx := int(nextIdx.Add(1) - 1)
					if jobIdx >= len(goJobs) {
						return
					}
					job := goJobs[jobIdx]
					out, callErr := s.invokeTool(batchCtx, job.tool, job.args)
					slots[job.index] = batchSlot{
						output: out,
						err:    callErr,
					}
					if callErr != nil && s.isAbortError(callErr) {
						cancelBatch()
						return
					}
				}
			}()
		}
		wg.Wait()
	}

	if abortErr := s.getAbortErr(); abortErr != nil {
		return nil, abortErr
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}

	// Execute any pure Starlark callables sequentially on the Starlark thread.
	for _, job := range starlarkJobs {
		val, err := starlark.Call(thread, job.fn, nil, nil)
		if err != nil {
			return nil, err
		}
		slots[job.index].starlarkVal = val
	}

	outVals := make([]starlark.Value, len(items))
	for i, slot := range slots {
		if slot.err != nil {
			return nil, slot.err
		}
		if slot.starlarkVal != nil {
			outVals[i] = slot.starlarkVal
			continue
		}
		val, err := decodeToolOutput(slot.output)
		if err != nil {
			return nil, err
		}
		outVals[i] = val
	}

	return starlark.NewList(outVals), nil
}

type boundToolValue struct {
	state *execState
	tool  *boundTool
}

var _ starlark.Callable = (*boundToolValue)(nil)

func (v *boundToolValue) String() string       { return fmt.Sprintf("<tool %s>", v.tool.starlarkName) }
func (v *boundToolValue) Type() string         { return "bound_tool" }
func (v *boundToolValue) Freeze()              {}
func (v *boundToolValue) Truth() starlark.Bool { return starlark.True }
func (v *boundToolValue) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable type: %s", v.Type())
}
func (v *boundToolValue) Name() string { return v.tool.starlarkName }

func (v *boundToolValue) CallInternal(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	rawArgs, err := extractCallArgsJSON(v.tool.starlarkName, args, kwargs)
	if err != nil {
		return nil, err
	}
	out, callErr := v.state.invokeTool(v.state.ctx, v.tool, rawArgs)
	if callErr != nil {
		return nil, callErr
	}
	return decodeToolOutput(out)
}

type callDescriptor struct {
	tool *boundTool
	args json.RawMessage
}

func (d *callDescriptor) String() string       { return fmt.Sprintf("<call %s>", d.tool.starlarkName) }
func (d *callDescriptor) Type() string         { return "call_descriptor" }
func (d *callDescriptor) Freeze()              {}
func (d *callDescriptor) Truth() starlark.Bool { return starlark.True }
func (d *callDescriptor) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable type: %s", d.Type())
}
