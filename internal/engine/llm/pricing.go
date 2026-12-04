package llm

import (
	"strconv"
	"strings"
)

// ModelPrice holds per-million-token USD pricing for a model.
type ModelPrice struct {
	InputPerMillion       float64
	CachedInputPerMillion float64
	OutputPerMillion      float64
}

// PriceTable computes fallback USD costs when an endpoint does not return the
// x-litellm-response-cost header.
type PriceTable struct {
	prices map[string]ModelPrice
}

// DefaultPriceTable returns baseline fallback USD pricing per 1M tokens for
// common models routed through LiteLLM, OpenAI, Anthropic, and Amazon Bedrock.
func DefaultPriceTable() *PriceTable {
	return &PriceTable{
		prices: map[string]ModelPrice{
			"deepseek-v4.1-flash":   {InputPerMillion: 0.15, CachedInputPerMillion: 0.03, OutputPerMillion: 0.60},
			"deepseek-v4-pro":       {InputPerMillion: 0.55, CachedInputPerMillion: 0.14, OutputPerMillion: 2.19},
			"deepseek-chat":         {InputPerMillion: 0.27, CachedInputPerMillion: 0.07, OutputPerMillion: 1.10},
			"deepseek-reasoner":     {InputPerMillion: 0.55, CachedInputPerMillion: 0.14, OutputPerMillion: 2.19},
			"deepseek-r1":           {InputPerMillion: 1.35, CachedInputPerMillion: 1.35, OutputPerMillion: 5.40},
			"minimax-m3":            {InputPerMillion: 0.30, CachedInputPerMillion: 0.06, OutputPerMillion: 1.20},
			"minimax-m2.5":          {InputPerMillion: 0.36, CachedInputPerMillion: 0.36, OutputPerMillion: 1.44},
			"minimax-m2":            {InputPerMillion: 0.30, CachedInputPerMillion: 0.06, OutputPerMillion: 1.20},
			"claude-sonnet":         {InputPerMillion: 3.00, CachedInputPerMillion: 0.30, OutputPerMillion: 15.00},
			"claude-sonnet-4":       {InputPerMillion: 3.00, CachedInputPerMillion: 0.30, OutputPerMillion: 15.00},
			"claude-haiku":          {InputPerMillion: 0.80, CachedInputPerMillion: 0.08, OutputPerMillion: 4.00},
			"claude-haiku-4":        {InputPerMillion: 1.00, CachedInputPerMillion: 0.10, OutputPerMillion: 5.00},
			"claude-opus":           {InputPerMillion: 15.00, CachedInputPerMillion: 1.50, OutputPerMillion: 75.00},
			"claude-3-7-sonnet":     {InputPerMillion: 3.00, CachedInputPerMillion: 0.30, OutputPerMillion: 15.00},
			"claude-3-5-sonnet":     {InputPerMillion: 3.00, CachedInputPerMillion: 0.30, OutputPerMillion: 15.00},
			"claude-3-5-haiku":      {InputPerMillion: 0.80, CachedInputPerMillion: 0.08, OutputPerMillion: 4.00},
			"nova-pro":              {InputPerMillion: 1.05, CachedInputPerMillion: 0.2625, OutputPerMillion: 4.20},
			"nova-lite":             {InputPerMillion: 0.078, CachedInputPerMillion: 0.0195, OutputPerMillion: 0.312},
			"nova-2-lite":           {InputPerMillion: 0.429, CachedInputPerMillion: 0.10725, OutputPerMillion: 3.597},
			"nova-micro":            {InputPerMillion: 0.046, CachedInputPerMillion: 0.0115, OutputPerMillion: 0.184},
			"nemotron-super-3-120b": {InputPerMillion: 0.18, CachedInputPerMillion: 0.18, OutputPerMillion: 0.78},
			"devstral-2-123b":       {InputPerMillion: 0.48, CachedInputPerMillion: 0.48, OutputPerMillion: 2.40},
			"qwen3-coder-30b":       {InputPerMillion: 0.20, CachedInputPerMillion: 0.20, OutputPerMillion: 0.79},
			"qwen3-235b":            {InputPerMillion: 0.29, CachedInputPerMillion: 0.29, OutputPerMillion: 1.16},
			"qwen4-35b-a3b":         {InputPerMillion: 0.06, CachedInputPerMillion: 0.003, OutputPerMillion: 0.36},
			"gpt-oss-120b":          {InputPerMillion: 0.20, CachedInputPerMillion: 0.20, OutputPerMillion: 0.79},
			"glm-4.7-flash":         {InputPerMillion: 0.08, CachedInputPerMillion: 0.08, OutputPerMillion: 0.48},
			"pixtral-large":         {InputPerMillion: 2.00, CachedInputPerMillion: 2.00, OutputPerMillion: 6.00},
			"kimi-k3":               {InputPerMillion: 0.60, CachedInputPerMillion: 0.15, OutputPerMillion: 2.50},
			"llama3-3-70b":          {InputPerMillion: 0.72, CachedInputPerMillion: 0.72, OutputPerMillion: 0.72},
			"llama3-2":              {InputPerMillion: 0.10, CachedInputPerMillion: 0.10, OutputPerMillion: 0.10},
			"gpt-4o-mini":           {InputPerMillion: 0.15, CachedInputPerMillion: 0.075, OutputPerMillion: 0.60},
			"gpt-4o":                {InputPerMillion: 2.50, CachedInputPerMillion: 1.25, OutputPerMillion: 10.00},
			"gpt-5":                 {InputPerMillion: 1.25, CachedInputPerMillion: 0.125, OutputPerMillion: 10.00},
			"gpt-6":                 {InputPerMillion: 1.50, CachedInputPerMillion: 0.15, OutputPerMillion: 12.00},
			"gemini-2.5-flash":      {InputPerMillion: 0.15, CachedInputPerMillion: 0.0375, OutputPerMillion: 0.60},
			"gemini-2.5-pro":        {InputPerMillion: 1.25, CachedInputPerMillion: 0.3125, OutputPerMillion: 10.00},
		},
	}
}

// Set adds or overrides the price entry for a model prefix.
func (p *PriceTable) Set(model string, price ModelPrice) {
	if p.prices == nil {
		p.prices = make(map[string]ModelPrice)
	}
	p.prices[strings.ToLower(strings.TrimSpace(model))] = price
}

// Lookup finds the best matching price entry for model using exact match then
// longest normalized prefix match.
func (p *PriceTable) Lookup(model string) (ModelPrice, bool) {
	if p == nil || len(p.prices) == 0 {
		return ModelPrice{}, false
	}
	full := strings.ToLower(strings.TrimSpace(model))
	bare := strings.ToLower(stripProviderPrefix(full))

	if price, ok := p.prices[full]; ok {
		return price, true
	}
	if price, ok := p.prices[bare]; ok {
		return price, true
	}

	var (
		bestLen   int
		bestPrice ModelPrice
		found     bool
	)
	for prefix, price := range p.prices {
		if (strings.HasPrefix(full, prefix) || strings.HasPrefix(bare, prefix)) && len(prefix) > bestLen {
			bestLen = len(prefix)
			bestPrice = price
			found = true
		}
	}
	return bestPrice, found
}

// CalculateCost returns the USD cost for one turn, preferring the exact
// x-litellm-response-cost header when present and falling back to the price table.
func (p *PriceTable) CalculateCost(model string, usage Usage, liteLLMCostHeader string) (float64, bool) {
	if trimmed := strings.TrimSpace(liteLLMCostHeader); trimmed != "" {
		if cost, err := strconv.ParseFloat(trimmed, 64); err == nil && cost >= 0 {
			return cost, true
		}
	}
	price, ok := p.Lookup(model)
	if !ok {
		return 0, false
	}

	cached := usage.CachedTokens
	if cached < 0 {
		cached = 0
	}
	nonCachedInput := usage.InputTokens - cached
	if nonCachedInput < 0 {
		nonCachedInput = 0
	}
	output := usage.OutputTokens
	if output < 0 {
		output = 0
	}

	cost := (float64(nonCachedInput) * price.InputPerMillion / 1_000_000.0) +
		(float64(cached) * price.CachedInputPerMillion / 1_000_000.0) +
		(float64(output) * price.OutputPerMillion / 1_000_000.0)
	return cost, false
}
