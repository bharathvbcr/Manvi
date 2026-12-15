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
