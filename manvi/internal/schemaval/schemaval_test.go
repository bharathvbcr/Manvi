package schemaval

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompileInputSchemaRejectsExternalRefs(t *testing.T) {
	cases := []struct {
		name   string
		schema string
	}{
		{"https ref", `{"type":"object","properties":{"x":{"$ref":"https://example.com/schema.json"}}}`},
		{"http ref", `{"type":"object","properties":{"x":{"$ref":"http://example.com/schema.json"}}}`},
		{"file ref", `{"type":"object","properties":{"x":{"$ref":"file:///etc/passwd"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := CompileInputSchema("ext_ref_tool", json.RawMessage(tc.schema))
			if err == nil || cs != nil {
				t.Fatalf("expected compile error for %s, got cs=%v err=%v", tc.name, cs, err)
			}
		})
	}
}

func TestCompileAndFormatMultiErrorWithAllowedKeysAndEnums(t *testing.T) {
	cs, err := CompileInputSchema("demo/tool", json.RawMessage(`{
		"$defs": {
			"slug": {"type": "string", "pattern": "^[a-z][a-z0-9-]*$"}
		},
		"type": "object",
		"required": ["name", "mode"],
		"additionalProperties": false,
		"properties": {
			"name": {"$ref": "#/$defs/slug"},
			"mode": {"type": "string", "enum": ["fast", "full"]},
			"count": {"type": "integer", "minimum": 1, "maximum": 10},
			"extra_opt": {"type": "string"}
		}
	}`))
	if err != nil {
		t.Fatalf("CompileInputSchema failed: %v", err)
	}

	args, err := DecodeStrictArguments(json.RawMessage(`{"name":"BAD","mode":"turbo","count":0,"bogus":true}`))
	if err != nil {
		t.Fatalf("DecodeStrictArguments failed: %v", err)
	}
	valErr := cs.Validate(args)
	if valErr == nil {
		t.Fatal("expected validation error, got nil")
	}

	formatted := FormatValidationError("demo/tool", cs, valErr)
	if strings.Contains(formatted, "\n") {
		t.Errorf("formatted error must be single-line, got: %q", formatted)
	}
	for _, want := range []string{
		"invalid arguments for demo/tool:",
		`unknown field "bogus" (allowed: count, extra_opt, mode, name)`,
		`field "mode" must be one of "fast", "full", got "turbo"`,
		`field "count" must be >= 1, got 0`,
		`field "name" must match pattern "^[a-z][a-z0-9-]*$"`,
		"No action was taken.",
	} {
		if !strings.Contains(formatted, want) {
			t.Errorf("formatted error %q missing %q", formatted, want)
		}
	}
}

func TestFormatValidationErrorCapsAtSixReasons(t *testing.T) {
	cs, err := CompileInputSchema("many_fields", json.RawMessage(`{
		"type": "object",
		"properties": {
			"a": {"type": "string"},
			"b": {"type": "string"},
			"c": {"type": "string"},
			"d": {"type": "string"},
			"e": {"type": "string"},
			"f": {"type": "string"},
			"g": {"type": "string"},
			"h": {"type": "string"}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	valErr := cs.Validate(map[string]any{
		"a": 1, "b": 2, "c": 3, "d": 4, "e": 5, "f": 6, "g": 7, "h": 8,
	})
	if valErr == nil {
		t.Fatal("expected validation error")
	}
	formatted := FormatValidationError("many_fields", cs, valErr)
	if !strings.Contains(formatted, "(+2 more)") {
		t.Errorf("expected (+2 more) cap suffix, got: %q", formatted)
	}
}

func TestNormalizeBenignOptionalNullAndStringifiedScalars(t *testing.T) {
	cs, err := CompileInputSchema("norm_tool", json.RawMessage(`{
		"type": "object",
		"required": ["path"],
		"additionalProperties": false,
		"properties": {
			"path": {"type": "string"},
			"opt_str": {"type": "string"},
			"nullable_str": {"type": ["string", "null"]},
			"anyof_nullable_int": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
			"limit": {"type": "integer", "minimum": 1, "maximum": 100},
			"ratio": {"type": "number", "minimum": 0},
			"verbose": {"type": "boolean"},
			"counts": {"type": "array", "items": {"type": "integer"}},
			"nested": {
				"type": "object",
				"required": ["id"],
				"additionalProperties": false,
				"properties": {
					"id": {"type": "integer"},
					"flag": {"type": "boolean"},
					"note": {"type": "string"}
				}
			}
		}
	}`))
	if err != nil {
		t.Fatalf("CompileInputSchema: %v", err)
	}

	raw := json.RawMessage(`{
		"path": "a.go",
		"opt_str": null,
		"nullable_str": null,
		"anyof_nullable_int": "7",
		"limit": "42",
		"ratio": "1.5",
		"verbose": "true",
		"counts": ["1", "-2", "0"],
		"nested": {"id": "9", "flag": "false", "note": null}
	}`)
	val, err := DecodeStrictArguments(raw)
	if err != nil {
		t.Fatalf("DecodeStrictArguments: %v", err)
	}
	norm, changed := cs.Normalize(val)
	if !changed {
		t.Fatal("expected Normalize to report changed=true")
	}
	if err := cs.Validate(norm); err != nil {
		t.Fatalf("Validate after Normalize failed: %v", err)
	}
	obj := norm.(map[string]any)
	if _, exists := obj["opt_str"]; exists {
		t.Errorf("expected optional null opt_str to be stripped")
	}
	if v, exists := obj["nullable_str"]; !exists || v != nil {
		t.Errorf("expected nullable_str to remain nil, got exists=%v val=%v", exists, v)
	}
	if obj["anyof_nullable_int"] != int64(7) {
		t.Errorf("anyof_nullable_int = %T(%v), want int64(7)", obj["anyof_nullable_int"], obj["anyof_nullable_int"])
	}
	if obj["limit"] != int64(42) {
		t.Errorf("limit = %T(%v), want int64(42)", obj["limit"], obj["limit"])
	}
	if obj["ratio"] != float64(1.5) {
		t.Errorf("ratio = %T(%v), want float64(1.5)", obj["ratio"], obj["ratio"])
	}
	if obj["verbose"] != true {
		t.Errorf("verbose = %T(%v), want true", obj["verbose"], obj["verbose"])
	}
	nested := obj["nested"].(map[string]any)
	if _, exists := nested["note"]; exists {
		t.Errorf("expected nested optional null note to be stripped")
	}
	if nested["id"] != int64(9) || nested["flag"] != false {
		t.Errorf("unexpected nested normalized values: %#v", nested)
	}
}

func TestNormalizeKeepsStrictRejectionsAndAmbiguousCombinators(t *testing.T) {
	cs, err := CompileInputSchema("strict_tool", json.RawMessage(`{
		"type": "object",
		"required": ["path"],
		"additionalProperties": false,
		"properties": {
			"path": {"type": "string"},
			"limit": {"type": "integer", "minimum": 1, "maximum": 10},
			"ratio": {"type": "number"},
			"verbose": {"type": "boolean"},
			"mode": {"type": "integer", "enum": [1, 2]},
			"ambig_anyof": {"anyOf": [{"type": "integer"}, {"type": "boolean"}]},
			"ambig_oneof": {"oneOf": [{"type": "integer"}, {"type": "number"}]},
			"str_or_int": {"type": ["string", "integer"]},
			"negated": {"not": {"type": "boolean"}}
		}
	}`))
	if err != nil {
		t.Fatalf("CompileInputSchema: %v", err)
	}

	rejectCases := []struct {
		name string
		raw  string
	}{
		{"required null", `{"path":null}`},
		{"fractional string for integer", `{"path":"a","limit":"1.5"}`},
		{"leading zero integer", `{"path":"a","limit":"01"}`},
		{"whitespace integer", `{"path":"a","limit":" 2 "}`},
		{"non-numeric number", `{"path":"a","ratio":"abc"}`},
		{"NaN number", `{"path":"a","ratio":"NaN"}`},
		{"Inf number", `{"path":"a","ratio":"Inf"}`},
		{"uppercase boolean", `{"path":"a","verbose":"TRUE"}`},
		{"numeric boolean", `{"path":"a","verbose":"1"}`},
		{"range violation after coercion", `{"path":"a","limit":"99"}`},
		{"enum mismatch after coercion", `{"path":"a","mode":"3"}`},
		{"unknown key", `{"path":"a","extra":1}`},
		{"ambiguous anyOf not coerced", `{"path":"a","ambig_anyof":"42"}`},
		{"ambiguous oneOf not coerced", `{"path":"a","ambig_oneof":"42"}`},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			val, err := DecodeStrictArguments(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("DecodeStrictArguments: %v", err)
			}
			norm, _ := cs.Normalize(val)
			if err := cs.Validate(norm); err == nil {
				t.Fatalf("expected validation error for %s (%s), got nil (normalized=%#v)", tc.name, tc.raw, norm)
			}
		})
	}

	// String allowed alongside integer must NOT be coerced away from string.
	val, err := DecodeStrictArguments(json.RawMessage(`{"path":"a","str_or_int":"42","negated":"true"}`))
	if err != nil {
		t.Fatal(err)
	}
	norm, changed := cs.Normalize(val)
	if changed {
		t.Fatalf("expected no coercion for string|integer or not combinator, got %#v", norm)
	}
	obj := norm.(map[string]any)
	if _, ok := obj["str_or_int"].(string); !ok {
		t.Errorf("str_or_int was coerced away from string: %T(%v)", obj["str_or_int"], obj["str_or_int"])
	}
	if _, ok := obj["negated"].(string); !ok {
		t.Errorf("negated was coerced inside not combinator: %T(%v)", obj["negated"], obj["negated"])
	}
}
