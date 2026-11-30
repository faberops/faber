package engine

import (
	"context"

	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/runner"
)

// ErrMCPToolNotAllowed is returned when a caller invokes an MCP tool outside
// the configured AllowTools allowlist.
var ErrMCPToolNotAllowed = mcp.ErrToolNotAllowed

// MCPClient speaks JSON-RPC 2.0 over Streamable HTTP MCP with per-tool allowlists.
type MCPClient = mcp.Client

// MCPConfig configures a Streamable HTTP MCPClient.
type MCPConfig = mcp.Config

// MCPTool describes a tool returned by an MCP server's tools/list endpoint.
type MCPTool = mcp.Tool

// MCPCallResult holds the decoded output of an MCP tools/call invocation.
type MCPCallResult = mcp.CallResult

// NewMCPClient constructs a Streamable HTTP MCPClient enforcing cfg.AllowTools.
func NewMCPClient(cfg MCPConfig) (*MCPClient, error) {
	return mcp.NewClient(cfg)
}

// ToolsFromMCP initializes client when needed, discovers allowlisted tools, and
// adapts them into Runner Tools.
func ToolsFromMCP(ctx context.Context, client *MCPClient) ([]Tool, error) {
	return runner.ToolsFromMCP(ctx, client)
}

// MCPToolName builds a collision-free, provider-safe tool name for an MCP tool.
func MCPToolName(serverName, toolName string) string {
	return runner.MCPToolName(serverName, toolName)
}
