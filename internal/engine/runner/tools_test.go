package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/faberops/faber/internal/engine/mcp"
)

func TestToolsFromMCPInitializesStatefulSession(t *testing.T) {
	var (
		mu          sync.Mutex
		initialized bool
		notified    bool
		methods     []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode rpc: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		methods = append(methods, req.Method)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			mu.Lock()
			initialized = true
			mu.Unlock()
			w.Header().Set(mcp.HeaderSessionID, "fastmcp-sess-99")
			if _, err := fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`, req.ID); err != nil {
				t.Errorf("write initialize: %v", err)
			}
		case "notifications/initialized":
			if r.Header.Get(mcp.HeaderSessionID) != "fastmcp-sess-99" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			notified = true
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get(mcp.HeaderSessionID) != "fastmcp-sess-99" {
				http.Error(w, "Missing session ID", http.StatusBadRequest)
				return
			}
			if _, err := fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"execute_query","description":"Run PromQL"}]}}`, req.ID); err != nil {
				t.Errorf("write tools/list: %v", err)
			}
		case "tools/call":
			if r.Header.Get(mcp.HeaderSessionID) != "fastmcp-sess-99" {
				http.Error(w, "Missing session ID", http.StatusBadRequest)
				return
			}
			if _, err := fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"ok"}]}}`, req.ID); err != nil {
				t.Errorf("write tools/call: %v", err)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client, err := mcp.NewClient(mcp.Config{
		Name:       "prometheus",
		URL:        srv.URL,
		AllowTools: []string{"execute_query"},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	tools, err := ToolsFromMCP(context.Background(), client)
	if err != nil {
		t.Fatalf("ToolsFromMCP failed against stateful MCP server: %v", err)
	}
	if len(tools) != 1 || tools[0].Definition().Name != "mcp_prometheus_execute_query" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	out, err := tools[0].Execute(context.Background(), json.RawMessage(`{"query":"up"}`))
	if err != nil || out.IsError || out.Content != "ok" {
		t.Fatalf("Execute failed: out=%+v err=%v", out, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !initialized || !notified {
		t.Fatalf("expected initialize + notifications/initialized before tools/list; methods=%v", methods)
	}
}
