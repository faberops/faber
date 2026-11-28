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

const defaultAnthropicVersion = "2023-06-01"

// AnthropicClient calls Anthropic-compatible /v1/messages endpoints with
// ephemeral prompt caching breakpoints.
type AnthropicClient struct {
	endpoint         string
	apiKey           string
	anthropicVersion string
	httpClient       *http.Client
	pricing          *PriceTable
}

var _ Client = (*AnthropicClient)(nil)

// NewAnthropicClient creates an Anthropic Messages API client.
func NewAnthropicClient(cfg ClientConfig) *AnthropicClient {
	base := strings.TrimRight(cfg.BaseURL, "/")
	var endpoint string
	switch {
	case strings.HasSuffix(base, "/messages"):
		endpoint = base
	case strings.HasSuffix(base, "/v1"):
		endpoint = base + "/messages"
	default:
		endpoint = base + "/v1/messages"
	}

	ver := cfg.AnthropicVersion
	if ver == "" {
		ver = defaultAnthropicVersion
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	pt := cfg.Pricing
	if pt == nil {
		pt = DefaultPriceTable()
	}

	return &AnthropicClient{
		endpoint:         endpoint,
		apiKey:           cfg.APIKey,
		anthropicVersion: ver,
		httpClient:       hc,
		pricing:          pt,
	}
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  json.RawMessage        `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

type anthropicContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicRequest struct {
	Model       string                 `json:"model"`
	MaxTokens   int                    `json:"max_tokens"`
	System      []anthropicSystemBlock `json:"system,omitempty"`
	Messages    []anthropicMessage     `json:"messages"`
	Tools       []anthropicTool        `json:"tools,omitempty"`
	ToolChoice  *anthropicToolChoice   `json:"tool_choice,omitempty"`
	Thinking    *anthropicThinking     `json:"thinking,omitempty"`
	Temperature *float64               `json:"temperature,omitempty"`
}

type anthropicResponse struct {
	Model      string                  `json:"model"`
	StopReason string                  `json:"stop_reason"`
	Content    []anthropicContentBlock `json:"content"`
	Usage      struct {
		InputTokens              int64 `json:"input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
	} `json:"usage"`
}

// Generate executes one Anthropic Messages API turn with deterministic prefix
// caching breakpoints on [repoStandards, systemPrompt, sortedTools].
func (c *AnthropicClient) Generate(ctx context.Context, req Request) (resp *Response, err error) {
	if req.Model == "" {
		return nil, errors.New("llm(anthropic): model is required")
	}

	ephemeral := &anthropicCacheControl{Type: "ephemeral"}
	var systemBlocks []anthropicSystemBlock
	if trimmed := strings.TrimSpace(req.RepoStandards); trimmed != "" {
		systemBlocks = append(systemBlocks, anthropicSystemBlock{
			Type:         "text",
			Text:         trimmed,
			CacheControl: ephemeral,
		})
	}
	if trimmed := strings.TrimSpace(req.SystemPrompt); trimmed != "" {
		systemBlocks = append(systemBlocks, anthropicSystemBlock{
			Type:         "text",
			Text:         trimmed,
			CacheControl: ephemeral,
		})
	}

	sortedTools := SortTools(req.Tools)
	syntheticStructuredTool := ""
	if req.ResponseFormat != nil && len(req.ResponseFormat.Schema) > 0 && len(sortedTools) == 0 {
		name := req.ResponseFormat.Name
		if name == "" {
			name = "structured_output"
		}
		syntheticStructuredTool = name
		sortedTools = []ToolDefinition{{
			Name:        name,
			Description: "Return the final structured JSON response matching the schema.",
			Parameters:  req.ResponseFormat.Schema,
		}}
	}

	var wireTools []anthropicTool
	if len(sortedTools) > 0 {
		wireTools = make([]anthropicTool, 0, len(sortedTools))
		for i, t := range sortedTools {
			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			at := anthropicTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: schema,
			}
			if i == len(sortedTools)-1 {
				at.CacheControl = ephemeral
			}
			wireTools = append(wireTools, at)
		}
	}

	var toolChoice *anthropicToolChoice
	if syntheticStructuredTool != "" {
		toolChoice = &anthropicToolChoice{Type: "tool", Name: syntheticStructuredTool}
	} else if req.ToolChoice != nil && len(wireTools) > 0 {
		toolChoice = buildAnthropicToolChoice(req.ToolChoice)
	}

	maxTokens := EffectiveMaxOutputTokens(req.Model, req.MaxOutputTokens, req.ReasoningEffort)
	var thinking *anthropicThinking
	// Anthropic disallows forced tool_choice ("tool" or "any") combined with extended thinking.
	forcedTool := toolChoice != nil && (toolChoice.Type == "tool" || toolChoice.Type == "any")
	if !forcedTool {
		if budget := ReasoningBudgetTokens(req.ReasoningEffort); budget > 0 {
			if maxTokens <= budget {
				maxTokens = budget + minReasoningOutputTokens
			}
			thinking = &anthropicThinking{
				Type:         "enabled",
				BudgetTokens: budget,
			}
		}
	}

	wireReq := anthropicRequest{
		Model:       req.Model,
		MaxTokens:   maxTokens,
		System:      systemBlocks,
		Messages:    buildAnthropicMessages(req.Messages),
		Tools:       wireTools,
		ToolChoice:  toolChoice,
		Thinking:    thinking,
		Temperature: req.Temperature,
	}

	bodyBytes, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("llm(anthropic): marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("llm(anthropic): create http request: %w", err)
	}
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", c.anthropicVersion)
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("llm(anthropic): do request: %w", err)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("llm(anthropic): close response body: %w", closeErr))
		}
	}()

	rawBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("llm(anthropic): read response body: %w", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, &APIError{
			Provider:   "anthropic",
			StatusCode: httpResp.StatusCode,
			Message:    truncateErrorMessage(rawBody),
		}
	}

	var parsed anthropicResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return nil, fmt.Errorf("llm(anthropic): decode response: %w", err)
	}

	var (
		textParts      []string
		reasoningParts []string
		toolCalls      []ToolCall
	)
	for _, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			if blk.Text != "" {
				textParts = append(textParts, blk.Text)
			}
		case "thinking":
			if blk.Thinking != "" {
				reasoningParts = append(reasoningParts, blk.Thinking)
			}
		case "tool_use":
			input := blk.Input
			if len(bytes.TrimSpace(input)) == 0 {
				input = json.RawMessage(`{}`)
			}
			if syntheticStructuredTool != "" && blk.Name == syntheticStructuredTool {
				textParts = append(textParts, string(input))
				continue
			}
			toolCalls = append(toolCalls, ToolCall{
				ID:        blk.ID,
				Name:      blk.Name,
				Arguments: input,
			})
		}
	}

	totalInput := parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens + parsed.Usage.CacheCreationInputTokens
	usage := Usage{
		InputTokens:  totalInput,
		CachedTokens: parsed.Usage.CacheReadInputTokens,
		OutputTokens: parsed.Usage.OutputTokens,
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
		Content:          strings.Join(textParts, "\n"),
		ReasoningContent: strings.Join(reasoningParts, "\n"),
		ToolCalls:        toolCalls,
		FinishReason:     parsed.StopReason,
		Usage:            usage,
	}, nil
}

func buildAnthropicMessages(history []Message) []anthropicMessage {
	out := make([]anthropicMessage, 0, len(history))
	for _, m := range history {
		switch m.Role {
		case RoleUser:
			out = append(out, anthropicMessage{
				Role: "user",
				Content: []anthropicContentBlock{{
					Type: "text",
					Text: m.Content,
				}},
			})
		case RoleAssistant:
			var blocks []anthropicContentBlock
			if m.Content != "" {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if len(bytes.TrimSpace(input)) == 0 {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: input,
				})
			}
			if len(blocks) > 0 {
				out = append(out, anthropicMessage{Role: "assistant", Content: blocks})
			}
		case RoleTool:
			block := anthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: m.ToolCallID,
				Content:   m.Content,
			}
			// Merge consecutive tool_result blocks into one user message as required by Anthropic API.
			if len(out) > 0 && out[len(out)-1].Role == "user" && len(out[len(out)-1].Content) > 0 && out[len(out)-1].Content[0].Type == "tool_result" {
				out[len(out)-1].Content = append(out[len(out)-1].Content, block)
			} else {
				out = append(out, anthropicMessage{Role: "user", Content: []anthropicContentBlock{block}})
			}
		}
	}
	return out
}

func buildAnthropicToolChoice(choice *ToolChoice) *anthropicToolChoice {
	switch strings.ToLower(strings.TrimSpace(choice.Mode)) {
	case "tool":
		return &anthropicToolChoice{Type: "tool", Name: choice.Name}
	case "required":
		return &anthropicToolChoice{Type: "any"}
	case "none":
		return &anthropicToolChoice{Type: "none"}
	default:
		return &anthropicToolChoice{Type: "auto"}
	}
}
