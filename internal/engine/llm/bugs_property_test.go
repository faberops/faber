package llm

import (
	"math"
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"testing/quick"
)

var bedrockToolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Property test for commit da042f9: Amazon Nova rejects Bedrock Converse tool
// names outside ^[a-zA-Z0-9_-]{1,64}$. Any arbitrary input string must sanitize
// into a valid Bedrock tool name.
func TestPropertyBedrockToolNameSanitization(t *testing.T) {
	t.Parallel()

	cfg := &quick.Config{
		MaxCount: 300,
		Rand:     rand.New(rand.NewSource(20261204)),
	}
	prop := func(raw string) bool {
		got := sanitizeBedrockToolName(raw)
		if !bedrockToolNameRe.MatchString(got) {
			t.Logf("invalid sanitized tool name %q for raw=%q", got, raw)
			return false
		}
		// Sanitizing an already-sanitized name must be idempotent.
		if sanitizeBedrockToolName(got) != got {
			t.Logf("non-idempotent sanitization: %q -> %q", got, sanitizeBedrockToolName(got))
			return false
		}
		return true
	}
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatalf("bedrock tool name property violated: %v", err)
	}
}

// Property test for commit 45a74c8: Mistral and Llama models on Amazon Bedrock
// reject named toolChoice and must always downgrade to auto/any across all
// regional prefixes and casings, while Anthropic/Nova/Qwen models preserve it.
func TestPropertyBedrockToolChoiceDowngrade(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(4504748))
	regions := []string{"", "eu.", "us.", "apac.", "global.", "EU.", "US."}
	unsupportedVendors := []string{
		"mistral.devstral-2-123b",
		"mistral.mistral-large-2407-v1:0",
		"meta.llama3-3-70b-instruct-v1:0",
		"meta.llama4-scout-17b-instruct-v1:0",
	}
	supportedVendors := []string{
		"anthropic.claude-sonnet-4-5-v1:0",
		"amazon.nova-pro-v1:0",
		"amazon.nova-2-lite-v1:0",
		"qwen.qwen3-coder-30b-a3b-v1:0",
	}

	for i := 0; i < 200; i++ {
		region := regions[rng.Intn(len(regions))]
		toolName := sanitizeBedrockToolName("submit_result_" + string(rune('a'+rng.Intn(26))))

		unsupModel := region + unsupportedVendors[rng.Intn(len(unsupportedVendors))]
		if bedrockSupportsNamedToolChoice(unsupModel) {
			t.Fatalf("expected %q to disallow named toolChoice", unsupModel)
		}
		tc := buildBedrockToolChoice(unsupModel, &ToolChoice{Mode: "tool", Name: toolName})
		if tc == nil || tc.Tool != nil || tc.Any == nil {
			t.Fatalf("model %q did not downgrade named toolChoice to Any: %+v", unsupModel, tc)
		}

		supModel := region + supportedVendors[rng.Intn(len(supportedVendors))]
		if !bedrockSupportsNamedToolChoice(supModel) {
			t.Fatalf("expected %q to allow named toolChoice", supModel)
		}
		tcSup := buildBedrockToolChoice(supModel, &ToolChoice{Mode: "tool", Name: toolName})
		if tcSup == nil || tcSup.Tool == nil || tcSup.Tool.Name != toolName {
			t.Fatalf("model %q dropped named toolChoice %q: %+v", supModel, toolName, tcSup)
		}
	}
}

// Property test for commits d81a096 and e550ef3: PriceTable cost estimation
// must be finite, non-negative, monotonic in input/output tokens, never charge
// more when cached tokens increase, and stripProviderPrefix must be idempotent.
func TestPropertyPricingMonotonicityAndPrefixIdempotence(t *testing.T) {
	t.Parallel()

	pt := DefaultPriceTable()
	models := []string{
		"amazon.nova-2-lite-v1:0",
		"eu.amazon.nova-pro-v1:0",
		"eu.mistral.devstral-2-123b",
		"nvidia.nemotron-super-3-120b",
		"openai.gpt-oss-120b-1:0",
		"qwen.qwen3-235b-a22b-2507-v1:0",
		"qwen/qwen4-35b-a3b",
		"anthropic/claude-sonnet-4-5",
	}

	rng := rand.New(rand.NewSource(81096))
	for i := 0; i < 300; i++ {
		model := models[rng.Intn(len(models))]
		inTok := int64(rng.Intn(200000))
		outTok := int64(rng.Intn(50000))
		var cachedTok int64
		if inTok > 0 {
			cachedTok = int64(rng.Intn(int(inTok) + 1))
		}

		if _, ok := pt.Lookup(model); !ok {
			t.Fatalf("expected known price table entry for %q", model)
		}
		costUncached, _ := pt.CalculateCost(model, Usage{InputTokens: inTok, OutputTokens: outTok}, "")
		if math.IsNaN(costUncached) || math.IsInf(costUncached, 0) || costUncached < 0 {
			t.Fatalf("invalid uncached cost %v for model %q", costUncached, model)
		}

		costCached, _ := pt.CalculateCost(model, Usage{InputTokens: inTok, CachedTokens: cachedTok, OutputTokens: outTok}, "")
		if costCached < 0 || costCached > costUncached+1e-12 {
			t.Fatalf("cached cost %v exceeded uncached cost %v for model %q (in=%d cached=%d out=%d)",
				costCached, costUncached, model, inTok, cachedTok, outTok)
		}

		costMoreOut, _ := pt.CalculateCost(model, Usage{InputTokens: inTok, CachedTokens: cachedTok, OutputTokens: outTok + 1000}, "")
		if costMoreOut+1e-12 < costCached {
			t.Fatalf("cost decreased with more output tokens: %v -> %v", costCached, costMoreOut)
		}

		stripped := stripProviderPrefix(model)
		if stripped == "" || strings.Contains(stripped, "/") {
			t.Fatalf("unexpected stripped model %q from %q", stripped, model)
		}
		if stripProviderPrefix(stripped) != stripped {
			t.Fatalf("stripProviderPrefix not idempotent: %q -> %q", stripped, stripProviderPrefix(stripped))
		}
	}
}
