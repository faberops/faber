package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	liteLLMCostHeader = "x-litellm-response-cost"
	maxErrorBodyBytes = 4096
)

// OpenAIClient calls OpenAI-compatible /v1/chat/completions endpoints (such as LiteLLM).
type OpenAIClient struct {
	endpoint   string
	apiKey     string
	httpClient *http.Client
	pricing    *PriceTable
}

var _ Client = (*OpenAIClient)(nil)

// NewOpenAIClient creates an OpenAI-compatible chat completions client.
func NewOpenAIClient(cfg ClientConfig) *OpenAIClient {
	base := strings.TrimRight(cfg.BaseURL, "/")
	var endpoint string
	switch {
	case strings.HasSuffix(base, "/chat/completions"):
		endpoint = base
	case strings.HasSuffix(base, "/v1"):
		endpoint = base + "/chat/completions"
	default:
		endpoint = base + "/v1/chat/completions"
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	pt := cfg.Pricing
	if pt == nil {
		pt = DefaultPriceTable()
	}

	return &OpenAIClient{
		endpoint:   endpoint,
		apiKey:     cfg.APIKey,
		httpClient: hc,
		pricing:    pt,
	}
}

type openAIRequest struct {
	Model           string                `json:"model"`
	Messages        []openAIMessage       `json:"messages"`
	Tools           []openAITool          `json:"tools,omitempty"`
	ToolChoice      any                   `json:"tool_choice,omitempty"`
	ResponseFormat  *openAIResponseFormat `json:"response_format,omitempty"`
	MaxTokens       int                   `json:"max_tokens,omitempty"`
	ReasoningEffort string                `json:"reasoning_effort,omitempty"`
	Temperature     *float64              `json:"temperature,omitempty"`
	PromptCacheKey  string                `json:"prompt_cache_key,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIResponseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *openAIJSONSchema `json:"json_schema,omitempty"`
}

type openAIJSONSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type openAIResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role             string           `json:"role"`
			Content          string           `json:"content"`
			ReasoningContent string           `json:"reasoning_content"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		ReasoningTokens     int64 `json:"reasoning_tokens"`
		PromptTokensDetails struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

// Generate executes one OpenAI-compatible chat completion turn.
func (c *OpenAIClient) Generate(ctx context.Context, req Request) (resp *Response, err error) {
	if req.Model == "" {
		return nil, errors.New("llm(openai): model is required")
	}

	sortedTools := SortTools(req.Tools)
	cacheKey := req.PromptCacheKey
	if cacheKey == "" {
		cacheKey = ComputePromptCacheKey(req.RepoStandards, req.SystemPrompt, sortedTools)
	}

	msgs := buildOpenAIMessages(req.RepoStandards, req.SystemPrompt, req.Messages)
	wireReq := openAIRequest{
		Model:          req.Model,
		Messages:       msgs,
		MaxTokens:      EffectiveMaxOutputTokens(req.Model, req.MaxOutputTokens, req.ReasoningEffort),
		Temperature:    req.Temperature,
		PromptCacheKey: cacheKey,
	}
	if req.ReasoningEffort != "" && !strings.EqualFold(req.ReasoningEffort, "none") {
		wireReq.ReasoningEffort = strings.ToLower(req.ReasoningEffort)
	}

	if len(sortedTools) > 0 {
		wireReq.Tools = make([]openAITool, 0, len(sortedTools))
		for _, t := range sortedTools {
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			wireReq.Tools = append(wireReq.Tools, openAITool{
				Type: "function",
				Function: openAIFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
		if req.ToolChoice != nil {
			wireReq.ToolChoice = buildOpenAIToolChoice(req.ToolChoice)
		}
	}

	if req.ResponseFormat != nil && len(req.ResponseFormat.Schema) > 0 {
		name := req.ResponseFormat.Name
		if name == "" {
			name = "response"
		}
		wireReq.ResponseFormat = &openAIResponseFormat{
			Type: "json_schema",
			JSONSchema: &openAIJSONSchema{
				Name:   name,
				Strict: req.ResponseFormat.Strict,
				Schema: req.ResponseFormat.Schema,
			},
		}
	}

	bodyBytes, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("llm(openai): marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("llm(openai): create http request: %w", err)
	}
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("llm(openai): do request: %w", err)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("llm(openai): close response body: %w", closeErr))
		}
	}()

	rawBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("llm(openai): read response body: %w", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, &APIError{
			Provider:   "openai",
			StatusCode: httpResp.StatusCode,
			Message:    truncateErrorMessage(rawBody),
		}
	}

	var parsed openAIResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return nil, fmt.Errorf("llm(openai): decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("llm(openai): response contained no choices")
	}

	choice := parsed.Choices[0]
	toolCalls := make([]ToolCall, 0, len(choice.Message.ToolCalls))
	for _, tc := range choice.Message.ToolCalls {
		args := json.RawMessage(tc.Function.Arguments)
		if len(bytes.TrimSpace(args)) == 0 {
			args = json.RawMessage(`{}`)
		}
		toolCalls = append(toolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}

	reasoningTokens := parsed.Usage.CompletionTokensDetails.ReasoningTokens
	if reasoningTokens == 0 {
		reasoningTokens = parsed.Usage.ReasoningTokens
	}
	usage := Usage{
		InputTokens:     parsed.Usage.PromptTokens,
		CachedTokens:    parsed.Usage.PromptTokensDetails.CachedTokens,
		OutputTokens:    parsed.Usage.CompletionTokens,
		ReasoningTokens: reasoningTokens,
	}
	modelName := parsed.Model
	if modelName == "" {
		modelName = req.Model
	}
	cost, fromHeader := c.pricing.CalculateCost(modelName, usage, httpResp.Header.Get(liteLLMCostHeader))
	usage.CostUSD = cost
	usage.CostFromHeader = fromHeader

	return &Response{
		Model:            modelName,
		Content:          choice.Message.Content,
		ReasoningContent: choice.Message.ReasoningContent,
		ToolCalls:        toolCalls,
		FinishReason:     choice.FinishReason,
		Usage:            usage,
	}, nil
}

func buildOpenAIMessages(repoStandards, systemPrompt string, history []Message) []openAIMessage {
	msgs := make([]openAIMessage, 0, len(history)+2)
	if trimmed := strings.TrimSpace(repoStandards); trimmed != "" {
		msgs = append(msgs, openAIMessage{Role: string(RoleSystem), Content: trimmed})
	}
	if trimmed := strings.TrimSpace(systemPrompt); trimmed != "" {
		msgs = append(msgs, openAIMessage{Role: string(RoleSystem), Content: trimmed})
	}
	for _, m := range history {
		om := openAIMessage{
			Role:       string(m.Role),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.ToolName,
		}
		if len(m.ToolCalls) > 0 {
			om.ToolCalls = make([]openAIToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				args := string(tc.Arguments)
				if args == "" {
					args = "{}"
				}
				om.ToolCalls = append(om.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFunctionCall{
						Name:      tc.Name,
						Arguments: args,
					},
				})
			}
		}
		msgs = append(msgs, om)
	}
	return msgs
}

func buildOpenAIToolChoice(choice *ToolChoice) any {
	switch strings.ToLower(strings.TrimSpace(choice.Mode)) {
	case "tool":
		return map[string]any{
			"type": "function",
			"function": map[string]string{
				"name": choice.Name,
			},
		}
	case "required":
		return "required"
	case "none":
		return "none"
	default:
		return "auto"
	}
}

func truncateErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) > maxErrorBodyBytes {
		return trimmed[:maxErrorBodyBytes]
	}
	return trimmed
}
