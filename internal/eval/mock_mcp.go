package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/runner"
)

type mockMCPTransport struct {
	serverName string
	spec       MockMCPServerSpec

	mu        sync.Mutex
	callCount map[string]int
}

func newMockMCPTransport(serverName string, spec MockMCPServerSpec) *mockMCPTransport {
	return &mockMCPTransport{
		serverName: serverName,
		spec:       spec,
		callCount:  make(map[string]int),
	}
}

func (t *mockMCPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		return jsonHTTPResponse(http.StatusBadRequest, `{"error":"empty body"}`, ""), nil
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, fmt.Errorf("mock mcp read body: %w", err)
	}
	if closeErr := req.Body.Close(); closeErr != nil {
		return nil, fmt.Errorf("mock mcp close request body: %w", closeErr)
	}

	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	if err := json.Unmarshal(body, &rpc); err != nil {
		return jsonHTTPResponse(http.StatusBadRequest, `{"error":"invalid json"}`, ""), nil //nolint:nilerr // HTTP 400 response encodes decode failure
	}

	sessionID := "eval-session-" + t.serverName

	switch rpc.Method {
	case "initialize":
		res := map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"serverInfo": map[string]any{
					"name":    t.serverName,
					"version": "eval-mock",
				},
			},
		}
		raw, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		return jsonHTTPResponse(http.StatusOK, string(raw), sessionID), nil

	case "notifications/initialized":
		return jsonHTTPResponse(http.StatusAccepted, "", sessionID), nil

	case "tools/list":
		names := make([]string, 0, len(t.spec.Tools))
		for name := range t.spec.Tools {
			names = append(names, name)
		}
		sort.Strings(names)

		tools := make([]mcp.Tool, 0, len(names))
		for _, name := range names {
			cfg := t.spec.Tools[name]
			inputSchema := cfg.InputSchema
			if len(bytes.TrimSpace(inputSchema)) == 0 {
				inputSchema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			desc := strings.TrimSpace(cfg.Description)
			if desc == "" {
				desc = fmt.Sprintf("Mock MCP tool %s on %s", name, t.serverName)
			}
			tools = append(tools, mcp.Tool{
				Name:        name,
				Description: desc,
				InputSchema: inputSchema,
			})
		}
		res := map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"tools": tools,
			},
		}
		raw, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		return jsonHTTPResponse(http.StatusOK, string(raw), sessionID), nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpc.Params, &params); err != nil {
			return rpcErrorHTTPResponse(rpc.ID, -32602, "invalid params", sessionID), nil //nolint:nilerr // JSON-RPC error response encodes decode failure
		}
		toolSpec, ok := t.spec.Tools[params.Name]
		if !ok {
			return rpcErrorHTTPResponse(rpc.ID, -32601, fmt.Sprintf("mock mcp tool %q not found on %s", params.Name, t.serverName), sessionID), nil
		}

		t.mu.Lock()
		idx := t.callCount[params.Name]
		t.callCount[params.Name] = idx + 1
		t.mu.Unlock()

		text := toolSpec.Response
		if len(toolSpec.Responses) > 0 {
			if idx < len(toolSpec.Responses) {
				text = toolSpec.Responses[idx]
			} else {
				text = toolSpec.Responses[len(toolSpec.Responses)-1]
			}
		}

		res := map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"isError": toolSpec.IsError,
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
			},
		}
		raw, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		return jsonHTTPResponse(http.StatusOK, string(raw), sessionID), nil

	default:
		return rpcErrorHTTPResponse(rpc.ID, -32601, fmt.Sprintf("unsupported method %q", rpc.Method), sessionID), nil
	}
}

func jsonHTTPResponse(status int, body, sessionID string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	if sessionID != "" {
		h.Set(mcp.HeaderSessionID, sessionID)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func rpcErrorHTTPResponse(id json.RawMessage, code int, msg, sessionID string) *http.Response {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
	if err != nil {
		return jsonHTTPResponse(http.StatusInternalServerError, `{"error":"marshal rpc error"}`, sessionID)
	}
	return jsonHTTPResponse(http.StatusOK, string(payload), sessionID)
}

func buildMockMCPTools(ctx context.Context, connectors []*faberv1beta1.Connector, mocks map[string]MockMCPServerSpec) ([]runner.Tool, error) {
	type srvEntry struct {
		name       string
		allowTools []string
	}
	seen := make(map[string]bool)
	var entries []srvEntry
	for _, conn := range connectors {
		if conn == nil || conn.Spec.Type != faberv1beta1.ConnectorTypeMCP {
			continue
		}
		if seen[conn.Name] {
			continue
		}
		seen[conn.Name] = true
		entries = append(entries, srvEntry{name: conn.Name, allowTools: conn.Spec.AllowedTools})
	}
	mockNames := make([]string, 0, len(mocks))
	for name := range mocks {
		if !seen[name] {
			mockNames = append(mockNames, name)
		}
	}
	sort.Strings(mockNames)
	for _, name := range mockNames {
		entries = append(entries, srvEntry{name: name})
	}
	if len(entries) == 0 {
		return nil, nil
	}
	var tools []runner.Tool
	for _, srv := range entries {
		spec := MockMCPServerSpec{}
		if mocks != nil {
			if found, ok := mocks[srv.name]; ok {
				spec = found
			}
		}
		client, err := mcp.NewClient(mcp.Config{
			Name:       srv.name,
			URL:        "http://eval-mcp.local/" + srv.name,
			AllowTools: srv.allowTools,
			HTTPClient: &http.Client{
				Transport: newMockMCPTransport(srv.name, spec),
			},
		})
		if err != nil {
			return nil, fmt.Errorf("eval: init mock mcp client %q: %w", srv.name, err)
		}
		wrapped, err := runner.ToolsFromMCP(ctx, client)
		if err != nil {
			return nil, fmt.Errorf("eval: discover mock mcp tools %q: %w", srv.name, err)
		}
		tools = append(tools, wrapped...)
	}
	return tools, nil
}
