package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// Regression: the shared validator used to skip the additionalProperties
// check entirely whenever patternProperties was present, so a key that
// matched neither a declared property nor any pattern slipped through an
// additionalProperties:false schema. Before the validators were unified the
// live path refused every undeclared key.
func TestValidateToolArgumentsPatternPropertiesStillRefusesUnmatchedKeys(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {"mode": {"type": "string"}},
		"patternProperties": {"^x-": {"type": "string"}},
		"additionalProperties": false
	}`)

	if err := ValidateToolArguments(schema, map[string]any{"mode": "fast", "x-custom": "ok"}); err != nil {
		t.Fatalf("declared and pattern-matched keys unexpectedly rejected: %v", err)
	}

	err := ValidateToolArguments(schema, map[string]any{"mode": "fast", "bogus": "nope"})
	if err == nil {
		t.Fatal("key matching no property and no patternProperties pattern was accepted under additionalProperties:false")
	}
	if !strings.Contains(err.Error(), `unknown field "bogus" (allowed: mode)`) {
		t.Errorf("error = %q, want unknown field \"bogus\" (allowed: mode)", err.Error())
	}

	nested := json.RawMessage(`{
		"type": "object",
		"properties": {
			"labels": {
				"type": "object",
				"patternProperties": {"^[a-z]+$": {"type": "string"}},
				"additionalProperties": false
			}
		}
	}`)
	if err := ValidateToolArguments(nested, map[string]any{"labels": map[string]any{"env": "prod"}}); err != nil {
		t.Fatalf("nested pattern-matched key unexpectedly rejected: %v", err)
	}
	err = ValidateToolArguments(nested, map[string]any{"labels": map[string]any{"Env-1": "prod"}})
	if err == nil {
		t.Fatal("nested key matching no pattern was accepted under additionalProperties:false")
	}
	if !strings.Contains(err.Error(), `labels: unknown field "Env-1"`) {
		t.Errorf("error = %q, want labels: unknown field \"Env-1\"", err.Error())
	}
}

// An additionalProperties subschema applies to keys no pattern matches, and
// does not apply to keys a pattern does match.
func TestValidateToolArgumentsPatternPropertiesAdditionalSchemaAppliesToUnmatched(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"patternProperties": {"^n_": {}},
		"additionalProperties": {"type": "string"}
	}`)
	if err := ValidateToolArguments(schema, map[string]any{"n_count": float64(3)}); err != nil {
		t.Fatalf("pattern-matched key was checked against additionalProperties: %v", err)
	}
	if err := ValidateToolArguments(schema, map[string]any{"other": float64(3)}); err == nil {
		t.Fatal("unmatched key escaped the additionalProperties subschema")
	}
}

// A pattern Go's regexp cannot compile is treated as possibly matching, so the
// client never refuses a call the server's ECMA-262 engine would accept.
func TestValidateToolArgumentsUncompilablePatternIsLenient(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"patternProperties": {"^(?=x)": {}},
		"additionalProperties": false
	}`)
	if err := ValidateToolArguments(schema, map[string]any{"anything": "ok"}); err != nil {
		t.Fatalf("uncompilable pattern caused a client-side refusal: %v", err)
	}
}
