package llm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
)

func mustWrite(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func mustMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", v)
	}
	return m
}

func mustString(t *testing.T, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("expected string, got %T", v)
	}
	return s
}

func TestOpenAIClientWithoutAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Error("anonymous endpoint received an Authorization header")
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"choices":[{"message":{"content":"mock result"},"finish_reason":"stop"}]}`)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer srv.Close()
	client, err := NewClient(ClientConfig{Protocol: ProtocolOpenAI, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Generate(context.Background(), Request{Model: "demo-model", Messages: []Message{{Role: RoleUser, Content: "Test"}}})
	if err != nil || resp.Content != "mock result" {
		t.Fatalf("Generate = %+v, %v", resp, err)
	}
	if _, err := NewClient(ClientConfig{Protocol: ProtocolAnthropic, BaseURL: srv.URL}); err == nil {
		t.Fatal("expected Anthropic to require an API key")
	}
}

func TestOpenAIClientPrefixCachingPricingAndTools(t *testing.T) {
	var capturedAuth string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		capturedAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-litellm-response-cost", "0.01234")
		mustWrite(t, w, `{
			"model": "deepseek-v4.1-flash",
			"choices": [{
				"finish_reason": "tool_calls",
				"message": {
					"role": "assistant",
					"content": "",
					"reasoning_content": "checking prometheus",
					"tool_calls": [{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "prom_query",
							"arguments": "{\"query\":\"up\"}"
						}
					}]
				}
			}],
			"usage": {
				"prompt_tokens": 1200,
				"completion_tokens": 350,
				"prompt_tokens_details": {"cached_tokens": 900},
				"completion_tokens_details": {"reasoning_tokens": 200}
			}
		}`)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Protocol: ProtocolOpenAI,
		BaseURL:  srv.URL,
		APIKey:   "sk-test-key",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := client.Generate(context.Background(), Request{
		Model:           "deepseek-v4.1-flash",
		RepoStandards:   "Always keep Flux manifests valid.",
		SystemPrompt:    "Inspect cluster health.",
		ReasoningEffort: "medium",
		MaxOutputTokens: 512,
		Tools: []ToolDefinition{
			{Name: "z_tool", Description: "last"},
			{Name: "a_tool", Description: "first"},
		},
		Messages: []Message{{Role: RoleUser, Content: "check alerts"}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if capturedAuth != "Bearer sk-test-key" {
		t.Errorf("auth header = %q", capturedAuth)
	}

	tools, ok := capturedBody["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %#v", capturedBody["tools"])
	}
	firstFn := mustString(t, mustMap(t, mustMap(t, tools[0])["function"])["name"])
	secondFn := mustString(t, mustMap(t, mustMap(t, tools[1])["function"])["name"])
	if firstFn != "a_tool" || secondFn != "z_tool" {
		t.Errorf("tools not sorted deterministically: %q, %q", firstFn, secondFn)
	}

	cacheKey := mustString(t, capturedBody["prompt_cache_key"])
	wantKey := ComputePromptCacheKey("Always keep Flux manifests valid.", "Inspect cluster health.", SortTools([]ToolDefinition{
		{Name: "a_tool", Description: "first"},
		{Name: "z_tool", Description: "last"},
	}))
	if cacheKey != wantKey {
		t.Errorf("prompt_cache_key = %q, want %q", cacheKey, wantKey)
	}

	maxTokens, ok := capturedBody["max_tokens"].(float64)
	if !ok || maxTokens < 4096 {
		t.Errorf("max_tokens = %v, want >= 4096 for reasoning headroom", capturedBody["max_tokens"])
	}

	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "prom_query" {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.ReasoningContent != "checking prometheus" {
		t.Errorf("reasoning content = %q", resp.ReasoningContent)
	}
	if resp.Usage.InputTokens != 1200 || resp.Usage.CachedTokens != 900 || resp.Usage.ReasoningTokens != 200 {
		t.Errorf("unexpected usage: %+v", resp.Usage)
	}
	if !resp.Usage.CostFromHeader || math.Abs(resp.Usage.CostUSD-0.01234) > 1e-9 {
		t.Errorf("cost = %v (fromHeader=%v), want 0.01234 from header", resp.Usage.CostUSD, resp.Usage.CostFromHeader)
	}
}

func TestOpenAIClientFallbackPricingAndModelFallback(t *testing.T) {
	var modelsSeen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		modelsSeen = append(modelsSeen, body.Model)

		if body.Model == "primary-model" {
			w.WriteHeader(http.StatusTooManyRequests)
			mustWrite(t, w, `{"error":"rate limited"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{
			"model": "deepseek-v4.1-flash",
			"choices": [{"finish_reason": "stop", "message": {"role": "assistant", "content": "{\"ok\":true}"}}],
			"usage": {
				"prompt_tokens": 1000000,
				"completion_tokens": 1000000,
				"prompt_tokens_details": {"cached_tokens": 500000}
			}
		}`)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Protocol: ProtocolOpenAI,
		BaseURL:  srv.URL + "/v1",
		APIKey:   "sk-test",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := client.Generate(context.Background(), Request{
		Model:         "primary-model",
		FallbackModel: "deepseek-v4.1-flash",
		Messages:      []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Generate with fallback failed: %v", err)
	}
	if !resp.UsedFallback {
		t.Error("expected UsedFallback = true")
	}
	if len(modelsSeen) != 2 || modelsSeen[0] != "primary-model" || modelsSeen[1] != "deepseek-v4.1-flash" {
		t.Errorf("modelsSeen = %v", modelsSeen)
	}
	if resp.Usage.CostFromHeader {
		t.Error("expected CostFromHeader = false")
	}
	if math.Abs(resp.Usage.CostUSD-0.69) > 1e-6 {
		t.Errorf("fallback cost = %v, want 0.69", resp.Usage.CostUSD)
	}
}

func TestOpenAIClientNoFallbackOn400(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		mustWrite(t, w, `{"error":"bad request"}`)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Protocol: ProtocolOpenAI,
		BaseURL:  srv.URL,
		APIKey:   "sk-test",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.Generate(context.Background(), Request{
		Model:         "primary",
		FallbackModel: "fallback",
		Messages:      []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err == nil {
		t.Fatal("expected error on 400")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected APIError 400, got %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 call without fallback on 400, got %d", calls)
	}
}

func TestAnthropicClientCacheBreakpointsToolsAndFallback(t *testing.T) {
	var capturedAPIKey string
	var capturedVersion string
	var capturedBody map[string]any
	attempt := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt++
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		capturedAPIKey = r.Header.Get("x-api-key")
		capturedVersion = r.Header.Get("anthropic-version")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			mustWrite(t, w, `{"error":"overloaded"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{
			"model": "claude-haiku-4-5",
			"stop_reason": "tool_use",
			"content": [
				{"type": "thinking", "thinking": "checking state"},
				{"type": "text", "text": "calling tool"},
				{"type": "tool_use", "id": "tu_1", "name": "k8s_get", "input": {"name":"nginx"}}
			],
			"usage": {
				"input_tokens": 100,
				"cache_read_input_tokens": 800,
				"cache_creation_input_tokens": 100,
				"output_tokens": 250
			}
		}`)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Protocol: ProtocolAnthropic,
		BaseURL:  srv.URL,
		APIKey:   "ant-key",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := client.Generate(context.Background(), Request{
		Model:         "claude-sonnet-4-5",
		FallbackModel: "claude-haiku-4-5",
		RepoStandards: "Repo conventions",
		SystemPrompt:  "Task prompt",
		Tools: []ToolDefinition{
			{Name: "z_tool", Description: "z"},
			{Name: "k8s_get", Description: "get"},
		},
		Messages: []Message{
			{Role: RoleUser, Content: "inspect"},
		},
	})
	if err != nil {
		t.Fatalf("Anthropic Generate: %v", err)
	}

	if capturedAPIKey != "ant-key" || capturedVersion != defaultAnthropicVersion {
		t.Errorf("headers key=%q ver=%q", capturedAPIKey, capturedVersion)
	}
	if !resp.UsedFallback {
		t.Error("expected UsedFallback = true after 503")
	}

	sysBlocks, ok := capturedBody["system"].([]any)
	if !ok || len(sysBlocks) != 2 {
		t.Fatalf("expected 2 system blocks, got %#v", capturedBody["system"])
	}
	for i, blk := range sysBlocks {
		cc := mustMap(t, mustMap(t, blk)["cache_control"])
		if cc["type"] != "ephemeral" {
			t.Errorf("system[%d] missing ephemeral cache_control: %#v", i, blk)
		}
	}

	tools, ok := capturedBody["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %#v", capturedBody["tools"])
	}
	if mustMap(t, tools[0])["name"] != "k8s_get" || mustMap(t, tools[1])["name"] != "z_tool" {
		t.Errorf("anthropic tools not sorted: %#v", tools)
	}
	lastCC := mustMap(t, mustMap(t, tools[1])["cache_control"])
	if lastCC["type"] != "ephemeral" {
		t.Errorf("last tool missing ephemeral cache_control: %#v", tools[1])
	}

	if resp.Content != "calling tool" || resp.ReasoningContent != "checking state" {
		t.Errorf("unexpected content=%q reasoning=%q", resp.Content, resp.ReasoningContent)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "tu_1" || resp.ToolCalls[0].Name != "k8s_get" {
		t.Errorf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 1000 || resp.Usage.CachedTokens != 800 || resp.Usage.OutputTokens != 250 {
		t.Errorf("unexpected usage: %+v", resp.Usage)
	}
}

func TestAnthropicStructuredResponseFormatSyntheticTool(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		tc := mustMap(t, body["tool_choice"])
		if tc["type"] != "tool" || tc["name"] != "audit_result" {
			t.Errorf("unexpected tool_choice: %#v", tc)
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{
			"model": "claude-haiku-4-5",
			"stop_reason": "tool_use",
			"content": [
				{"type": "tool_use", "id": "tu_s", "name": "audit_result", "input": {"status":"ok"}}
			],
			"usage": {"input_tokens": 50, "output_tokens": 20}
		}`)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Protocol: ProtocolAnthropic,
		BaseURL:  srv.URL,
		APIKey:   "ant-key",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	resp, err := client.Generate(context.Background(), Request{
		Model:    "claude-haiku-4-5",
		Messages: []Message{{Role: RoleUser, Content: "return status"}},
		ResponseFormat: &ResponseFormat{
			Type:   "json_schema",
			Name:   "audit_result",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}},"required":["status"]}`),
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Content != `{"status":"ok"}` || len(resp.ToolCalls) != 0 {
		t.Errorf("expected unwrapped content, got content=%q toolCalls=%+v", resp.Content, resp.ToolCalls)
	}
}
