package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/faberops/faber/internal/engine/llm"
)

type scriptedLLMClient struct {
	turns   []ScriptedLLMTurn
	pricing *llm.PriceTable

	mu   sync.Mutex
	step int
}

func newScriptedLLMClient(turns []ScriptedLLMTurn, pricing *llm.PriceTable) *scriptedLLMClient {
	if pricing == nil {
		pricing = llm.DefaultPriceTable()
	}
	copied := make([]ScriptedLLMTurn, len(turns))
	copy(copied, turns)
	return &scriptedLLMClient{
		turns:   copied,
		pricing: pricing,
	}
}

func (c *scriptedLLMClient) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.mu.Lock()
	idx := c.step
	if idx >= len(c.turns) {
		c.mu.Unlock()
		return nil, fmt.Errorf("eval: scripted LLM exhausted after %d turn(s)", len(c.turns))
	}
	turn := c.turns[idx]
	c.step++
	c.mu.Unlock()

	model := strings.TrimSpace(turn.Model)
	if model == "" {
		model = req.Model
	}

	toolCalls := make([]llm.ToolCall, 0, len(turn.ToolCalls))
	for i, tc := range turn.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			id = fmt.Sprintf("call-%d-%d", idx+1, i+1)
		}
		args := tc.Arguments
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		toolCalls = append(toolCalls, llm.ToolCall{
			ID:        id,
			Name:      tc.Name,
			Arguments: args,
		})
	}

	finishReason := strings.TrimSpace(turn.FinishReason)
	if finishReason == "" {
		if len(toolCalls) > 0 {
			finishReason = "tool_calls"
		} else {
			finishReason = "stop"
		}
	}

	var usage llm.Usage
	if turn.Usage != nil {
		usage = *turn.Usage
	} else {
		// Provide realistic deterministic token counts if omitted by a fixture.
		usage = llm.Usage{
			InputTokens:  1200,
			CachedTokens: 600,
			OutputTokens: 250,
		}
	}
	if usage.CostUSD == 0 && (usage.InputTokens > 0 || usage.OutputTokens > 0) && c.pricing != nil {
		cost, _ := c.pricing.CalculateCost(model, usage, "")
		usage.CostUSD = cost
	}

	return &llm.Response{
		Model:            model,
		Content:          turn.Content,
		ReasoningContent: turn.ReasoningContent,
		ToolCalls:        toolCalls,
		FinishReason:     finishReason,
		Usage:            usage,
	}, nil
}
