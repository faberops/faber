package codemode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/faberops/faber/internal/engine/codemode"
	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/engine/llm"
)

func makeJSONTool(name, desc, schema string, fn func(ctx context.Context, args map[string]any) (any, error)) codemode.ToolBinding {
	return codemode.ToolBinding{
		Definition: llm.ToolDefinition{
			Name:        name,
			Description: desc,
			Parameters:  json.RawMessage(schema),
		},
		Execute: func(ctx context.Context, raw json.RawMessage) (codemode.ToolOutput, error) {
			var parsed map[string]any
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &parsed); err != nil {
					return codemode.ToolOutput{Content: err.Error(), IsError: true}, err
				}
			}
			val, err := fn(ctx, parsed)
			if err != nil {
				return codemode.ToolOutput{Content: err.Error(), IsError: true}, err
			}
			switch s := val.(type) {
			case string:
				return codemode.ToolOutput{Content: s, ContentType: "text/plain"}, nil
			default:
				b, mErr := json.Marshal(val)
				if mErr != nil {
					return codemode.ToolOutput{Content: mErr.Error(), IsError: true}, mErr
				}
				return codemode.ToolOutput{Content: string(b), ContentType: "application/json"}, nil
			}
		},
	}
}

func TestMultiToolCompositionInOneScript(t *testing.T) {
	t.Parallel()

	bindings := []codemode.ToolBinding{
		makeJSONTool(
			"k8s_list",
			"List Kubernetes resources.",
			`{"type":"object","required":["resource"],"properties":{"resource":{"type":"string"},"namespace":{"type":"string"},"continue":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				if args["resource"] != "pods" {
					return nil, fmt.Errorf("unexpected resource %v", args["resource"])
				}
				return map[string]any{
					"items": []map[string]any{
						{"name": "api-0", "namespace": "prod", "ready": true},
						{"name": "worker-1", "namespace": "prod", "ready": false, "reason": "CrashLoopBackOff"},
						{"name": "worker-2", "namespace": "prod", "ready": false, "reason": "OOMKilled"},
					},
				}, nil
			},
		),
		makeJSONTool(
			"k8s_pod_logs",
			"Fetch recent pod logs.",
			`{"type":"object","required":["namespace","name"],"properties":{"namespace":{"type":"string"},"name":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				switch args["name"] {
				case "worker-1":
					return "INFO starting\nERROR database pool exhausted\nINFO exiting", nil
				case "worker-2":
					return "INFO starting\nFATAL out of memory", nil
				default:
					return "INFO healthy", nil
				}
			},
		),
		makeJSONTool(
			"mcp_prometheus_query",
			"Run an instant PromQL query.",
			`{"type":"object","required":["expr"],"properties":{"expr":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				return map[string]any{
					"expr":  args["expr"],
					"value": 42,
				}, nil
			},
		),
		makeJSONTool(
			"oci_list_tags",
			"List OCI tags for a repository.",
			`{"type":"object","required":["repository"],"properties":{"repository":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				return map[string]any{"tags": []string{"v1.3.1", "v1.4.0"}}, nil
			},
		),
		makeJSONTool(
			"lookup_owner",
			"Lookup team owner for a service.",
			`{"type":"object","required":["service"],"properties":{"service":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				return map[string]any{"team": "platform", "service": args["service"]}, nil
			},
		),
	}

	rt := codemode.NewRuntime(codemode.DefaultConfig(), bindings, codemode.Hooks{})

	script := `
pods = k8s.list(resource="pods", namespace="prod")
failing = [p for p in pods["items"] if not p["ready"]]

findings = []
for p in failing:
    logs = k8s.logs(namespace=p["namespace"], name=p["name"])
    err_lines = [line for line in logs.splitlines() if "ERROR" in line or "FATAL" in line]
    findings.append({
        "pod": p["name"],
        "reason": p["reason"],
        "errors": err_lines,
    })

metric = mcp.prometheus.query(expr="kube_pod_container_status_restarts_total")
tags = oci.list_tags(repository="ghcr.io/faberops/faber")
owner = tools.lookup_owner(service="worker")
roundtrip = json.decode(json.encode({"ok": True}))

result({
    "failingCount": len(findings),
    "findings": findings,
    "restarts": metric["value"],
    "latestTag": tags["tags"][-1],
    "owner": owner["team"],
    "jsonOk": roundtrip["ok"],
})
`

	res, err := rt.Execute(context.Background(), script)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	var got struct {
		FailingCount int `json:"failingCount"`
		Findings     []struct {
			Pod    string   `json:"pod"`
			Reason string   `json:"reason"`
			Errors []string `json:"errors"`
		} `json:"findings"`
		Restarts  int    `json:"restarts"`
		LatestTag string `json:"latestTag"`
		Owner     string `json:"owner"`
		JSONOk    bool   `json:"jsonOk"`
	}
	if err := json.Unmarshal(res.ResultJSON, &got); err != nil {
		t.Fatalf("unmarshal ResultJSON %s: %v", string(res.ResultJSON), err)
	}
	if got.FailingCount != 2 || len(got.Findings) != 2 {
		t.Fatalf("expected 2 failing pods, got %+v", got)
	}
	if got.Findings[0].Pod != "worker-1" || len(got.Findings[0].Errors) != 1 || !strings.Contains(got.Findings[0].Errors[0], "database pool exhausted") {
		t.Fatalf("unexpected first finding: %+v", got.Findings[0])
	}
	if got.Restarts != 42 || got.LatestTag != "v1.4.0" || got.Owner != "platform" || !got.JSONOk {
		t.Fatalf("unexpected composed fields: %+v", got)
	}
	if len(res.ToolCalls) != 6 {
		t.Fatalf("expected 6 nested tool calls, got %d (%+v)", len(res.ToolCalls), res.ToolCalls)
	}
	if res.ExecutionSteps == 0 {
		t.Fatalf("expected non-zero Starlark execution steps")
	}
	wantTools := []string{"k8s_list", "k8s_pod_logs", "lookup_owner", "mcp_prometheus_query", "oci_list_tags"}
	gotTools := res.ToolsInvoked()
	if strings.Join(gotTools, ",") != strings.Join(wantTools, ",") {
		t.Fatalf("unexpected ToolsInvoked: got %v, want %v", gotTools, wantTools)
	}
}

func TestBatchConcurrentAndDeterministicOrder(t *testing.T) {
	t.Parallel()

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	bindings := []codemode.ToolBinding{
		makeJSONTool(
			"k8s_get",
			"Get one resource.",
			`{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"delayMs":{"type":"integer"}}}`,
			func(ctx context.Context, args map[string]any) (any, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)

				delayMs := 15
				if d, ok := args["delayMs"].(float64); ok {
					delayMs = int(d)
				}
				select {
				case <-time.After(time.Duration(delayMs) * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return map[string]any{"name": args["name"]}, nil
			},
		),
		makeJSONTool(
			"mcp_prometheus_query",
			"Query Prometheus.",
			`{"type":"object","properties":{"expr":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				return map[string]any{"expr": args["expr"]}, nil
			},
		),
	}

	cfg := codemode.DefaultConfig()
	cfg.MaxBatchConcurrency = 3
	rt := codemode.NewRuntime(cfg, bindings, codemode.Hooks{})

	// First items sleep longer than later items to prove deterministic ordering
	// is preserved regardless of completion order.
	script := `
out = batch([
    call(k8s.get, name="item-0", delayMs=50),
    call(k8s.get, name="item-1", delayMs=40),
    (k8s.get, {"name": "item-2", "delayMs": 30}),
    call(k8s.get, name="item-3", delayMs=20),
    call(k8s.get, name="item-4", delayMs=10),
    call(mcp.prometheus.query, expr="up"),
])
result(out)
`

	res, err := rt.Execute(context.Background(), script)
	if err != nil {
		t.Fatalf("batch Execute failed: %v", err)
	}

	var got []map[string]any
	if err := json.Unmarshal(res.ResultJSON, &got); err != nil {
		t.Fatalf("unmarshal batch result: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 results, got %d", len(got))
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("item-%d", i)
		if got[i]["name"] != want {
			t.Fatalf("result[%d] = %v, want %q", i, got[i], want)
		}
	}
	if got[5]["expr"] != "up" {
		t.Fatalf("result[5] = %v, want expr=up", got[5])
	}
	if peak := maxInFlight.Load(); peak < 2 || peak > 3 {
		t.Fatalf("expected bounded concurrency between 2 and 3, observed peak %d", peak)
	}
}

func TestProgressiveDiscoveryHelp(t *testing.T) {
	t.Parallel()

	bindings := []codemode.ToolBinding{
		makeJSONTool(
			"k8s_list",
			"List Kubernetes resources matching an optional selector.",
			`{"type":"object","required":["resource"],"properties":{"resource":{"type":"string","description":"Plural resource name."},"namespace":{"type":"string","description":"Namespace to list."},"continue":{"type":"string","description":"Pagination token."}}}`,
			func(_ context.Context, _ map[string]any) (any, error) { return map[string]any{}, nil },
		),
		{
			Definition: llm.ToolDefinition{
				Name:        "mcp_victoria-logs_search_logs",
				Description: "Search log lines in VictoriaLogs.",
				Parameters:  json.RawMessage(`{"type":"object","required":["query"],"properties":{"query":{"type":"string","description":"LogsQL query."}}}`),
			},
			MCPServer: "victoria-logs",
			MCPTool:   "search_logs",
			Execute: func(_ context.Context, _ json.RawMessage) (codemode.ToolOutput, error) {
				return codemode.ToolOutput{Content: `{}`}, nil
			},
		},
	}

	rt := codemode.NewRuntime(codemode.DefaultConfig(), bindings, codemode.Hooks{})

	script := `
result({
    "overview": help(),
    "k8s": help("k8s"),
    "mcp": help("mcp.victoria_logs"),
    "tool": help(k8s.list),
    "unknown": help("does_not_exist"),
})
`
	res, err := rt.Execute(context.Background(), script)
	if err != nil {
		t.Fatalf("help script failed: %v", err)
	}

	var got map[string]string
	if err := json.Unmarshal(res.ResultJSON, &got); err != nil {
		t.Fatalf("unmarshal help result: %v", err)
	}

	if !strings.Contains(got["overview"], "k8s.list") || !strings.Contains(got["overview"], "mcp.victoria_logs.search_logs") {
		t.Fatalf("overview missing namespaces/tools: %s", got["overview"])
	}
	if !strings.Contains(got["k8s"], "k8s.list(resource: string") || !strings.Contains(got["k8s"], "Pagination token.") || !strings.Contains(got["k8s"], `**{"continue": value}`) {
		t.Fatalf("k8s help missing signature/param details: %s", got["k8s"])
	}
	if !strings.Contains(got["mcp"], "mcp.victoria_logs.search_logs(query: string)") || !strings.Contains(got["mcp"], "LogsQL query.") {
		t.Fatalf("mcp help missing signature/param details: %s", got["mcp"])
	}
	if !strings.Contains(got["tool"], "k8s.list(resource: string") {
		t.Fatalf("tool help missing signature: %s", got["tool"])
	}
	if !strings.Contains(got["unknown"], "Unknown help topic") {
		t.Fatalf("unknown help unexpected: %s", got["unknown"])
	}
}

func TestSecurityAndBudgetEnforcement(t *testing.T) {
	t.Parallel()

	t.Run("max_steps_exceeded", func(t *testing.T) {
		t.Parallel()
		cfg := codemode.DefaultConfig()
		cfg.MaxSteps = 100
		rt := codemode.NewRuntime(cfg, nil, codemode.Hooks{})

		_, err := rt.Execute(context.Background(), `
total = 0
for i in range(10000):
    total = total + i
result(total)
`)
		if !errors.Is(err, codemode.ErrMaxStepsExceeded) {
			t.Fatalf("expected ErrMaxStepsExceeded, got %v", err)
		}
	})

	t.Run("context_timeout_cancellation", func(t *testing.T) {
		t.Parallel()
		slowTool := makeJSONTool("slow_lookup", "Slow tool.", `{"type":"object"}`, func(ctx context.Context, _ map[string]any) (any, error) {
			select {
			case <-time.After(2 * time.Second):
				return map[string]any{"ok": true}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		cfg := codemode.DefaultConfig()
		cfg.Timeout = 40 * time.Millisecond
		rt := codemode.NewRuntime(cfg, []codemode.ToolBinding{slowTool}, codemode.Hooks{})

		_, err := rt.Execute(context.Background(), `result(tools.slow_lookup())`)
		if !errors.Is(err, codemode.ErrTimeoutExceeded) {
			t.Fatalf("expected ErrTimeoutExceeded, got %v", err)
		}
	})

	t.Run("max_tool_calls_exceeded_sequential_and_batch", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		pingTool := makeJSONTool("ping", "Ping.", `{"type":"object"}`, func(_ context.Context, _ map[string]any) (any, error) {
			calls.Add(1)
			return map[string]any{"pong": true}, nil
		})
		cfg := codemode.DefaultConfig()
		cfg.MaxToolCalls = 3
		rt := codemode.NewRuntime(cfg, []codemode.ToolBinding{pingTool}, codemode.Hooks{})

		_, err := rt.Execute(context.Background(), `
for i in range(5):
    tools.ping()
result(True)
`)
		if !errors.Is(err, codemode.ErrMaxToolCallsExceeded) {
			t.Fatalf("expected ErrMaxToolCallsExceeded in loop, got %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected exactly 3 calls executed before cap, got %d", got)
		}

		calls.Store(0)
		_, err = rt.Execute(context.Background(), `
out = batch([call(tools.ping), call(tools.ping), call(tools.ping), call(tools.ping), call(tools.ping)])
result(out)
`)
		if !errors.Is(err, codemode.ErrMaxToolCallsExceeded) {
			t.Fatalf("expected ErrMaxToolCallsExceeded in batch, got %v", err)
		}
		if got := calls.Load(); got > 3 {
			t.Fatalf("expected at most 3 calls executed in batch before cap, got %d", got)
		}
	})

	t.Run("max_output_bytes_exceeded", func(t *testing.T) {
		t.Parallel()
		cfg := codemode.DefaultConfig()
		cfg.MaxOutputBytes = 128
		rt := codemode.NewRuntime(cfg, nil, codemode.Hooks{})

		_, err := rt.Execute(context.Background(), `result({"blob": "a" * 500})`)
		if !errors.Is(err, codemode.ErrOutputTooLarge) {
			t.Fatalf("expected ErrOutputTooLarge, got %v", err)
		}
	})

	t.Run("k8stool_secret_and_scope_error_propagation", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatalf("add corev1: %v", err)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "app"},
		}
		dyn := dynamicfake.NewSimpleDynamicClient(scheme, pod)
		tk, err := k8stool.NewToolkit(k8stool.Config{
			DynamicClient: dyn,
			Scopes: []k8stool.Scope{
				{
					APIGroups:  []string{""},
					Resources:  []string{"pods"},
					Namespaces: []string{"app"},
					Verbs:      []k8stool.ReadVerb{k8stool.ReadVerbGet, k8stool.ReadVerbList},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewToolkit: %v", err)
		}

		k8sBindings := tk.Bindings()
		cmBindings := make([]codemode.ToolBinding, 0, len(k8sBindings))
		for _, kb := range k8sBindings {
			b := kb
			cmBindings = append(cmBindings, codemode.ToolBinding{
				Definition: b.Definition,
				Execute: func(ctx context.Context, args json.RawMessage) (codemode.ToolOutput, error) {
					s, err := b.Execute(ctx, args)
					if err != nil {
						return codemode.ToolOutput{Content: err.Error(), IsError: true}, err
					}
					return codemode.ToolOutput{Content: s, ContentType: "application/json"}, nil
				},
			})
		}

		rt := codemode.NewRuntime(codemode.DefaultConfig(), cmBindings, codemode.Hooks{})

		// Reading Secrets must propagate k8stool.ErrSecretAccessDenied.
		_, err = rt.Execute(context.Background(), `result(k8s.get(resource="secrets", namespace="app", name="db-pass"))`)
		if !errors.Is(err, k8stool.ErrSecretAccessDenied) {
			t.Fatalf("expected ErrSecretAccessDenied, got %v", err)
		}

		// Reading an out-of-scope namespace must propagate k8stool.ErrScopeDenied.
		_, err = rt.Execute(context.Background(), `result(k8s.list(resource="pods", namespace="kube-system"))`)
		if !errors.Is(err, k8stool.ErrScopeDenied) {
			t.Fatalf("expected ErrScopeDenied, got %v", err)
		}

		// In-scope read succeeds.
		res, err := rt.Execute(context.Background(), `
pods = k8s.list(resource="pods", namespace="app")
result({"count": len(pods["items"]), "first": pods["items"][0]["name"]})
`)
		if err != nil {
			t.Fatalf("expected in-scope k8s.list to succeed, got %v", err)
		}
		if !strings.Contains(string(res.ResultJSON), `"first":"web-0"`) {
			t.Fatalf("unexpected k8s.list result: %s", string(res.ResultJSON))
		}
	})

	t.Run("mutating_and_sandbox_tools_excluded", func(t *testing.T) {
		t.Parallel()
		noop := func(_ context.Context, _ map[string]any) (any, error) { return map[string]any{"ok": true}, nil }
		bindings := []codemode.ToolBinding{
			makeJSONTool("k8s_list", "List resources.", `{"type":"object"}`, noop),
			makeJSONTool("sandbox_write_file", "Write file.", `{"type":"object"}`, noop),
			makeJSONTool("sandbox_delete_file", "Delete file.", `{"type":"object"}`, noop),
			makeJSONTool("sandbox_run_cmd", "Run command.", `{"type":"object"}`, noop),
			makeJSONTool("sandbox_read_file", "Read file.", `{"type":"object"}`, noop),
			makeJSONTool("sandbox_list_files", "List files.", `{"type":"object"}`, noop),
			makeJSONTool("submit_result", "Submit output.", `{"type":"object"}`, noop),
			makeJSONTool("custom_secret_tool", "Denied custom tool.", `{"type":"object"}`, noop),
		}

		cfg := codemode.DefaultConfig()
		cfg.DeniedTools = []string{"custom_secret_tool"}
		rt := codemode.NewRuntime(cfg, bindings, codemode.Hooks{})

		if rt.WrappedCount() != 1 || !rt.IsWrapped("k8s_list") {
			t.Fatalf("expected only k8s_list wrapped, got %v", rt.WrappedToolNames())
		}
		for _, forbidden := range []string{
			"sandbox_write_file",
			"sandbox_delete_file",
			"sandbox_run_cmd",
			"sandbox_read_file",
			"sandbox_list_files",
			"submit_result",
			"custom_secret_tool",
		} {
			if rt.IsWrapped(forbidden) {
				t.Fatalf("expected %q to be excluded from Starlark runtime", forbidden)
			}
		}

		// Even if a caller puts sandbox_write_file in AllowedTools, hard-denied
		// mutating tools remain excluded.
		cfgAllow := codemode.DefaultConfig()
		cfgAllow.AllowedTools = []string{"k8s_list", "sandbox_write_file", "sandbox_run_cmd", "submit_result"}
		rtAllow := codemode.NewRuntime(cfgAllow, bindings, codemode.Hooks{})
		if rtAllow.WrappedCount() != 1 || !rtAllow.IsWrapped("k8s_list") {
			t.Fatalf("hard-denied tools must never be allowed via AllowedTools, got %v", rtAllow.WrappedToolNames())
		}
	})

	t.Run("hermetic_restrictions_and_invalid_results", func(t *testing.T) {
		t.Parallel()
		rt := codemode.NewRuntime(codemode.DefaultConfig(), nil, codemode.Hooks{})

		if _, err := rt.Execute(context.Background(), `load("evil.star", "x")`); !errors.Is(err, codemode.ErrLoadDisabled) {
			t.Fatalf("expected ErrLoadDisabled for load(), got %v", err)
		}
		for name, script := range map[string]string{
			"open_unavailable":     `result(open("/etc/passwd"))`,
			"os_unavailable":       `result(os.getenv("HOME"))`,
			"import_forbidden":     `import os`,
			"while_forbidden":      `while True: pass`,
			"recursion_forbidden":  `def f(): return f()` + "\n" + `result(f())`,
			"non_json_result":      `result(set([1, 2]))`,
			"circular_list_result": "a = []\na.append(a)\nresult(a)",
			"non_string_dict_key":  `result({1: "a"})`,
		} {
			if _, err := rt.Execute(context.Background(), script); err == nil {
				t.Fatalf("case %s: expected error, got nil", name)
			}
		}
		if _, err := rt.Execute(context.Background(), `x = 1 + 2`); !errors.Is(err, codemode.ErrMissingResult) {
			t.Fatalf("expected ErrMissingResult when result() not called, got %v", err)
		}
	})
}

func TestPaginationDictAndReservedKeywordArgs(t *testing.T) {
	t.Parallel()

	bindings := []codemode.ToolBinding{
		makeJSONTool(
			"k8s_list",
			"List Kubernetes resources.",
			`{"type":"object","required":["resource"],"properties":{"resource":{"type":"string"},"continue":{"type":"string"}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				if args["continue"] == "page-2" {
					return map[string]any{"items": []string{"pod-b"}, "hasMore": false}, nil
				}
				return map[string]any{"items": []string{"pod-a"}, "hasMore": true, "continue": "page-2"}, nil
			},
		),
	}

	rt := codemode.NewRuntime(codemode.DefaultConfig(), bindings, codemode.Hooks{})
	res, err := rt.Execute(context.Background(), `
p1 = k8s.list(resource="pods")
p2 = k8s.list({"resource": "pods", "continue": p1["continue"]})
result(p1["items"] + p2["items"])
`)
	if err != nil {
		t.Fatalf("pagination script failed: %v", err)
	}
	if string(res.ResultJSON) != `["pod-a","pod-b"]` {
		t.Fatalf("unexpected pagination result: %s", string(res.ResultJSON))
	}
}

func TestHTTPAndOCINamespaceMappingAndHelp(t *testing.T) {
	t.Parallel()

	bindings := []codemode.ToolBinding{
		makeJSONTool(
			"http_fetch",
			"Perform an allowlisted HTTP GET fetch.",
			`{"type":"object","required":["url"],"properties":{"url":{"type":"string","description":"Target HTTPS URL."},"accept":{"type":"string","description":"Optional Accept header."}}}`,
			func(_ context.Context, args map[string]any) (any, error) {
				return map[string]any{"statusCode": 200, "body": args["url"], "etag": `"e1"`, "truncated": false}, nil
			},
		),
		makeJSONTool(
			"oci_list_tags",
			"List OCI repository tags.",
			`{"type":"object","required":["repository"],"properties":{"repository":{"type":"string","description":"Full OCI repository."}}}`,
			func(_ context.Context, _ map[string]any) (any, error) {
				return map[string]any{"tags": []string{"v1.4.0"}}, nil
			},
		),
		makeJSONTool(
			"oci_resolve_digest",
			"Resolve an OCI image reference to its content digest.",
			`{"type":"object","required":["reference"],"properties":{"reference":{"type":"string","description":"Full OCI image reference."}}}`,
			func(_ context.Context, _ map[string]any) (any, error) {
				return map[string]any{"digest": "sha256:abc123"}, nil
			},
		),
		// Mutating HTTP tools must remain hard-denied in read-only Code Mode.
		makeJSONTool("http_post", "Mutating HTTP POST.", `{"type":"object"}`, func(_ context.Context, _ map[string]any) (any, error) {
			return map[string]any{"ok": true}, nil
		}),
		makeJSONTool("http_delete", "Mutating HTTP DELETE.", `{"type":"object"}`, func(_ context.Context, _ map[string]any) (any, error) {
			return map[string]any{"ok": true}, nil
		}),
	}

	rt := codemode.NewRuntime(codemode.DefaultConfig(), bindings, codemode.Hooks{})
	if rt.IsWrapped("http_post") || rt.IsWrapped("http_delete") {
		t.Fatalf("mutating HTTP tools must never be wrapped in Code Mode: %v", rt.WrappedToolNames())
	}
	if !rt.IsWrapped("http_fetch") || !rt.IsWrapped("oci_list_tags") || !rt.IsWrapped("oci_resolve_digest") {
		t.Fatalf("expected http_fetch and oci tools wrapped, got %v", rt.WrappedToolNames())
	}

	def := rt.ToolDefinition()
	if !strings.Contains(def.Description, "- http: http.fetch") ||
		!strings.Contains(def.Description, "- oci: oci.list_tags, oci.resolve_digest") {
		t.Fatalf("ToolDefinition missing http/oci namespace summaries: %s", def.Description)
	}

	res, err := rt.Execute(context.Background(), `
f, tags, dig = batch([
    call(http.fetch, url="https://api.github.com/repos/faberops/faber/releases/latest", accept="application/vnd.github+json"),
    call(oci.list_tags, repository="ghcr.io/faberops/faber"),
    call(oci.resolve_digest, reference="ghcr.io/faberops/faber:v1.4.0"),
])
result({
    "fetchStatus": f["statusCode"],
    "tags": tags["tags"],
    "digest": dig["digest"],
    "overview": help(),
    "httpHelp": help("http"),
    "httpToolHelp": help(http.fetch),
    "ociHelp": help("oci"),
    "ociToolHelp": help(oci.resolve_digest),
})
`)
	if err != nil {
		t.Fatalf("http/oci script failed: %v", err)
	}

	var got struct {
		Digest       string `json:"digest"`
		Overview     string `json:"overview"`
		HTTPHelp     string `json:"httpHelp"`
		HTTPToolHelp string `json:"httpToolHelp"`
		OCIHelp      string `json:"ociHelp"`
		OCIToolHelp  string `json:"ociToolHelp"`
	}
	if err := json.Unmarshal(res.ResultJSON, &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if got.Digest != "sha256:abc123" {
		t.Fatalf("unexpected digest: %q", got.Digest)
	}
	if !strings.Contains(got.Overview, "http.fetch") || !strings.Contains(got.Overview, "oci.list_tags") || !strings.Contains(got.Overview, "oci.resolve_digest") {
		t.Fatalf("help overview missing http/oci tools: %s", got.Overview)
	}
	if !strings.Contains(got.HTTPHelp, "http.fetch(url: string") || !strings.Contains(got.HTTPHelp, "Target HTTPS URL.") {
		t.Fatalf("help(\"http\") unexpected: %s", got.HTTPHelp)
	}
	if !strings.Contains(got.HTTPToolHelp, "http.fetch(url: string") {
		t.Fatalf("help(http.fetch) unexpected: %s", got.HTTPToolHelp)
	}
	if !strings.Contains(got.OCIHelp, "oci.list_tags") || !strings.Contains(got.OCIHelp, "oci.resolve_digest") {
		t.Fatalf("help(\"oci\") unexpected: %s", got.OCIHelp)
	}
	if !strings.Contains(got.OCIToolHelp, "oci.resolve_digest(reference: string)") {
		t.Fatalf("help(oci.resolve_digest) unexpected: %s", got.OCIToolHelp)
	}
}
