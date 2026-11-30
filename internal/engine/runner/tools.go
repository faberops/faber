package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/mcp"
)

// ToolOutput carries the raw result returned by a Tool execution.
type ToolOutput struct {
	Content     string
	ContentType string
	IsError     bool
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
		out = append(out, FuncTool{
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
