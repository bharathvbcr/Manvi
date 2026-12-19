package tools

import (
	"context"
	"encoding/json"

	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
)

// normalizeToolArgs applies benign schema-guided normalization to raw and
// re-marshals it only when a change was made.
func normalizeToolArgs(compiled *schemaval.CompiledSchema, raw json.RawMessage) (json.RawMessage, error) {
	if compiled == nil {
		return raw, nil
	}
	val, err := schemaval.DecodeStrictArguments(raw)
	if err != nil {
		return raw, err
	}
	normVal, changed := compiled.Normalize(val)
	if !changed {
		return raw, nil
	}
	out, err := json.Marshal(normVal)
	if err != nil {
		return raw, err
	}
	return json.RawMessage(out), nil
}

// validateToolArgs normalizes benign argument shapes and validates
// call.Arguments against t's compiled schema.
// Returns (normalizedArgs, nil) when valid (or when t has no compiled schema).
// Always leaves Result.Blocked false and Result.Rule empty, and marks schema
// validation rejections with Result.SchemaValidationError = true.
func validateToolArgs(ctx context.Context, t Tool, call Call) (json.RawMessage, *Result) {
	if t.compiled == nil {
		return call.Arguments, nil
	}
	val, err := schemaval.DecodeStrictArguments(call.Arguments)
	if err != nil {
		res := Errorf("invalid arguments for %s: %s. No action was taken.", t.Schema.Name, err.Error())
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
		}
		res.SchemaValidationError = true
		return call.Arguments, &res
	}
	normVal, changed := t.compiled.Normalize(val)
	if err := t.compiled.Validate(normVal); err != nil {
		res := Errorf("%s", schemaval.FormatValidationError(t.Schema.Name, t.compiled, err))
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
		}
		res.SchemaValidationError = true
		return call.Arguments, &res
	}
	if !changed {
		return call.Arguments, nil
	}
	normalized, err := json.Marshal(normVal)
	if err != nil {
		res := Errorf("invalid arguments for %s: %s. No action was taken.", t.Schema.Name, err.Error())
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
		}
		res.SchemaValidationError = true
		return call.Arguments, &res
	}
	return json.RawMessage(normalized), nil
}
