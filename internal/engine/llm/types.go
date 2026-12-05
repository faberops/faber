package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Protocol selects the wire format used to talk to an LLM gateway.
type Protocol string

const (
	// ProtocolOpenAI targets OpenAI-compatible chat/completions endpoints.
	ProtocolOpenAI Protocol = "openai"
	// ProtocolAnthropic targets Anthropic Messages API endpoints.
	ProtocolAnthropic Protocol = "anthropic"
	// ProtocolBedrock targets Amazon Bedrock Converse API endpoints.
	ProtocolBedrock Protocol = "bedrock"
)

// Role identifies the speaker role of a chat message.
type Role string

const (
	// RoleSystem marks system instruction messages.
	RoleSystem Role = "system"
	// RoleUser marks user input messages.
	RoleUser Role = "user"
	// RoleAssistant marks model output messages.
	RoleAssistant Role = "assistant"
	// RoleTool marks tool execution result messages.
	RoleTool Role = "tool"
)

// Message represents a single turn in a conversation.
type Message struct {
	Role             Role       `json:"role"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoningContent,omitempty"`
	ToolCallID       string     `json:"toolCallId,omitempty"`
	ToolName         string     `json:"toolName,omitempty"`
	ToolCalls        []ToolCall `json:"toolCalls,omitempty"`
}

// ToolCall represents a model-initiated function or tool invocation.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ToolDefinition declares a callable tool and its JSON Schema parameter object.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolChoice controls how the model selects tools on a turn.
type ToolChoice struct {
	// Mode is one of "auto", "required", "none" or "tool".
	Mode string `json:"mode"`
	// Name selects the specific tool when Mode is "tool".
	Name string `json:"name,omitempty"`
}

// ResponseFormat requests structured JSON Schema output from the model.
type ResponseFormat struct {
	// Type is "json_schema".
	Type string `json:"type"`
	// Name identifies the schema for providers that require a schema name.
	Name string `json:"name"`
	// Strict enforces strict schema adherence when supported by the provider.
	Strict bool `json:"strict"`
	// Schema is the JSON Schema document.
	Schema json.RawMessage `json:"schema"`
}

// Request carries all parameters for a single LLM turn.
type Request struct {
	Model           string
	FallbackModel   string
	RepoStandards   string
	SystemPrompt    string
	Messages        []Message
	Tools           []ToolDefinition
	ToolChoice      *ToolChoice
	ResponseFormat  *ResponseFormat
	MaxOutputTokens int
	ReasoningEffort string
	Temperature     *float64
	PromptCacheKey  string
}

// Usage captures token consumption and USD cost for one LLM turn.
type Usage struct {
	InputTokens     int64   `json:"inputTokens"`
	CachedTokens    int64   `json:"cachedTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	ReasoningTokens int64   `json:"reasoningTokens"`
	CostUSD         float64 `json:"costUsd"`
	CostFromHeader  bool    `json:"costFromHeader,omitempty"`
}

// Response contains the normalized output of one LLM turn.
type Response struct {
	Model            string     `json:"model"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoningContent,omitempty"`
	ToolCalls        []ToolCall `json:"toolCalls,omitempty"`
	FinishReason     string     `json:"finishReason,omitempty"`
	Usage            Usage      `json:"usage"`
	UsedFallback     bool       `json:"usedFallback,omitempty"`
}

// APIError represents a non-2xx HTTP response returned by an LLM endpoint.
type APIError struct {
	Provider   string
	StatusCode int
	Message    string
}

// Error formats the APIError as a concise error string.
func (e *APIError) Error() string {
	return fmt.Sprintf("llm(%s): http %d: %s", e.Provider, e.StatusCode, e.Message)
}

// Retryable reports whether the error warrants falling back to a backup model.
func (e *APIError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || (e.StatusCode >= 500 && e.StatusCode <= 599)
}

// Client executes single-turn LLM generation calls.
type Client interface {
	Generate(ctx context.Context, req Request) (*Response, error)
}

// ClientConfig configures an LLM provider client.
type ClientConfig struct {
	Protocol           Protocol
	BaseURL            string
	APIKey             string
	AWSRegion          string
	AWSAccessKeyID     string
	AWSSecretAccessKey string
	AWSSessionToken    string
	HTTPClient         *http.Client
	Pricing            *PriceTable
	AnthropicVersion   string
}

const defaultHTTPTimeout = 2 * time.Minute

// NewClient constructs an OpenAI, Anthropic, or Amazon Bedrock LLM client
// wrapped with automatic fallback to req.FallbackModel on 429 and 5xx errors.
func NewClient(cfg ClientConfig) (Client, error) {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if cfg.Pricing == nil {
		cfg.Pricing = DefaultPriceTable()
	}

	proto := Protocol(strings.ToLower(strings.TrimSpace(string(cfg.Protocol))))
	switch proto {
	case ProtocolBedrock, "aws-bedrock", "bedrock-converse":
		if strings.TrimSpace(cfg.BaseURL) == "" && resolveBedrockRegion(cfg.AWSRegion, cfg.BaseURL) == "" {
			return nil, errors.New("llm(bedrock): base URL or AWS region is required")
		}
		return NewFallbackClient(NewBedrockClient(cfg)), nil
	}

	if cfg.BaseURL == "" {
		return nil, errors.New("llm: base URL is required")
	}
	var base Client
	switch proto {
	case "", ProtocolOpenAI, "openai-chat", "openai-responses":
		base = NewOpenAIClient(cfg)
	case ProtocolAnthropic, "anthropic-messages":
		if cfg.APIKey == "" {
			return nil, errors.New("llm(anthropic): API key is required")
		}
		base = NewAnthropicClient(cfg)
	default:
		return nil, fmt.Errorf("llm: unsupported protocol %q", cfg.Protocol)
	}
	return NewFallbackClient(base), nil
}
