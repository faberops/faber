package engine

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/faberops/faber/internal/engine/schema"
)

// SubmitResultToolName is the forced tool name used on multi-step tool runs to
// collect strictly validated structured output.
const SubmitResultToolName = schema.SubmitResultToolName

// SchemaValidator holds a compiled OpenAPI v3 or JSON Schema validator.
type SchemaValidator = schema.Validator

// RepairFunc requests one repaired JSON output from the model.
type RepairFunc = schema.RepairFunc

// StrictSchema holds a compiled and strict-normalized JSON Schema document
// ready for input validation, output validation, and provider response_format
// enforcement.
type StrictSchema struct {
	raw       json.RawMessage
	validator *schema.Validator
}

// NewStrictSchema compiles schemaJSON and normalizes object nodes to enforce
// strict provider response_format semantics (additionalProperties: false and
// OpenAPI v3 nullable translation).
func NewStrictSchema(schemaJSON []byte) (*StrictSchema, error) {
	strictRaw, err := schema.NormalizeStrictSchema(schemaJSON)
	if err != nil {
		return nil, err
	}
	v, err := schema.Compile(strictRaw)
	if err != nil {
		return nil, err
	}
	return &StrictSchema{
		raw:       strictRaw,
		validator: v,
	}, nil
}

// Bytes returns a copy of the strict-normalized JSON Schema bytes.
func (s *StrictSchema) Bytes() []byte {
	if s == nil || len(s.raw) == 0 {
		return nil
	}
	out := make([]byte, len(s.raw))
	copy(out, s.raw)
	return out
}

// RawMessage returns a copy of the strict-normalized schema as json.RawMessage.
func (s *StrictSchema) RawMessage() json.RawMessage {
	return json.RawMessage(s.Bytes())
}

// Validate verifies payload against the compiled strict schema.
func (s *StrictSchema) Validate(payload []byte) error {
	if s == nil || s.validator == nil {
		return errors.New("engine: strict schema is nil")
	}
	return s.validator.Validate(payload)
}

// ResponseFormat builds a native strict json_schema ResponseFormat for
// toolless LLM calls.
func (s *StrictSchema) ResponseFormat(name string) (*ResponseFormat, error) {
	if s == nil {
		return nil, errors.New("engine: strict schema is nil")
	}
	return schema.BuildResponseFormat(name, s.raw)
}

// CompileSchema compiles an OpenAPI v3 or JSON Schema document into a reusable
// SchemaValidator.
func CompileSchema(schemaJSON []byte) (*SchemaValidator, error) {
	return schema.Compile(schemaJSON)
}

// NormalizeStrictSchema prepares a JSON Schema for strict provider enforcement.
func NormalizeStrictSchema(schemaJSON []byte) (json.RawMessage, error) {
	return schema.NormalizeStrictSchema(schemaJSON)
}

// ValidateInput validates structured input JSON against schemaJSON.
func ValidateInput(schemaJSON, inputJSON []byte) error {
	return schema.ValidateInput(schemaJSON, inputJSON)
}

// ValidateOutput validates structured output JSON against schemaJSON.
func ValidateOutput(schemaJSON, outputJSON []byte) error {
	return schema.ValidateOutput(schemaJSON, outputJSON)
}

// ValidateOrRepair validates candidate against schemaJSON and invokes repairFn
// at most once when validation fails.
func ValidateOrRepair(ctx context.Context, schemaJSON, candidate []byte, repairFn RepairFunc) ([]byte, bool, error) {
	return schema.ValidateOrRepair(ctx, schemaJSON, candidate, repairFn)
}
