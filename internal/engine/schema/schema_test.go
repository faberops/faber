package schema

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateInputAndOutput(t *testing.T) {
	inputSchema := []byte(`{
		"type": "object",
		"required": ["namespace", "target"],
		"properties": {
			"namespace": {"type": "string", "minLength": 1},
			"target": {"type": "string"},
			"note": {"type": "string", "nullable": true}
		},
		"additionalProperties": false
	}`)

	if err := ValidateInput(inputSchema, []byte(`{"namespace":"observability","target":"silences","note":null}`)); err != nil {
		t.Fatalf("expected valid input with OpenAPI nullable field, got: %v", err)
	}
	if err := ValidateInput(inputSchema, []byte(`{"namespace":"","target":"silences"}`)); err == nil {
		t.Error("expected validation error for empty namespace")
	}
	if err := ValidateInput(inputSchema, []byte(`{"namespace":"obs","target":"silences","extra":1}`)); err == nil {
		t.Error("expected validation error for additional property")
	}
	if err := ValidateInput(nil, []byte(`{"any":true}`)); err != nil {
		t.Errorf("empty schema should allow valid json: %v", err)
	}

	outputSchema := []byte(`{
		"type": "object",
		"required": ["action", "summary"],
		"properties": {
			"action": {"type": "string", "enum": ["noop", "notify", "open_pr"]},
			"summary": {"type": "string", "minLength": 3},
			"findings": {
				"type": "array",
				"items": {"type": "string"}
			}
		}
	}`)

	if err := ValidateOutput(outputSchema, []byte(`{"action":"notify","summary":"1 expired silence","findings":["renplay"]}`)); err != nil {
		t.Fatalf("expected valid output, got: %v", err)
	}
	if err := ValidateOutput(outputSchema, []byte(`{"action":"invalid","summary":"bad"}`)); err == nil {
		t.Error("expected enum mismatch error")
	}
}

func TestBuildResponseFormatAndSubmitResultTool(t *testing.T) {
	rawSchema := []byte(`{
		"type": "object",
		"required": ["summary"],
		"properties": {
			"summary": {"type": "string"},
			"nested": {
				"type": "object",
				"properties": {"count": {"type": "integer"}}
			}
		}
	}`)

	rf, err := BuildResponseFormat("ops_hygiene", rawSchema)
	if err != nil {
		t.Fatalf("BuildResponseFormat: %v", err)
	}
	if rf.Type != "json_schema" || !rf.Strict || rf.Name != "ops_hygiene" {
		t.Fatalf("unexpected response format: %+v", rf)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rf.Schema, &parsed); err != nil {
		t.Fatalf("unmarshal strict schema: %v", err)
	}
	if parsed["additionalProperties"] != false {
		t.Errorf("expected root additionalProperties=false, got %#v", parsed["additionalProperties"])
	}
	props, ok := parsed["properties"].(map[string]any)
	if !ok {
		t.Fatalf("expected properties map, got %#v", parsed["properties"])
	}
	nested, ok := props["nested"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested map, got %#v", props["nested"])
	}
	if nested["additionalProperties"] != false {
		t.Errorf("expected nested additionalProperties=false, got %#v", nested["additionalProperties"])
	}

	tool, err := BuildSubmitResultTool(rawSchema)
	if err != nil {
		t.Fatalf("BuildSubmitResultTool: %v", err)
	}
	if tool.Name != SubmitResultToolName {
		t.Errorf("tool name = %q, want %q", tool.Name, SubmitResultToolName)
	}
}

func TestValidateOrRepair(t *testing.T) {
	outputSchema := []byte(`{
		"type": "object",
		"required": ["status"],
		"properties": {
			"status": {"type": "string", "enum": ["ok", "alert"]}
		}
	}`)

	// Already valid: repairFn must not be called.
	repairCalls := 0
	out, repaired, err := ValidateOrRepair(context.Background(), outputSchema, []byte(`{"status":"ok"}`), func(_ context.Context, _ string) ([]byte, error) {
		repairCalls++
		return nil, nil
	})
	if err != nil || repaired || repairCalls != 0 || string(out) != `{"status":"ok"}` {
		t.Fatalf("valid case failed: out=%q repaired=%v calls=%d err=%v", out, repaired, repairCalls, err)
	}

	// Invalid once, succeeds on 1 repair turn.
	repairCalls = 0
	var capturedPrompt string
	out, repaired, err = ValidateOrRepair(context.Background(), outputSchema, []byte(`{"status":"broken"}`), func(_ context.Context, prompt string) ([]byte, error) {
		repairCalls++
		capturedPrompt = prompt
		return []byte(`{"status":"alert"}`), nil
	})
	if err != nil || !repaired || repairCalls != 1 || string(out) != `{"status":"alert"}` {
		t.Fatalf("repair success case failed: out=%q repaired=%v calls=%d err=%v", out, repaired, repairCalls, err)
	}
	if !strings.Contains(capturedPrompt, "Validation error:") {
		t.Errorf("repair prompt missing validation error: %q", capturedPrompt)
	}

	// Still invalid after 1 repair turn: must stop and return error without a second repair call.
	repairCalls = 0
	_, repaired, err = ValidateOrRepair(context.Background(), outputSchema, []byte(`{"status":"broken"}`), func(_ context.Context, _ string) ([]byte, error) {
		repairCalls++
		return []byte(`{"status":"still-broken"}`), nil
	})
	if err == nil || !repaired || repairCalls != 1 {
		t.Fatalf("repair failure case unexpected: repaired=%v calls=%d err=%v", repaired, repairCalls, err)
	}
}
