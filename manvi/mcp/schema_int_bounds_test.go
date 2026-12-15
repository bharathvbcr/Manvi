package mcp

import (
	"encoding/json"
	"testing"
)

// Valid integer bounds (including large int64 bounds) are enforced by the
// shared jsonschema/v6 engine, while invalid schema bounds (negative or
// non-integral minLength/maxLength/minItems) fail compilation and degrade
// safely without blocking tool calls.
func TestSchemaIntegerBoundsBeyondIntRange(t *testing.T) {
	cases := []struct {
		name   string
		prop   string
		value  any
		accept bool
	}{
		{"maxLength int64 max accepts", `{"type":"string","maxLength":9223372036854775807}`, "abc", true},
		{"maxLength 1e300 accepts", `{"type":"string","maxLength":1e300}`, "abc", true},
		{"maxItems 1e300 accepts", `{"type":"array","maxItems":1e300}`, []any{"x"}, true},
		{"maxItems int64 max accepts", `{"type":"array","maxItems":9223372036854775807}`, []any{"x"}, true},
		{"minLength 1e300 refuses", `{"type":"string","minLength":1e300}`, "abc", false},
		{"minLength int64 max refuses", `{"type":"string","minLength":9223372036854775807}`, "abc", false},
		{"minItems 1e300 refuses", `{"type":"array","minItems":1e300}`, []any{"x"}, false},
		{"minItems int64 max refuses", `{"type":"array","minItems":9223372036854775807}`, []any{"x"}, false},
		{"negative maxLength uncompilable degrades safely", `{"type":"string","maxLength":-1}`, "", true},
		{"negative minLength uncompilable degrades safely", `{"type":"string","minLength":-1}`, "", true},
		{"small maxLength refuses", `{"type":"string","maxLength":2}`, "abc", false},
		{"small maxLength accepts", `{"type":"string","maxLength":3}`, "abc", true},
		{"small minItems refuses", `{"type":"array","minItems":2}`, []any{"x"}, false},
		{"small minItems accepts", `{"type":"array","minItems":1}`, []any{"x"}, true},
		{"non-integral maxLength uncompilable degrades safely", `{"type":"string","maxLength":1.5}`, "abc", true},
		{"non-integral minItems uncompilable degrades safely", `{"type":"array","minItems":2.5}`, []any{"x"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := json.RawMessage(`{"type":"object","properties":{"v":` + tc.prop + `}}`)
			err := ValidateToolArguments(schema, map[string]any{"v": tc.value})
			if tc.accept && err != nil {
				t.Fatalf("expected accept, got %v", err)
			}
			if !tc.accept && err == nil {
				t.Fatalf("expected refusal, got nil")
			}
		})
	}
}
