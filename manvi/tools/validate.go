package tools

import (
	"context"
	"encoding/json"

	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
)

// validateToolArgs decodes, normalizes, and validates call.Arguments against
// t's compiled schema. Returns (normalizedArgs, nil) when valid (or when t has
// no compiled schema). On failure, marks Result.SchemaError true and always
// leaves Result.Blocked false and Result.Rule empty.
func validateToolArgs(ctx context.Context, t Tool, call Call) (json.RawMessage, *Result) {
	if t.compiled == nil {
		return call.Arguments, nil
	}
	val, err := schemaval.DecodeStrictArguments(call.Arguments)
	if err != nil {
		res := Errorf("invalid arguments for %s: %s. No action was taken.", t.Schema.Name, err.Error())
		res.SchemaError = true
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
			res.SchemaError = true
		}
		return call.Arguments, &res
	}
	normalized, changed := t.compiled.Normalize(val)
	if err := t.compiled.Validate(normalized); err != nil {
		res := Errorf("%s", schemaval.FormatValidationError(t.Schema.Name, t.compiled, err))
		res.SchemaError = true
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
			res.SchemaError = true
		}
		return call.Arguments, &res
	}
	if !changed {
		return call.Arguments, nil
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		res := Errorf("invalid arguments for %s: %s. No action was taken.", t.Schema.Name, err.Error())
		res.SchemaError = true
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
			res.SchemaError = true
		}
		return call.Arguments, &res
	}
	return json.RawMessage(raw), nil
}
