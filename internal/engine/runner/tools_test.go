package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/faberops/faber/internal/engine/httptool"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/ocitool"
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

func TestToolsFromOCIAndHTTPFetch(t *testing.T) {
	t.Parallel()

	if got := ToolsFromOCI(nil); got != nil {
		t.Fatalf("ToolsFromOCI(nil) expected nil, got %v", got)
	}
	if got := ToolsFromHTTPFetch(nil); got != nil {
		t.Fatalf("ToolsFromHTTPFetch(nil) expected nil, got %v", got)
	}

	ociSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/faberops/demo/tags/list":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"name":"faberops/demo","tags":["v1.3.1","v1.4.0"]}`)); err != nil {
				t.Errorf("write tags: %v", err)
			}
		case "/v2/faberops/demo/manifests/v1.4.0":
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", "sha256:1111111111111111111111111111111111111111111111111111111111111111")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			if _, err := w.Write([]byte(`{"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)); err != nil {
				t.Errorf("write manifest: %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ociSrv.Close()

	ociURL, err := url.Parse(ociSrv.URL)
	if err != nil {
		t.Fatalf("parse oci url: %v", err)
	}
	ociTk, err := ocitool.NewToolkit(ocitool.Config{
		AllowedRegistries:              []string{ociURL.Host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("ocitool.NewToolkit: %v", err)
	}

	ociTools := ToolsFromOCI(ociTk)
	if len(ociTools) != 2 {
		t.Fatalf("expected 2 OCI tools, got %d", len(ociTools))
	}
	ociByName := make(map[string]Tool, len(ociTools))
	for _, tl := range ociTools {
		ociByName[tl.Definition().Name] = tl
	}

	tagsOut, err := ociByName[ocitool.ToolNameListTags].Execute(
		context.Background(),
		json.RawMessage(fmt.Sprintf(`{"repository":"%s/faberops/demo","semverOnly":true}`, ociURL.Host)),
	)
	if err != nil || tagsOut.IsError || tagsOut.ContentType != "application/json" || !strings.Contains(tagsOut.Content, `"v1.4.0"`) {
		t.Fatalf("oci_list_tags unexpected result: out=%+v err=%v", tagsOut, err)
	}

	digOut, err := ociByName[ocitool.ToolNameResolveDigest].Execute(
		context.Background(),
		json.RawMessage(fmt.Sprintf(`{"reference":"%s/faberops/demo:v1.4.0"}`, ociURL.Host)),
	)
	if err != nil || digOut.IsError || !strings.Contains(digOut.Content, "sha256:1111111111111111111111111111111111111111111111111111111111111111") {
		t.Fatalf("oci_resolve_digest unexpected result: out=%+v err=%v", digOut, err)
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"rel-1"`)
		if _, err := w.Write([]byte(`{"tag_name":"v1.4.0"}`)); err != nil {
			t.Errorf("write http response: %v", err)
		}
	}))
	defer httpSrv.Close()

	httpURL, err := url.Parse(httpSrv.URL)
	if err != nil {
		t.Fatalf("parse http url: %v", err)
	}
	httpTk, err := httptool.NewToolkit(httptool.Config{
		AllowedHosts:                   []string{httpURL.Host},
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("httptool.NewToolkit: %v", err)
	}

	httpTools := ToolsFromHTTPFetch(httpTk)
	if len(httpTools) != 1 || httpTools[0].Definition().Name != httptool.ToolNameFetch {
		t.Fatalf("unexpected HTTP tools: %+v", httpTools)
	}

	fetchOut, err := httpTools[0].Execute(
		context.Background(),
		json.RawMessage(fmt.Sprintf(`{"url":"%s/releases/latest"}`, httpSrv.URL)),
	)
	if err != nil || fetchOut.IsError || fetchOut.ContentType != "application/json" || !strings.Contains(fetchOut.Content, `"statusCode":200`) {
		t.Fatalf("http_fetch unexpected result: out=%+v err=%v", fetchOut, err)
	}

	// Disallowed host surfaces as IsError=true + non-nil error.
	deniedOut, deniedErr := httpTools[0].Execute(
		context.Background(),
		json.RawMessage(`{"url":"https://unlisted.example.com/bad"}`),
	)
	if deniedErr == nil || !deniedOut.IsError {
		t.Fatalf("expected denied http_fetch error, got out=%+v err=%v", deniedOut, deniedErr)
	}
}
