package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// HeaderSessionID is the Streamable HTTP MCP session correlation header.
	HeaderSessionID    = "Mcp-Session-Id"
	defaultProtocolVer = "2025-03-26"
	defaultHTTPTimeout = 60 * time.Second
	maxSSEScannerBytes = 4 * 1024 * 1024
)

// ErrToolNotAllowed is returned when a caller attempts to invoke an MCP tool
// outside the server's configured AllowTools allowlist.
var ErrToolNotAllowed = errors.New("mcp: tool not in allowlist")

// Config configures a Streamable HTTP MCP client.
type Config struct {
	Name        string
	URL         string
	BearerToken string
	AllowTools  []string
	HTTPClient  *http.Client
}

// Tool describes an MCP tool returned by tools/list.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// CallResult holds the decoded output of an MCP tools/call response.
type CallResult struct {
	Content   string          `json:"content"`
	IsError   bool            `json:"isError,omitempty"`
	RawResult json.RawMessage `json:"rawResult,omitempty"`
}

// Client speaks JSON-RPC 2.0 over Streamable HTTP MCP (supporting both
// application/json and text/event-stream responses and Mcp-Session-Id).
type Client struct {
	name        string
	endpoint    string
	bearerToken string
	allowSet    map[string]struct{}
	httpClient  *http.Client

	nextID    atomic.Int64
	mu        sync.RWMutex
	sessionID string
}

// NewClient constructs a Streamable HTTP MCP client enforcing cfg.AllowTools.
func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("mcp: server URL is required")
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "mcp"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}

	var allowSet map[string]struct{}
	if len(cfg.AllowTools) > 0 {
		allowSet = make(map[string]struct{}, len(cfg.AllowTools))
		for _, t := range cfg.AllowTools {
			trimmed := strings.TrimSpace(t)
			if trimmed != "" {
				allowSet[trimmed] = struct{}{}
			}
		}
	}

	return &Client{
		name:        name,
		endpoint:    strings.TrimSpace(cfg.URL),
		bearerToken: cfg.BearerToken,
		allowSet:    allowSet,
		httpClient:  hc,
	}, nil
}

// ServerName returns the configured logical name of this MCP server.
func (c *Client) ServerName() string {
	return c.name
}

// SessionID returns the latest Mcp-Session-Id captured from the server.
func (c *Client) SessionID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionID
}

// IsAllowed reports whether toolName is permitted by this server's AllowTools allowlist.
func (c *Client) IsAllowed(toolName string) bool {
	if len(c.allowSet) == 0 {
		return true
	}
	_, ok := c.allowSet[toolName]
	return ok
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp json-rpc error %d: %s", e.Code, e.Message)
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Initialize performs the optional MCP initialize handshake to establish a
// Streamable HTTP session ID when required by the server.
func (c *Client) Initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": defaultProtocolVer,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "faber",
			"version": "0.1.0",
		},
	}
	if _, err := c.callRPC(ctx, "initialize", params); err != nil {
		return fmt.Errorf("mcp(%s): initialize: %w", c.name, err)
	}
	// Send notifications/initialized best-effort; ignore 202/204 empty responses.
	if err := c.notifyRPC(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("mcp(%s): notifications/initialized: %w", c.name, err)
	}
	return nil
}

// ListTools queries tools/list on the MCP server and filters results through
// the configured AllowTools allowlist, sorted deterministically by name.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	rawResult, err := c.callRPC(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("mcp(%s): tools/list: %w", c.name, err)
	}

	var decoded struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(rawResult, &decoded); err != nil {
		return nil, fmt.Errorf("mcp(%s): decode tools/list: %w", c.name, err)
	}

	out := make([]Tool, 0, len(decoded.Tools))
	for _, t := range decoded.Tools {
		if !c.IsAllowed(t.Name) {
			continue
		}
		if len(bytes.TrimSpace(t.InputSchema)) == 0 {
			t.InputSchema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// CallTool invokes tools/call on the MCP server after verifying toolName is
// allowed by AllowTools.
func (c *Client) CallTool(ctx context.Context, toolName string, arguments json.RawMessage) (*CallResult, error) {
	if !c.IsAllowed(toolName) {
		return nil, fmt.Errorf("%w: %s/%s", ErrToolNotAllowed, c.name, toolName)
	}

	var argsVal any = map[string]any{}
	if len(bytes.TrimSpace(arguments)) > 0 {
		if err := json.Unmarshal(arguments, &argsVal); err != nil {
			return nil, fmt.Errorf("mcp(%s): invalid arguments json for %q: %w", c.name, toolName, err)
		}
	}

	params := map[string]any{
		"name":      toolName,
		"arguments": argsVal,
	}
	rawResult, err := c.callRPC(ctx, "tools/call", params)
	if err != nil {
		return nil, fmt.Errorf("mcp(%s): tools/call %q: %w", c.name, toolName, err)
	}

	var decoded struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text,omitempty"`
			Resource *struct {
				URI  string `json:"uri,omitempty"`
				Text string `json:"text,omitempty"`
			} `json:"resource,omitempty"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rawResult, &decoded); err != nil {
		return nil, fmt.Errorf("mcp(%s): decode tools/call result: %w", c.name, err)
	}

	parts := make([]string, 0, len(decoded.Content))
	for _, item := range decoded.Content {
		switch {
		case item.Text != "":
			parts = append(parts, item.Text)
		case item.Resource != nil && item.Resource.Text != "":
			parts = append(parts, item.Resource.Text)
		}
	}
	content := strings.Join(parts, "\n")
	if content == "" && len(rawResult) > 0 {
		content = string(rawResult)
	}

	return &CallResult{
		Content:   content,
		IsError:   decoded.IsError,
		RawResult: rawResult,
	}, nil
}

func (c *Client) callRPC(ctx context.Context, method string, params any) (result json.RawMessage, err error) {
	reqID := c.nextID.Add(1)
	payload := rpcRequest{
		JSONRPC: "2.0",
		ID:      reqID,
		Method:  method,
		Params:  params,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal rpc request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if c.bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if sid := c.SessionID(); sid != "" {
		httpReq.Header.Set(HeaderSessionID, sid)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http post: %w", err)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close response body: %w", closeErr))
		}
	}()

	if sid := strings.TrimSpace(httpResp.Header.Get(HeaderSessionID)); sid != "" {
		c.setSessionID(sid)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		errBody, readErr := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		if readErr != nil {
			return nil, fmt.Errorf("http %d (read error body: %w)", httpResp.StatusCode, readErr)
		}
		return nil, fmt.Errorf("http %d: %s", httpResp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	contentType := strings.ToLower(httpResp.Header.Get("Content-Type"))
	var rpcResp *rpcResponse
	if strings.Contains(contentType, "text/event-stream") {
		rpcResp, err = readSSEResponse(httpResp.Body, reqID)
	} else {
		rpcResp, err = readJSONResponse(httpResp.Body)
	}
	if err != nil {
		return nil, err
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	return rpcResp.Result, nil
}

func (c *Client) notifyRPC(ctx context.Context, method string, params any) (err error) {
	payload := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal notification: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build notification request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if c.bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if sid := c.SessionID(); sid != "" {
		httpReq.Header.Set(HeaderSessionID, sid)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("send notification: %w", err)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close notification body: %w", closeErr))
		}
	}()
	if sid := strings.TrimSpace(httpResp.Header.Get(HeaderSessionID)); sid != "" {
		c.setSessionID(sid)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		errBody, readErr := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		if readErr != nil {
			return fmt.Errorf("http %d (read error body: %w)", httpResp.StatusCode, readErr)
		}
		return fmt.Errorf("http %d: %s", httpResp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	if _, copyErr := io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4096)); copyErr != nil {
		return fmt.Errorf("drain notification body: %w", copyErr)
	}
	return nil
}

func (c *Client) setSessionID(sid string) {
	c.mu.Lock()
	c.sessionID = sid
	c.mu.Unlock()
}

func readJSONResponse(r io.Reader) (*rpcResponse, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read json response: %w", err)
	}
	var resp rpcResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode json-rpc response: %w", err)
	}
	return &resp, nil
}

func readSSEResponse(r io.Reader, expectedID int64) (*rpcResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSEScannerBytes)

	var dataLines []string
	flushFrame := func() (*rpcResponse, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" || payload == "[DONE]" {
			return nil, false, nil
		}
		var msg rpcResponse
		if err := json.Unmarshal([]byte(payload), &msg); err != nil {
			return nil, false, fmt.Errorf("decode sse json-rpc frame: %w", err)
		}
		// Skip server notifications that carry no id or a different id.
		if matchesRPCID(msg.ID, expectedID) {
			return &msg, true, nil
		}
		return nil, false, nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			resp, matched, err := flushFrame()
			if err != nil {
				return nil, err
			}
			if matched {
				return resp, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan sse stream: %w", err)
	}
	// Flush any final frame without a trailing blank line.
	if resp, matched, err := flushFrame(); err != nil {
		return nil, err
	} else if matched {
		return resp, nil
	}
	return nil, errors.New("sse stream ended without matching json-rpc response")
}

func matchesRPCID(raw json.RawMessage, expected int64) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var numeric int64
	if err := json.Unmarshal(trimmed, &numeric); err == nil {
		return numeric == expected
	}
	var str string
	if err := json.Unmarshal(trimmed, &str); err == nil {
		return str == fmt.Sprintf("%d", expected)
	}
	return false
}
