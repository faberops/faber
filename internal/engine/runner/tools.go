package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/faberops/faber/internal/engine/codemode"
	"github.com/faberops/faber/internal/engine/httptool"
	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/ocitool"
)

// ToolNameRunScript is the standard runner tool name for Starlark Code Mode.
const ToolNameRunScript = codemode.ToolNameRunScript

// CodeModeConfig configures embedded hermetic Starlark Code Mode.
type CodeModeConfig = codemode.Config

// DefaultCodeModeConfig returns the recommended enabled Code Mode configuration.
func DefaultCodeModeConfig() CodeModeConfig {
	return codemode.DefaultConfig()
}

// ToolOutput carries the raw result returned by a Tool execution.
type ToolOutput struct {
	Content     string
	ContentType string
	IsError     bool
	Metadata    map[string]any
}

// Tool is a single callable capability exposed to the ReAct loop.
type Tool interface {
	Definition() llm.ToolDefinition
	Execute(ctx context.Context, args json.RawMessage) (ToolOutput, error)
}

// FuncTool adapts a function and ToolDefinition into a Tool.
type FuncTool struct {
	Def llm.ToolDefinition
	Fn  func(ctx context.Context, args json.RawMessage) (ToolOutput, error)
}

// Definition returns the tool's schema definition.
func (f FuncTool) Definition() llm.ToolDefinition {
	return f.Def
}

// Execute invokes the underlying function.
func (f FuncTool) Execute(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	return f.Fn(ctx, args)
}

// SandboxSession is the Stage 2 hook interface for an ephemeral Tier 1 sandbox
// attached to a RemediationRun.
type SandboxSession interface {
	ClaimName() string
	Tools() []Tool
	Close(ctx context.Context) error
}

// SandboxProvider optionally provisions a SandboxSession before the ReAct loop.
type SandboxProvider interface {
	Acquire(ctx context.Context, runID string) (SandboxSession, error)
}

// MCPToolName builds a collision-free, provider-safe tool name for an MCP tool.
func MCPToolName(serverName, toolName string) string {
	return fmt.Sprintf("mcp_%s_%s", sanitizeToolSegment(serverName), sanitizeToolSegment(toolName))
}

// ToolsFromMCP discovers allowlisted tools from an MCP client and wraps them
// as runner Tools. It performs the Streamable HTTP MCP initialize handshake
// when no session ID is present yet (required by stateful FastMCP servers),
// falling back to direct tools/list for minimal stateless servers.
func ToolsFromMCP(ctx context.Context, client *mcp.Client) ([]Tool, error) {
	var initErr error
	if client.SessionID() == "" {
		initErr = client.Initialize(ctx)
	}
	listed, err := client.ListTools(ctx)
	if err != nil {
		if initErr != nil {
			return nil, fmt.Errorf("%w (after initialize error: %w)", err, initErr)
		}
		return nil, err
	}
	serverName := client.ServerName()
	out := make([]Tool, 0, len(listed))
	for _, mt := range listed {
		rawName := mt.Name
		wrappedName := MCPToolName(serverName, rawName)
		desc := mt.Description
		if desc == "" {
			desc = fmt.Sprintf("MCP tool %s on server %s", rawName, serverName)
		}
		def := llm.ToolDefinition{
			Name:        wrappedName,
			Description: desc,
			Parameters:  mt.InputSchema,
		}
		out = append(out, mcpFuncTool{
			FuncTool: FuncTool{
				Def: def,
				Fn: func(callCtx context.Context, args json.RawMessage) (ToolOutput, error) {
					res, callErr := client.CallTool(callCtx, rawName, args)
					if callErr != nil {
						return ToolOutput{Content: callErr.Error(), IsError: true}, callErr
					}
					return ToolOutput{
						Content:     res.Content,
						ContentType: "text/plain",
						IsError:     res.IsError,
					}, nil
				},
			},
			serverName: serverName,
			toolName:   rawName,
		})
	}
	return out, nil
}

// ToolsFromK8s wraps all 4 scoped read-only Kubernetes tools from a Toolkit.
func ToolsFromK8s(tk *k8stool.Toolkit) []Tool {
	if tk == nil {
		return nil
	}
	bindings := tk.Bindings()
	out := make([]Tool, 0, len(bindings))
	for _, b := range bindings {
		binding := b
		out = append(out, FuncTool{
			Def: binding.Definition,
			Fn: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
				res, err := binding.Execute(ctx, args)
				if err != nil {
					return ToolOutput{Content: err.Error(), IsError: true}, err
				}
				return ToolOutput{
					Content:     res,
					ContentType: "application/json",
				}, nil
			},
		})
	}
	return out
}

// ToolsFromOCI wraps the read-only OCI Distribution Spec v2 registry tools
// (oci_list_tags and oci_resolve_digest) from an ocitool.Toolkit.
func ToolsFromOCI(tk *ocitool.Toolkit) []Tool {
	if tk == nil {
		return nil
	}
	bindings := tk.Bindings()
	out := make([]Tool, 0, len(bindings))
	for _, b := range bindings {
		binding := b
		out = append(out, FuncTool{
			Def: binding.Definition,
			Fn: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
				res, err := binding.Execute(ctx, args)
				if err != nil {
					return ToolOutput{Content: err.Error(), IsError: true}, err
				}
				return ToolOutput{
					Content:     res,
					ContentType: "application/json",
				}, nil
			},
		})
	}
	return out
}

// ToolsFromHTTPFetch wraps the allowlisted read-only HTTP GET fetch tool
// (http_fetch) from an httptool.Toolkit.
func ToolsFromHTTPFetch(tk *httptool.Toolkit) []Tool {
	if tk == nil {
		return nil
	}
	bindings := tk.Bindings()
	out := make([]Tool, 0, len(bindings))
	for _, b := range bindings {
		binding := b
		out = append(out, FuncTool{
			Def: binding.Definition,
			Fn: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
				res, err := binding.Execute(ctx, args)
				if err != nil {
					return ToolOutput{Content: err.Error(), IsError: true}, err
				}
				return ToolOutput{
					Content:     res,
					ContentType: "application/json",
				}, nil
			},
		})
	}
	return out
}

func sanitizeToolSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}

type mcpToolMetadata interface {
	MCPCoordinates() (serverName, toolName string)
}

type mcpFuncTool struct {
	FuncTool
	serverName string
	toolName   string
}

func (m mcpFuncTool) MCPCoordinates() (string, string) {
	return m.serverName, m.toolName
}

// NewRunScriptTool wraps a Starlark Code Mode Runtime as a standard runner Tool
// named "run_script".
func NewRunScriptTool(rt *codemode.Runtime) Tool {
	return FuncTool{
		Def: rt.ToolDefinition(),
		Fn: func(ctx context.Context, rawArgs json.RawMessage) (ToolOutput, error) {
			var args struct {
				Script      string `json:"script"`
				Description string `json:"description"`
			}
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				msg := fmt.Sprintf("run_script: invalid arguments: %v", err)
				return ToolOutput{Content: msg, ContentType: "text/plain", IsError: true}, fmt.Errorf("run_script: invalid arguments: %w", err)
			}

			execRes, execErr := rt.Execute(ctx, args.Script)
			if execRes == nil {
				execRes = &codemode.ExecResult{}
			}
			meta := map[string]any{
				"codeMode":        true,
				"durationMs":      execRes.Duration.Milliseconds(),
				"executionSteps":  execRes.ExecutionSteps,
				"nestedToolCalls": len(execRes.ToolCalls),
				"toolsInvoked":    execRes.ToolsInvoked(),
				"nestedCalls":     execRes.ToolCalls,
				"resultBytes":     len(execRes.ResultJSON),
			}
			if desc := strings.TrimSpace(args.Description); desc != "" {
				meta["description"] = desc
			}

			if execErr != nil {
				return ToolOutput{
					Content:     execErr.Error(),
					ContentType: "text/plain",
					IsError:     true,
					Metadata:    meta,
				}, execErr
			}
			return ToolOutput{
				Content:     string(execRes.ResultJSON),
				ContentType: "application/json",
				Metadata:    meta,
			}, nil
		},
	}
}
