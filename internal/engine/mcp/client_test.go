package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func mustFprintf(t *testing.T, w http.ResponseWriter, format string, args ...any) {
	t.Helper()
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func TestMCPClientJSONSessionAuthAndAllowlist(t *testing.T) {
	var (
		mu              sync.Mutex
		seenSessions    []string
		seenAuthHeaders []string
		calledTools     []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenSessions = append(seenSessions, r.Header.Get(HeaderSessionID))
		seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("Authorization"))
		mu.Unlock()

		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode rpc: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(HeaderSessionID, "sess-abc-123")

		switch req.Method {
		case "initialize":
			mustFprintf(t, w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			mustFprintf(t, w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[
				{"name":"prom_delete","description":"dangerous"},
				{"name":"prom_query","description":"query metrics","inputSchema":{"type":"object","properties":{"query":{"type":"string"}}}},
				{"name":"prom_alerts","description":"list alerts"}
			]}}`, req.ID)
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				t.Errorf("unmarshal tools/call params: %v", err)
			}
			mu.Lock()
			calledTools = append(calledTools, p.Name)
			mu.Unlock()
			mustFprintf(t, w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"up=1"}]}}`, req.ID)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Name:        "prometheus",
		URL:         srv.URL,
		BearerToken: "mcp-secret",
		AllowTools:  []string{"prom_query", "prom_alerts"},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if client.SessionID() != "sess-abc-123" {
		t.Fatalf("SessionID = %q, want sess-abc-123", client.SessionID())
	}

	tools, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 2 || tools[0].Name != "prom_alerts" || tools[1].Name != "prom_query" {
		t.Fatalf("expected filtered sorted allowlist tools, got %+v", tools)
	}

	res, err := client.CallTool(context.Background(), "prom_query", json.RawMessage(`{"query":"up"}`))
	if err != nil {
		t.Fatalf("CallTool allowed failed: %v", err)
	}
	if res.Content != "up=1" || res.IsError {
		t.Fatalf("unexpected call result: %+v", res)
	}

	_, err = client.CallTool(context.Background(), "prom_delete", json.RawMessage(`{}`))
	if !errors.Is(err, ErrToolNotAllowed) {
		t.Fatalf("expected ErrToolNotAllowed, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calledTools) != 1 || calledTools[0] != "prom_query" {
		t.Errorf("server saw disallowed tool call: %v", calledTools)
	}
	if len(seenSessions) < 4 || seenSessions[0] != "" || seenSessions[1] != "sess-abc-123" || seenSessions[2] != "sess-abc-123" || seenSessions[3] != "sess-abc-123" {
		t.Errorf("unexpected session progression: %v", seenSessions)
	}
	for i, auth := range seenAuthHeaders {
		if auth != "Bearer mcp-secret" {
			t.Errorf("request %d auth header = %q", i, auth)
		}
	}
}

func TestMCPClientSSEResponseAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode rpc: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(HeaderSessionID, "sse-sess-9")
		w.WriteHeader(http.StatusOK)

		if req.Method == "tools/call" && strings.Contains(string(req.Params), "fail_rpc") {
			mustFprintf(t, w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"error\":{\"code\":-32000,\"message\":\"backend down\"}}\n\n", req.ID)
			return
		}
		mustFprintf(t, w, ": heartbeat\n\n")
		mustFprintf(t, w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":50}}\n\n")
		mustFprintf(t, w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"line1\"},{\"type\":\"resource\",\"resource\":{\"text\":\"line2\"}}]}}\n\n", req.ID)
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Name:       "logs",
		URL:        srv.URL,
		AllowTools: []string{"log_search", "fail_rpc"},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.CallTool(context.Background(), "log_search", json.RawMessage(`{"q":"error"}`))
	if err != nil {
		t.Fatalf("CallTool SSE failed: %v", err)
	}
	if res.Content != "line1\nline2" {
		t.Errorf("content = %q, want line1\\nline2", res.Content)
	}
	if client.SessionID() != "sse-sess-9" {
		t.Errorf("SessionID = %q, want sse-sess-9", client.SessionID())
	}

	_, err = client.CallTool(context.Background(), "fail_rpc", json.RawMessage(`{}`))
	if err == nil || !strings.Contains(err.Error(), "backend down") {
		t.Fatalf("expected json-rpc error, got %v", err)
	}
}
