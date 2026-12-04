package llm

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestBedrockLiveConverseCrossVendor(t *testing.T) {
	if os.Getenv("FABER_BEDROCK_LIVE") != "1" {
		t.Skip("set FABER_BEDROCK_LIVE=1 to run live Amazon Bedrock Converse verification")
	}

	region := os.Getenv("FABER_AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		region = "eu-central-1"
	}

	client, err := NewClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		AWSRegion: region,
	})
	if err != nil {
		t.Fatalf("NewClient(bedrock): %v", err)
	}

	models := []struct {
		name  string
		model string
	}{
		{name: "mistral-pixtral-large", model: "eu.mistral.pixtral-large-2502-v1:0"},
		{name: "amazon-nova-pro", model: "eu.amazon.nova-pro-v1:0"},
		{name: "amazon-nova-lite", model: "eu.amazon.nova-lite-v1:0"},
	}
	if os.Getenv("FABER_BEDROCK_INCLUDE_ANTHROPIC") == "1" {
		models = append(models, struct {
			name  string
			model string
		}{name: "anthropic-claude-haiku-4-5", model: "eu.anthropic.claude-haiku-4-5-20251001-v1:0"})
	}

	for _, tc := range models {
		t.Run(tc.name+"/structured-json", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			resp, err := client.Generate(ctx, Request{
				Model:        tc.model,
				SystemPrompt: "You are a Kubernetes reliability assistant. Return valid JSON matching the schema.",
				Messages: []Message{
					{Role: RoleUser, Content: "Pod payments-api restarted 3 times with OOMKilled (limit 256Mi). Recommend action notify and a short summary."},
				},
				ResponseFormat: &ResponseFormat{
					Type:   "json_schema",
					Name:   "triage_verdict",
					Strict: true,
					Schema: json.RawMessage(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string","enum":["notify","noop"]},"summary":{"type":"string"}}}`),
				},
				MaxOutputTokens: 256,
			})
			if err != nil {
				t.Fatalf("Generate(%s): %v", tc.model, err)
			}
			var parsed struct {
				Action  string `json:"action"`
				Summary string `json:"summary"`
			}
			if err := json.Unmarshal([]byte(resp.Content), &parsed); err != nil {
				t.Fatalf("unmarshal structured output %q: %v", resp.Content, err)
			}
			if parsed.Action != "notify" || parsed.Summary == "" {
				t.Fatalf("unexpected structured output: %+v", parsed)
			}
			if resp.Usage.InputTokens == 0 || resp.Usage.OutputTokens == 0 {
				t.Fatalf("expected non-zero token usage, got %+v", resp.Usage)
			}
			if resp.Usage.CostUSD <= 0 {
				t.Fatalf("expected positive USD cost from PriceTable, got %+v", resp.Usage)
			}
			t.Logf("LIVE PASS model=%s action=%s in=%d out=%d cached=%d cost=$%.6f summary=%q",
				tc.model, parsed.Action, resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CachedTokens, resp.Usage.CostUSD, parsed.Summary)
		})

		t.Run(tc.name+"/tool-call", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			resp, err := client.Generate(ctx, Request{
				Model:        tc.model,
				SystemPrompt: "Always call the get_pod_status tool to inspect the pod before answering.",
				Messages: []Message{
					{Role: RoleUser, Content: "Check pod demo-web in namespace default."},
				},
				Tools: []ToolDefinition{
					{
						Name:        "get_pod_status",
						Description: "Fetch current status of a Kubernetes pod.",
						Parameters:  json.RawMessage(`{"type":"object","required":["namespace","pod"],"properties":{"namespace":{"type":"string"},"pod":{"type":"string"}}}`),
					},
				},
				ToolChoice:      &ToolChoice{Mode: "tool", Name: "get_pod_status"},
				MaxOutputTokens: 256,
			})
			if err != nil {
				t.Fatalf("Generate(%s) tool call: %v", tc.model, err)
			}
			if len(resp.ToolCalls) != 1 {
				t.Fatalf("expected 1 tool call, got %d (content=%q)", len(resp.ToolCalls), resp.Content)
			}
			if resp.ToolCalls[0].Name != "get_pod_status" {
				t.Fatalf("expected tool get_pod_status, got %q", resp.ToolCalls[0].Name)
			}
			t.Logf("LIVE TOOL PASS model=%s tool=%s args=%s cost=$%.6f",
				tc.model, resp.ToolCalls[0].Name, string(resp.ToolCalls[0].Arguments), resp.Usage.CostUSD)
		})
	}
}
