package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/faberops/faber/internal/engine/llm"
)

// SubmitResultToolName is the forced tool name used on multi-step tool runs to
// collect strictly validated structured output.
const SubmitResultToolName = "submit_result"

// Validator holds a compiled OpenAPI v3 / JSON Schema validator.
type Validator struct {
	compiled *jsonschema.Schema
}

// Compile parses and compiles an OpenAPI v3 or JSON Schema document into a
// reusable pure-Go Validator.
func Compile(schemaJSON []byte) (*Validator, error) {
	trimmed := bytes.TrimSpace(schemaJSON)
	if len(trimmed) == 0 {
		return nil, errors.New("schema: schema document is empty")
	}

	raw, err := jsonschema.UnmarshalJSON(bytes.NewReader(trimmed))
	if err != nil {
		return nil, fmt.Errorf("schema: parse schema json: %w", err)
	}
	normalized := normalizeOpenAPINullable(raw)

	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	const resourceURL = "mem://faber/schema.json"
	if err := compiler.AddResource(resourceURL, normalized); err != nil {
		return nil, fmt.Errorf("schema: add schema resource: %w", err)
	}
	compiled, err := compiler.Compile(resourceURL)
	if err != nil {
		return nil, fmt.Errorf("schema: compile schema: %w", err)
	}
	return &Validator{compiled: compiled}, nil
}

// Validate validates a JSON payload against the compiled schema.
func (v *Validator) Validate(payload []byte) error {
	if v == nil || v.compiled == nil {
		return nil
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return errors.New("schema: payload is empty")
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(trimmed))
	if err != nil {
		return fmt.Errorf("schema: invalid json payload: %w", err)
	}
	if err := v.compiled.Validate(inst); err != nil {
		return fmt.Errorf("schema: validation failed: %w", err)
	}
	return nil
}

// ValidateInput validates RemediationRun input JSON against the policy's
// OpenAPI v3 inputSchema. A nil or empty schema permits any valid JSON or empty input.
func ValidateInput(schemaJSON, inputJSON []byte) error {
	trimmedSchema := bytes.TrimSpace(schemaJSON)
	trimmedInput := bytes.TrimSpace(inputJSON)
	if len(trimmedSchema) == 0 {
		if len(trimmedInput) == 0 {
			return nil
		}
		if !json.Valid(trimmedInput) {
			return errors.New("schema: input is not valid json")
		}
		return nil
	}
	v, err := Compile(trimmedSchema)
	if err != nil {
		return fmt.Errorf("input %w", err)
	}
	if len(trimmedInput) == 0 {
		trimmedInput = []byte(`{}`)
	}
	if err := v.Validate(trimmedInput); err != nil {
		return fmt.Errorf("input %w", err)
	}
	return nil
}

// ValidateOutput validates the model's final output JSON against the policy's
// OpenAPI v3 outputSchema. A nil or empty schema verifies that outputJSON is valid JSON.
func ValidateOutput(schemaJSON, outputJSON []byte) error {
	trimmedOutput := bytes.TrimSpace(outputJSON)
	if len(trimmedOutput) == 0 {
		return errors.New("output schema: output is empty")
	}
	if !json.Valid(trimmedOutput) {
		return errors.New("output schema: output is not valid json")
	}
	trimmedSchema := bytes.TrimSpace(schemaJSON)
	if len(trimmedSchema) == 0 {
		return nil
	}
	v, err := Compile(trimmedSchema)
	if err != nil {
		return fmt.Errorf("output %w", err)
	}
	if err := v.Validate(trimmedOutput); err != nil {
		return fmt.Errorf("output %w", err)
	}
	return nil
}

// NormalizeStrictSchema prepares a JSON Schema for strict provider response_format
// enforcement by ensuring object nodes specify additionalProperties: false when unset
// and normalizing OpenAPI v3 nullable fields.
func NormalizeStrictSchema(schemaJSON []byte) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(schemaJSON)
	if len(trimmed) == 0 {
		return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), nil
	}
	var doc any
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, fmt.Errorf("schema: parse schema for strict mode: %w", err)
	}
	normalized := enforceStrictObjects(normalizeOpenAPINullable(doc))
	out, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("schema: marshal strict schema: %w", err)
	}
	return json.RawMessage(out), nil
}

// BuildResponseFormat builds a native strict json_schema ResponseFormat for
// toolless LLM runs.
func BuildResponseFormat(name string, schemaJSON []byte) (*llm.ResponseFormat, error) {
	if strings.TrimSpace(name) == "" {
		name = "remediation_output"
	}
	strictSchema, err := NormalizeStrictSchema(schemaJSON)
	if err != nil {
		return nil, err
	}
	return &llm.ResponseFormat{
		Type:   "json_schema",
		Name:   name,
		Strict: true,
		Schema: strictSchema,
	}, nil
}

// BuildSubmitResultTool builds the forced submit_result tool definition used on
// multi-step tool runs to collect schema-validated structured output.
func BuildSubmitResultTool(schemaJSON []byte) (llm.ToolDefinition, error) {
	trimmed := bytes.TrimSpace(schemaJSON)
	var params json.RawMessage
	if len(trimmed) == 0 {
		params = json.RawMessage(`{"type":"object","properties":{}}`)
	} else {
		var doc any
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return llm.ToolDefinition{}, fmt.Errorf("schema: invalid output schema for submit_result: %w", err)
		}
		normalized := normalizeOpenAPINullable(doc)
		b, err := json.Marshal(normalized)
		if err != nil {
			return llm.ToolDefinition{}, fmt.Errorf("schema: marshal submit_result schema: %w", err)
		}
		params = json.RawMessage(b)
	}
	return llm.ToolDefinition{
		Name:        SubmitResultToolName,
		Description: "Submit the final structured result matching the required output schema. Call this tool once all investigation is complete.",
		Parameters:  params,
	}, nil
}

// BuildRepairMessage builds the prompt sent to the model on the single
// automatic schema-repair turn when output fails ValidateOutput.
func BuildRepairMessage(validationErr error, invalidJSON, schemaJSON []byte) string {
	var b strings.Builder
	b.WriteString("Your previous structured output failed JSON Schema validation.\n")
	if validationErr != nil {
		b.WriteString("Validation error: ")
		b.WriteString(validationErr.Error())
		b.WriteString("\n")
	}
	if len(bytes.TrimSpace(invalidJSON)) > 0 {
		b.WriteString("Previous output:\n")
		b.Write(bytes.TrimSpace(invalidJSON))
		b.WriteString("\n")
	}
	if len(bytes.TrimSpace(schemaJSON)) > 0 {
		b.WriteString("Required JSON Schema:\n")
		b.Write(bytes.TrimSpace(schemaJSON))
		b.WriteString("\n")
	}
	b.WriteString("Return ONLY a corrected JSON object that strictly satisfies the schema.")
	return b.String()
}

// RepairFunc requests one repaired JSON output from the model.
type RepairFunc func(ctx context.Context, repairPrompt string) ([]byte, error)

// ValidateOrRepair validates candidate against schemaJSON and, on mismatch,
// executes at most 1 automatic repair turn via repairFn before re-validating.
func ValidateOrRepair(ctx context.Context, schemaJSON, candidate []byte, repairFn RepairFunc) ([]byte, bool, error) {
	err := ValidateOutput(schemaJSON, candidate)
	if err == nil {
		return candidate, false, nil
	}
	if repairFn == nil {
		return nil, false, err
	}

	prompt := BuildRepairMessage(err, candidate, schemaJSON)
	repaired, repairErr := repairFn(ctx, prompt)
	if repairErr != nil {
		return nil, true, fmt.Errorf("schema repair turn failed: %w", repairErr)
	}
	if err2 := ValidateOutput(schemaJSON, repaired); err2 != nil {
		return nil, true, fmt.Errorf("output invalid after 1 repair turn: %w", err2)
	}
	return repaired, true, nil
}

// normalizeOpenAPINullable translates OpenAPI v3.0 "nullable: true" into
// standard JSON Schema type unions so jsonschema/v6 validates them accurately.
func normalizeOpenAPINullable(node any) any {
	switch typed := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			if k == "nullable" {
				continue
			}
			out[k] = normalizeOpenAPINullable(v)
		}
		if nullable, ok := typed["nullable"].(bool); ok && nullable {
			if t, hasType := out["type"]; hasType {
				switch tv := t.(type) {
				case string:
					if tv != "null" {
						out["type"] = []any{tv, "null"}
					}
				case []any:
					hasNull := false
					for _, item := range tv {
						if s, ok := item.(string); ok && s == "null" {
							hasNull = true
							break
						}
					}
					if !hasNull {
						out["type"] = append(tv, "null")
					}
				}
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = normalizeOpenAPINullable(v)
		}
		return out
	default:
		return node
	}
}

func enforceStrictObjects(node any) any {
	switch typed := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[k] = enforceStrictObjects(v)
		}
		if isObjectType(out["type"]) {
			if _, exists := out["additionalProperties"]; !exists {
				out["additionalProperties"] = false
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = enforceStrictObjects(v)
		}
		return out
	default:
		return node
	}
}

func isObjectType(v any) bool {
	switch t := v.(type) {
	case string:
		return t == "object"
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s == "object" {
				return true
			}
		}
	}
	return false
}
