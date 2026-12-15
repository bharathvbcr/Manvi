package tools

import (
	"context"

	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
)

// validateToolArgs validates call.Arguments against t's compiled schema.
// Returns nil when valid (or when t has no compiled schema).
// Always leaves Result.Blocked false and Result.Rule empty.
func validateToolArgs(ctx context.Context, t Tool, call Call) *Result {
	if t.compiled == nil {
		return nil
	}
	val, err := schemaval.DecodeStrictArguments(call.Arguments)
	if err != nil {
		res := Errorf("invalid arguments for %s: %s. No action was taken.", t.Schema.Name, err.Error())
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
		}
		return &res
	}
	if err := t.compiled.Validate(val); err != nil {
		res := Errorf("%s", schemaval.FormatValidationError(t.Schema.Name, t.compiled, err))
		if t.OnValidationError != nil {
			res = t.OnValidationError(ctx, call, res)
		}
		return &res
	}
	return nil
}
