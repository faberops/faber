package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
)

const (
	defaultMaxOutputTokens   = 4096
	minReasoningOutputTokens = 2048
)

// SortTools returns a deterministically sorted copy of tools ordered by Name
// so prompt prefixes remain byte-stable across turns and runs.
func SortTools(tools []ToolDefinition) []ToolDefinition {
	if len(tools) == 0 {
		return nil
	}
	out := make([]ToolDefinition, len(tools))
	copy(out, tools)
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func writeHash(h interface{ Write([]byte) (int, error) }, data []byte) {
	if _, err := h.Write(data); err != nil {
		// hash.Hash implementations from crypto/sha256 never return a non-nil error.
		panic(err)
	}
}

// ComputePromptCacheKey derives a deterministic cache key from the stable
// prefix tuple [repoStandards, systemPrompt, sortedTools].
func ComputePromptCacheKey(repoStandards, systemPrompt string, sortedTools []ToolDefinition) string {
	h := sha256.New()
	writeHash(h, []byte("faber-v1\x00"))
	writeHash(h, []byte(strings.TrimSpace(repoStandards)))
	writeHash(h, []byte("\x00"))
	writeHash(h, []byte(strings.TrimSpace(systemPrompt)))
	writeHash(h, []byte("\x00"))
	for _, t := range sortedTools {
		writeHash(h, []byte(t.Name))
		writeHash(h, []byte("\x00"))
		writeHash(h, []byte(t.Description))
		writeHash(h, []byte("\x00"))
		writeHash(h, canonicalJSONBytes(t.Parameters))
		writeHash(h, []byte("\x00"))
	}
	return "faber-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// IsReasoningModel reports whether model is known to emit reasoning tokens
// before final answer content.
func IsReasoningModel(model string) bool {
	m := strings.ToLower(stripProviderPrefix(model))
	prefixes := []string{
		"o1", "o3", "o4",
		"gpt-5", "gpt-6",
		"deepseek-r1", "deepseek-reasoner", "deepseek-v4",
		"minimax-m2", "minimax-m3",
		"claude-3-7", "claude-4", "claude-5",
		"gemini-2.5", "gemini-3", "gemini-4",
		"qwen3", "qwen4",
		"gpt-oss", "kimi-k3",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(m, p) || strings.Contains(m, "/"+p) {
			return true
		}
	}
	return false
}

// ReasoningBudgetTokens returns the suggested reasoning token headroom for a
// configured ReasoningEffort level.
func ReasoningBudgetTokens(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 1024
	case "medium":
		return 2048
	case "high":
		return 4096
	case "xhigh":
		return 8192
	default:
		return 0
	}
}

// EffectiveMaxOutputTokens calculates the per-turn output token ceiling while
// ensuring reasoning models never get starved of tokens before emitting content.
func EffectiveMaxOutputTokens(model string, configured int, reasoningEffort string) int {
	base := configured
	if base <= 0 {
		base = defaultMaxOutputTokens
	}

	effort := strings.ToLower(strings.TrimSpace(reasoningEffort))
	reasoningEnabled := (effort != "" && effort != "none") || (effort == "" && IsReasoningModel(model))
	if !reasoningEnabled {
		return base
	}

	headroom := ReasoningBudgetTokens(effort)
	minTotal := minReasoningOutputTokens
	if headroom > 0 {
		// Leave at least minReasoningOutputTokens beyond the thinking budget so
		// final structured JSON or tool calls fit cleanly.
		if headroom+minReasoningOutputTokens > minTotal {
			minTotal = headroom + minReasoningOutputTokens
		}
	}
	if base < minTotal {
		return minTotal
	}
	return base
}

func canonicalJSONBytes(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

func stripProviderPrefix(model string) string {
	m := strings.TrimSpace(model)
	if idx := strings.LastIndex(m, "/"); idx >= 0 && idx+1 < len(m) {
		m = m[idx+1:]
	}
	lower := strings.ToLower(m)
	for _, profile := range []string{"eu.", "us.", "apac.", "global."} {
		if strings.HasPrefix(lower, profile) && len(m) > len(profile) {
			m = m[len(profile):]
			lower = lower[len(profile):]
			break
		}
	}
	for _, vendor := range []string{"anthropic.", "amazon.", "meta.", "deepseek.", "mistral.", "cohere.", "moonshotai.", "openai.", "xai.", "zai.", "nvidia.", "qwen.", "minimax."} {
		if strings.HasPrefix(lower, vendor) && len(m) > len(vendor) {
			rest := m[len(vendor):]
			if vendor == "deepseek." && strings.HasPrefix(strings.ToLower(rest), "r1") {
				return "deepseek-" + rest
			}
			return rest
		}
	}
	return m
}
