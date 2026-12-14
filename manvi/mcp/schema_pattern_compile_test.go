package mcp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// Regression: the validator compiled every patternProperties pattern on every
// object it visited, before checking whether any key needed it, and cached
// nothing. An array whose items schema carries patternProperties recompiled
// the server's patterns once per element, synchronously and before approval.
// Patterns are now compiled only when a key has to be decided, and at most
// once per ValidateToolArguments call.
func TestValidateToolArgumentsCompilesPatternPropertiesOncePerCall(t *testing.T) {
	alts := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		alts = append(alts, fmt.Sprintf("k%03d[a-z]+", i))
	}
	pattern := "^(?:" + strings.Join(alts, "|") + ")$"
	schemaJSON, err := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"xs": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"patternProperties":    map[string]any{pattern: map[string]any{"type": "string"}},
					"additionalProperties": false,
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(schemaJSON)

	argsWith := func(n int) map[string]any {
		xs := make([]any, n)
		for i := range xs {
			// One key the pattern must decide, so a compile is needed at
			// least once per call.
			xs[i] = map[string]any{"k007abc": "v"}
		}
		return map[string]any{"xs": xs}
	}
	one, many := argsWith(1), argsWith(201)
	if err := ValidateToolArguments(schema, many); err != nil {
		t.Fatalf("pattern-matched keys unexpectedly rejected: %v", err)
	}
	if err := ValidateToolArguments(schema, map[string]any{"xs": []any{map[string]any{"bogus": "v"}}}); err == nil {
		t.Fatal("key matching no pattern accepted under additionalProperties:false")
	}

	compileAllocs := testing.AllocsPerRun(5, func() {
		if _, err := regexp.Compile(pattern); err != nil {
			t.Fatal(err)
		}
	})
	allocsOne := testing.AllocsPerRun(5, func() { _ = ValidateToolArguments(schema, one) })
	allocsMany := testing.AllocsPerRun(5, func() { _ = ValidateToolArguments(schema, many) })
	perElement := (allocsMany - allocsOne) / 200
	if perElement >= compileAllocs/2 {
		t.Errorf("each extra array element costs %.0f allocations, against %.0f for one compile of the pattern: "+
			"patterns are being recompiled per object", perElement, compileAllocs)
	}
}

// Objects that need no pattern decision (no additionalProperties, or every key
// declared) never compile a pattern, not even an uncompilable one.
func TestValidateToolArgumentsSkipsPatternCompileWhenNotNeeded(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {"mode": {"type": "string"}},
		"patternProperties": {"^x-": {"type": "string"}, "(?=bad)": {}},
		"additionalProperties": false
	}`)
	if err := ValidateToolArguments(schema, map[string]any{"mode": "fast"}); err != nil {
		t.Fatalf("declared key rejected: %v", err)
	}
	if err := ValidateToolArguments(schema, map[string]any{"anything": "x"}); err != nil {
		t.Fatalf("uncompilable pattern must stay lenient: %v", err)
	}
}
