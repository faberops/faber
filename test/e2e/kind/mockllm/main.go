// Command mockllm serves a deterministic, zero-cost OpenAI-compatible
// /v1/chat/completions endpoint for kind release E2E tests.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	defaultListenAddr       = ":8080"
	maxRequestBodyBytes     = 2 << 20
	demoManifestPath        = "kubernetes/apps/demo/deployment.yaml"
	demoValidationCommand   = "kubeconform -strict kubernetes/apps/demo/deployment.yaml"
	demoFixedDeploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo-web
  namespace: demo
  labels:
    app.kubernetes.io/name: demo-web
spec:
  replicas: 2
  selector:
    matchLabels:
      app.kubernetes.io/name: demo-web
  template:
    metadata:
      labels:
        app.kubernetes.io/name: demo-web
    spec:
      containers:
        - name: web
          image: nginx:1.27-alpine
          ports:
            - containerPort: 80
`
)

// ChatCompletionRequest captures the OpenAI-compatible request fields inspected
// by the deterministic mock router.
type ChatCompletionRequest struct {
	Model          string          `json:"model"`
	Messages       []ChatMessage   `json:"messages"`
	Tools          []ToolSpec      `json:"tools,omitempty"`
	ToolChoice     json.RawMessage `json:"tool_choice,omitempty"`
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
}

// ChatMessage mirrors one message in an OpenAI chat completion request or response.
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// ToolSpec describes one OpenAI function tool declaration.
type ToolSpec struct {
	Type     string       `json:"type"`
	Function FunctionSpec `json:"function"`
}

// FunctionSpec holds the declared tool name and JSON schema parameters.
type FunctionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolCall represents an assistant function call in OpenAI wire format.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall carries the tool name and JSON-encoded arguments string.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ResponseFormat describes OpenAI structured JSON schema response formatting.
type ResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *JSONSchemaSpec `json:"json_schema,omitempty"`
}

// JSONSchemaSpec holds the schema name and raw schema payload.
type JSONSchemaSpec struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

// ChatCompletionResponse is the OpenAI-compatible response returned by mockllm.
type ChatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []ChatCompletionChoice `json:"choices"`
	Usage   ChatCompletionUsage    `json:"usage"`
}

// ChatCompletionChoice represents one completion choice.
type ChatCompletionChoice struct {
	Index        int         `json:"index"`
	FinishReason string      `json:"finish_reason"`
	Message      ChatMessage `json:"message"`
}

// ChatCompletionUsage reports deterministic synthetic token usage.
type ChatCompletionUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// VerifierVerdict is the strict JSON structure expected by Runner.Verify.
type VerifierVerdict struct {
	Approved bool     `json:"approved"`
	Summary  string   `json:"summary"`
	Issues   []string `json:"issues"`
}

func main() {
	addr := flag.String("listen-addr", defaultListenAddr, "HTTP listen address")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(*addr, logger); err != nil {
		logger.Error("mockllm exited with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run(addr string, logger *slog.Logger) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           NewHandler(logger),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("mockllm listening", slog.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// NewHandler constructs the HTTP handler serving /healthz and /v1/chat/completions.
func NewHandler(logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"status":"ok"}`)); err != nil {
			logger.Error("write healthz response failed", slog.Any("error", err))
		}
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		handleChatCompletions(w, r, logger)
	})
	return mux
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSONError(w, logger, http.StatusBadRequest, fmt.Sprintf("read request body: %v", err))
		return
	}
	if len(body) > maxRequestBodyBytes {
		writeJSONError(w, logger, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return
	}

	var req ChatCompletionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, logger, http.StatusBadRequest, fmt.Sprintf("decode chat completion request: %v", err))
		return
	}

	resp, route, err := BuildCompletionResponse(req)
	if err != nil {
		writeJSONError(w, logger, http.StatusInternalServerError, fmt.Sprintf("build mock response: %v", err))
		return
	}

	logger.Info("mockllm handled chat completion",
		slog.String("model", resp.Model),
		slog.String("route", route),
		slog.Int("messages", len(req.Messages)),
		slog.Int("tools", len(req.Tools)),
	)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-litellm-response-cost", "0")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		logger.Error("encode chat completion response failed", slog.Any("error", err))
	}
}

func writeJSONError(w http.ResponseWriter, logger *slog.Logger, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": msg,
			"type":    "invalid_request_error",
		},
	}); err != nil {
		logger.Error("encode error response failed", slog.Any("error", err))
	}
}

// BuildCompletionResponse deterministically routes an OpenAI chat completion
// request to the matching canned E2E response and returns the response plus a
// route label for logging and tests.
func BuildCompletionResponse(req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "mock-primary"
	}

	if isVerifierRequest(req) {
		payload, err := json.Marshal(VerifierVerdict{
			Approved: true,
			Summary:  "Verified minimal replica update in kubernetes/apps/demo/deployment.yaml with passing offline kubeconform validation.",
			Issues:   []string{},
		})
		if err != nil {
			return ChatCompletionResponse{}, "", err
		}
		return contentResponse(model, "chatcmpl-mock-verifier", string(payload)), "verifier", nil
	}

	if isTier1ManifestFixRequest(req) {
		return buildTier1ManifestFixResponse(model, req)
	}

	if isScenario4K8sActionRollbackRequest(req) {
		return buildScenario4K8sActionRollbackResponse(model, req)
	}

	if isScenario4ShadowObserveRequest(req) {
		return buildScenario4ShadowObserveResponse(model, req)
	}

	if isScenario5LearningHITLRequest(req) {
		return buildScenario5LearningHITLResponse(model, req)
	}

	if isScenario5CorrelatedBurstRequest(req) {
		return buildScenario5CorrelatedBurstResponse(model, req)
	}

	if isScenario6ACLQuorumRequest(req) {
		return buildScenario6ACLQuorumResponse(model, req)
	}

	if isScenario6SpokeHITLRequest(req) {
		return buildScenario6SpokeHITLResponse(model, req)
	}

	if isCertAndSecretWatchRequest(req) {
		return buildCertAndSecretWatchResponse(model, req)
	}

	return buildDefaultTier0Response(model, req)
}

func isVerifierRequest(req ChatCompletionRequest) bool {
	if len(req.Tools) > 0 {
		return false
	}
	if req.ResponseFormat != nil && req.ResponseFormat.JSONSchema != nil {
		schemaStr := string(req.ResponseFormat.JSONSchema.Schema)
		if strings.Contains(schemaStr, `"approved"`) && strings.Contains(schemaStr, `"issues"`) {
			return true
		}
	}
	prompt := combinedPromptText(req.Messages)
	return strings.Contains(strings.ToLower(prompt), "independent gitops change verifier")
}

func isTier1ManifestFixRequest(req ChatCompletionRequest) bool {
	if hasTool(req.Tools, "sandbox_read_file") && hasTool(req.Tools, "sandbox_write_file") {
		return true
	}
	prompt := combinedPromptText(req.Messages)
	return strings.Contains(prompt, demoManifestPath) || strings.Contains(prompt, "E2E_SCENARIO_3_MANIFEST_FIX")
}

func isCertAndSecretWatchRequest(req ChatCompletionRequest) bool {
	for _, t := range req.Tools {
		if t.Function.Name == "submit_result" && strings.Contains(string(t.Function.Parameters), `"unhealthyExternalSecrets"`) {
			return true
		}
	}
	if req.ResponseFormat != nil && req.ResponseFormat.JSONSchema != nil {
		if strings.Contains(string(req.ResponseFormat.JSONSchema.Schema), `"unhealthyExternalSecrets"`) {
			return true
		}
	}
	prompt := combinedPromptText(req.Messages)
	return strings.Contains(prompt, "ExternalSecrets and cert-manager Certificates") || strings.Contains(prompt, "cert-and-secret-watch")
}

func buildTier1ManifestFixResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	completed := completedToolNames(req.Messages)
	forcedSubmit := isSubmitResultForced(req.ToolChoice)

	if !forcedSubmit && !completed["sandbox_read_file"] && hasTool(req.Tools, "sandbox_read_file") {
		args, err := json.Marshal(map[string]any{
			"path": demoManifestPath,
		})
		if err != nil {
			return ChatCompletionResponse{}, "", err
		}
		return toolCallResponse(model, "chatcmpl-mock-t1-read", "call_t1_read", "sandbox_read_file", string(args)), "tier1_read", nil
	}

	if !forcedSubmit && !completed["sandbox_write_file"] && hasTool(req.Tools, "sandbox_write_file") {
		args, err := json.Marshal(map[string]any{
			"path":    demoManifestPath,
			"content": demoFixedDeploymentYAML,
		})
		if err != nil {
			return ChatCompletionResponse{}, "", err
		}
		return toolCallResponse(model, "chatcmpl-mock-t1-write", "call_t1_write", "sandbox_write_file", string(args)), "tier1_write", nil
	}

	if !forcedSubmit && !completed["sandbox_run_cmd"] && hasTool(req.Tools, "sandbox_run_cmd") {
		args, err := json.Marshal(map[string]any{
			"command": demoValidationCommand,
		})
		if err != nil {
			return ChatCompletionResponse{}, "", err
		}
		return toolCallResponse(model, "chatcmpl-mock-t1-validate", "call_t1_validate", "sandbox_run_cmd", string(args)), "tier1_validate", nil
	}

	finalObj := map[string]any{
		"action":     "open_pr",
		"prTitle":    "fix(demo): reconcile demo-web Deployment replicas to 2",
		"summary":    "Updated kubernetes/apps/demo/deployment.yaml to set spec.replicas to 2 and validated the manifest with offline kubeconform.",
		"rootCause":  "The demo-web Deployment manifest drifted to replicas: 1 instead of the desired 2 replicas.",
		"targetPath": demoManifestPath,
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-t1-submit", "call_t1_submit", "submit_result", string(payload)), "tier1_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-t1-final", string(payload)), "tier1_final", nil
}

func buildCertAndSecretWatchResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	completed := completedToolNames(req.Messages)
	forcedSubmit := isSubmitResultForced(req.ToolChoice)

	if !forcedSubmit && !completed["k8s_list"] && hasTool(req.Tools, "k8s_list") {
		args, err := json.Marshal(map[string]any{
			"apiGroup":  "",
			"version":   "v1",
			"resource":  "events",
			"namespace": "faber",
			"limit":     20,
		})
		if err != nil {
			return ChatCompletionResponse{}, "", err
		}
		return toolCallResponse(model, "chatcmpl-mock-t0-list", "call_t0_list", "k8s_list", string(args)), "tier0_cert_secret_k8s_list", nil
	}

	finalObj := map[string]any{
		"action":                   "noop",
		"summary":                  "Completed Tier 0 read-only audit of cluster events with no unhealthy ExternalSecrets or expiring Certificates detected.",
		"unhealthyExternalSecrets": []any{},
		"expiringCertificates":     []any{},
		"recommendedAction":        "No action required.",
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-t0-submit", "call_t0_submit", "submit_result", string(payload)), "tier0_cert_secret_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-t0-final", string(payload)), "tier0_cert_secret_final", nil
}

func isScenario4K8sActionRollbackRequest(req ChatCompletionRequest) bool {
	prompt := combinedPromptText(req.Messages)
	return strings.Contains(prompt, "E2E_SCENARIO_4_K8S_ACTION_ROLLBACK")
}

func isScenario4ShadowObserveRequest(req ChatCompletionRequest) bool {
	prompt := combinedPromptText(req.Messages)
	return strings.Contains(prompt, "E2E_SCENARIO_4_SHADOW_OBSERVE")
}

func buildScenario4K8sActionRollbackResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":  "k8s_action",
		"summary": "Proposing rollout-restart on Deployment e2e-v140/e2e-error-app after db-pool-exhausted pod log signature matches.",
		"k8sAction": map[string]any{
			"operation": "rollout-restart",
			"targets": []map[string]any{
				{
					"kind":      "Deployment",
					"namespace": "e2e-v140",
					"name":      "e2e-error-app",
				},
			},
		},
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-s4-k8s-submit", "call_s4_k8s_submit", "submit_result", string(payload)), "scenario4_k8s_action_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-s4-k8s-final", string(payload)), "scenario4_k8s_action_final", nil
}

func buildScenario4ShadowObserveResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":  "k8s_action",
		"summary": "Shadow Observe plan: would execute rollout-restart on Deployment e2e-v140/e2e-healthy-app.",
		"k8sAction": map[string]any{
			"operation": "rollout-restart",
			"targets": []map[string]any{
				{
					"kind":      "Deployment",
					"namespace": "e2e-v140",
					"name":      "e2e-healthy-app",
				},
			},
		},
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-s4-obs-submit", "call_s4_obs_submit", "submit_result", string(payload)), "scenario4_shadow_observe_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-s4-obs-final", string(payload)), "scenario4_shadow_observe_final", nil
}

func isScenario5LearningHITLRequest(req ChatCompletionRequest) bool {
	return strings.Contains(combinedPromptText(req.Messages), "E2E_SCENARIO_5_LEARNING_HITL")
}

func isScenario5CorrelatedBurstRequest(req ChatCompletionRequest) bool {
	return strings.Contains(combinedPromptText(req.Messages), "E2E_SCENARIO_5_CORRELATED_BURST")
}

func buildScenario5LearningHITLResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":  "k8s_action",
		"summary": "Proposing HITL-gated rollout-restart on Deployment e2e-v140/e2e-healthy-app for active learning feedback verification.",
		"k8sAction": map[string]any{
			"operation": "rollout-restart",
			"targets": []map[string]any{
				{
					"kind":      "Deployment",
					"namespace": "e2e-v140",
					"name":      "e2e-healthy-app",
				},
			},
		},
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-s5-hitl-submit", "call_s5_hitl_submit", "submit_result", string(payload)), "scenario5_learning_hitl_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-s5-hitl-final", string(payload)), "scenario5_learning_hitl_final", nil
}

func buildScenario5CorrelatedBurstResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":    "noop",
		"rootCause": "Shared upstream database connection pool exhaustion (db-pool-exhausted) affected billing-api, checkout-api, orders-api, and payments-api simultaneously.",
		"summary":   "Correlated 4 simultaneous db-pool-exhausted CloudEvents into one shared root-cause diagnosis without restarting individual victim services.",
		"affectedWorkloads": []string{
			"e2e-v140/Deployment/billing-api",
			"e2e-v140/Deployment/checkout-api",
			"e2e-v140/Deployment/orders-api",
			"e2e-v140/Deployment/payments-api",
		},
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-s5-corr-submit", "call_s5_corr_submit", "submit_result", string(payload)), "scenario5_correlated_burst_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-s5-corr-final", string(payload)), "scenario5_correlated_burst_final", nil
}

func isScenario6ACLQuorumRequest(req ChatCompletionRequest) bool {
	return strings.Contains(combinedPromptText(req.Messages), "E2E_SCENARIO_6_ACL_QUORUM")
}

func isScenario6SpokeHITLRequest(req ChatCompletionRequest) bool {
	return strings.Contains(combinedPromptText(req.Messages), "E2E_SCENARIO_6_SPOKE_HITL")
}

func buildScenario6ACLQuorumResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":  "k8s_action",
		"summary": "Proposing HITL rollout-restart on Deployment e2e-v140/e2e-healthy-app requiring 2-of-2 distinct owner approvals.",
		"k8sAction": map[string]any{
			"operation": "rollout-restart",
			"targets": []map[string]any{
				{
					"kind":      "Deployment",
					"namespace": "e2e-v140",
					"name":      "e2e-healthy-app",
				},
			},
		},
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-s6-acl-submit", "call_s6_acl_submit", "submit_result", string(payload)), "scenario6_acl_quorum_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-s6-acl-final", string(payload)), "scenario6_acl_quorum_final", nil
}

func buildScenario6SpokeHITLResponse(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":  "k8s_action",
		"summary": "Proposing HITL rollout-restart on Deployment faber-spoke/e2e-spoke-app for remote Fleet Hub approval verification.",
		"k8sAction": map[string]any{
			"operation": "rollout-restart",
			"targets": []map[string]any{
				{
					"kind":      "Deployment",
					"namespace": "faber-spoke",
					"name":      "e2e-spoke-app",
				},
			},
		},
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-s6-spoke-submit", "call_s6_spoke_submit", "submit_result", string(payload)), "scenario6_spoke_hitl_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-s6-spoke-final", string(payload)), "scenario6_spoke_hitl_final", nil
}

func buildDefaultTier0Response(model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	finalObj := map[string]any{
		"action":            "noop",
		"summary":           "Completed Tier 0 inspection with no actionable findings.",
		"findings":          []string{},
		"recommendedAction": "No action required.",
	}
	payload, err := json.Marshal(finalObj)
	if err != nil {
		return ChatCompletionResponse{}, "", err
	}
	if hasTool(req.Tools, "submit_result") {
		return toolCallResponse(model, "chatcmpl-mock-default-submit", "call_default_submit", "submit_result", string(payload)), "tier0_default_submit", nil
	}
	return contentResponse(model, "chatcmpl-mock-default-final", string(payload)), "tier0_default_final", nil
}

func toolCallResponse(model, id, callID, toolName, argsJSON string) ChatCompletionResponse {
	return ChatCompletionResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: 1700000000,
		Model:   model,
		Choices: []ChatCompletionChoice{
			{
				Index:        0,
				FinishReason: "tool_calls",
				Message: ChatMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{
						{
							ID:   callID,
							Type: "function",
							Function: FunctionCall{
								Name:      toolName,
								Arguments: argsJSON,
							},
						},
					},
				},
			},
		},
		Usage: ChatCompletionUsage{
			PromptTokens:     64,
			CompletionTokens: 32,
			TotalTokens:      96,
		},
	}
}

func contentResponse(model, id, content string) ChatCompletionResponse {
	return ChatCompletionResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: 1700000000,
		Model:   model,
		Choices: []ChatCompletionChoice{
			{
				Index:        0,
				FinishReason: "stop",
				Message: ChatMessage{
					Role:    "assistant",
					Content: content,
				},
			},
		},
		Usage: ChatCompletionUsage{
			PromptTokens:     64,
			CompletionTokens: 32,
			TotalTokens:      96,
		},
	}
}

func hasTool(tools []ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Function.Name == name {
			return true
		}
	}
	return false
}

func completedToolNames(messages []ChatMessage) map[string]bool {
	callIDToName := make(map[string]string)
	done := make(map[string]bool)
	for _, m := range messages {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					callIDToName[tc.ID] = tc.Function.Name
				}
			}
		}
		if m.Role == "tool" {
			if m.Name != "" {
				done[m.Name] = true
			}
			if name, ok := callIDToName[m.ToolCallID]; ok && name != "" {
				done[name] = true
			}
		}
	}
	return done
}

func isSubmitResultForced(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	return obj.Function.Name == "submit_result"
}

func combinedPromptText(messages []ChatMessage) string {
	var b strings.Builder
	for _, m := range messages {
		if m.Role == "system" || m.Role == "user" {
			b.WriteString(m.Content)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
