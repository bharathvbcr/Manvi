package mcp

import (
	"encoding/json"
	"testing"
)

// Integer bounds in a schema are decoded as float64. A bound beyond the int
// range must saturate rather than wrap, so a huge upper bound never refuses
// and a huge lower bound always refuses.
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
		{"maxLength -1e300 refuses", `{"type":"string","maxLength":-1e300}`, "", false},
		{"minLength -1e300 accepts", `{"type":"string","minLength":-1e300}`, "", true},
		{"small maxLength refuses", `{"type":"string","maxLength":2}`, "abc", false},
		{"small maxLength accepts", `{"type":"string","maxLength":3}`, "abc", true},
		{"small minItems refuses", `{"type":"array","minItems":2}`, []any{"x"}, false},
		{"small minItems accepts", `{"type":"array","minItems":1}`, []any{"x"}, true},
		{"non-integral maxLength ignored", `{"type":"string","maxLength":1.5}`, "abc", true},
		{"non-integral minItems ignored", `{"type":"array","minItems":2.5}`, []any{"x"}, true},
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

func TestAsJSONIntSaturates(t *testing.T) {
	const maxInt = int(^uint(0) >> 1)
	const minInt = -maxInt - 1
	if got, ok := asJSONInt(1e300); !ok || got != maxInt {
		t.Fatalf("asJSONInt(1e300) = %d, %v; want %d, true", got, ok, maxInt)
	}
	if got, ok := asJSONInt(-1e300); !ok || got != minInt {
		t.Fatalf("asJSONInt(-1e300) = %d, %v; want %d, true", got, ok, minInt)
	}
	if got, ok := asJSONInt(float64(42)); !ok || got != 42 {
		t.Fatalf("asJSONInt(42) = %d, %v", got, ok)
	}
}
