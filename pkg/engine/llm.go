package engine

import (
	"github.com/faberops/faber/internal/engine/llm"
)

// Protocol selects the wire format used to communicate with an LLM gateway.
type Protocol = llm.Protocol

const (
	// ProtocolOpenAI targets OpenAI-compatible chat/completions endpoints.
	ProtocolOpenAI Protocol = llm.ProtocolOpenAI
	// ProtocolAnthropic targets Anthropic Messages API endpoints.
	ProtocolAnthropic Protocol = llm.ProtocolAnthropic
)

// Role identifies the speaker role of a conversation message.
type Role = llm.Role

const (
	// RoleSystem marks system instruction messages.
	RoleSystem Role = llm.RoleSystem
	// RoleUser marks user input messages.
	RoleUser Role = llm.RoleUser
	// RoleAssistant marks model output messages.
	RoleAssistant Role = llm.RoleAssistant
	// RoleTool marks tool execution result messages.
	RoleTool Role = llm.RoleTool
)

// Message represents a single turn in an LLM conversation.
type Message = llm.Message

// ToolCall represents a model-initiated function or tool invocation.
type ToolCall = llm.ToolCall

// ToolDefinition declares a callable tool and its JSON Schema parameter object.
type ToolDefinition = llm.ToolDefinition

// ToolChoice controls how the model selects tools on a turn.
type ToolChoice = llm.ToolChoice

// ResponseFormat requests structured JSON Schema output from the model.
type ResponseFormat = llm.ResponseFormat

// LLMRequest carries all parameters for a single LLM turn.
type LLMRequest = llm.Request

// LLMResponse contains the normalized output of one LLM turn.
type LLMResponse = llm.Response

// Usage captures token consumption and USD cost for an LLM turn or run.
type Usage = llm.Usage

// APIError represents a non-2xx HTTP response returned by an LLM endpoint.
type APIError = llm.APIError

// ModelPrice holds per-million-token USD pricing for a model.
type ModelPrice = llm.ModelPrice

// PriceTable computes fallback USD costs when an endpoint omits cost headers.
type PriceTable = llm.PriceTable

// LLMClient executes single-turn LLM generation calls.
type LLMClient = llm.Client

// LLMClientConfig configures an API-key LLM client.
type LLMClientConfig = llm.ClientConfig

// OpenAIClient calls OpenAI-compatible /v1/chat/completions endpoints.
type OpenAIClient = llm.OpenAIClient

// AnthropicClient calls Anthropic Messages API endpoints with prompt caching.
type AnthropicClient = llm.AnthropicClient

// FallbackClient wraps an LLMClient and retries once with FallbackModel on
// retryable HTTP 429 or 5xx responses.
type FallbackClient = llm.FallbackClient

// NewLLMClient constructs an OpenAI-compatible or Anthropic-compatible client
// wrapped with automatic fallback to req.FallbackModel on 429 and 5xx errors.
func NewLLMClient(cfg LLMClientConfig) (LLMClient, error) {
	return llm.NewClient(cfg)
}

// NewOpenAIClient creates an OpenAI-compatible chat completions client.
func NewOpenAIClient(cfg LLMClientConfig) *OpenAIClient {
	return llm.NewOpenAIClient(cfg)
}

// NewAnthropicClient creates an Anthropic Messages API client.
func NewAnthropicClient(cfg LLMClientConfig) *AnthropicClient {
	return llm.NewAnthropicClient(cfg)
}

// NewFallbackClient wraps base with automatic fallback to req.FallbackModel.
func NewFallbackClient(base LLMClient) *FallbackClient {
	return llm.NewFallbackClient(base)
}

// DefaultPriceTable returns baseline fallback USD pricing per 1M tokens.
func DefaultPriceTable() *PriceTable {
	return llm.DefaultPriceTable()
}

// ComputePromptCacheKey computes a deterministic prompt cache key from the
// static prefix components.
func ComputePromptCacheKey(repoStandards, systemPrompt string, tools []ToolDefinition) string {
	return llm.ComputePromptCacheKey(repoStandards, systemPrompt, tools)
}
