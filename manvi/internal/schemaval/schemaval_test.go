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

func TestCompiledSchemaNormalize(t *testing.T) {
	cs, err := CompileInputSchema("norm_tool", json.RawMessage(`{
		"$defs": {
			"nested": {
				"type": "object",
				"properties": {
					"count": {"type": "integer"},
					"note": {"type": "string"}
				},
				"additionalProperties": false
			}
		},
		"type": "object",
		"required": ["req_str"],
		"additionalProperties": false,
		"properties": {
			"req_str": {"type": "string"},
			"opt_str": {"type": "string"},
			"nullable_str": {"type": ["string", "null"]},
			"anyof_null": {"anyOf": [{"type": "string"}, {"type": "null"}]},
			"int_val": {"type": "integer"},
			"num_val": {"type": "number"},
			"bool_val": {"type": "boolean"},
			"str_or_int": {"type": ["string", "integer"]},
			"oneof_scalar": {"oneOf": [{"type": "integer"}, {"type": "boolean"}]},
			"nested": {"$ref": "#/$defs/nested"},
			"items": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"n": {"type": "integer"},
						"opt": {"type": "string"}
					},
					"additionalProperties": false
				}
			},
			"nums": {
				"type": "array",
				"items": {"type": "integer"}
			}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("strips optional nulls and coerces exact scalars recursively", func(t *testing.T) {
		val, err := DecodeStrictArguments(json.RawMessage(`{
			"req_str": "hello",
			"opt_str": null,
			"nullable_str": null,
			"anyof_null": null,
			"int_val": " 9007199254740993 ",
			"num_val": " -3.25 ",
			"bool_val": " true ",
			"str_or_int": "42",
			"nested": {"count": "7", "note": null},
			"items": [{"n": "10", "opt": null}],
			"nums": ["1", "2", "3"]
		}`))
		if err != nil {
			t.Fatal(err)
		}
		norm, changed := cs.Normalize(val)
		if !changed {
			t.Fatal("expected changed=true")
		}
		if err := cs.Validate(norm); err != nil {
			t.Fatalf("normalized value failed validation: %v", err)
		}
		m, ok := norm.(map[string]any)
		if !ok {
			t.Fatalf("norm = %T, want map[string]any", norm)
		}
		if _, exists := m["opt_str"]; exists {
			t.Errorf("opt_str should have been stripped, got %#v", m["opt_str"])
		}
		if v, exists := m["nullable_str"]; !exists || v != nil {
			t.Errorf("nullable_str should remain nil, got exists=%v v=%#v", exists, v)
		}
		if v, exists := m["anyof_null"]; !exists || v != nil {
			t.Errorf("anyof_null should remain nil, got exists=%v v=%#v", exists, v)
		}
		if m["int_val"] != json.Number("9007199254740993") {
			t.Errorf("int_val = %#v (%T), want json.Number(\"9007199254740993\")", m["int_val"], m["int_val"])
		}
		if m["num_val"] != json.Number("-3.25") {
			t.Errorf("num_val = %#v (%T), want json.Number(\"-3.25\")", m["num_val"], m["num_val"])
		}
		if m["bool_val"] != true {
			t.Errorf("bool_val = %#v, want true", m["bool_val"])
		}
		if m["str_or_int"] != "42" {
			t.Errorf("str_or_int should NOT be coerced when string is allowed, got %#v", m["str_or_int"])
		}
		nested, ok := m["nested"].(map[string]any)
		if !ok {
			t.Fatalf("nested = %T, want map[string]any", m["nested"])
		}
		if _, exists := nested["note"]; exists {
			t.Errorf("nested.note should have been stripped")
		}
		if nested["count"] != json.Number("7") {
			t.Errorf("nested.count = %#v, want 7", nested["count"])
		}
		items, ok := m["items"].([]any)
		if !ok {
			t.Fatalf("items = %T, want []any", m["items"])
		}
		item0, ok := items[0].(map[string]any)
		if !ok {
			t.Fatalf("items[0] = %T, want map[string]any", items[0])
		}
		if item0["n"] != json.Number("10") {
			t.Errorf("items[0].n = %#v, want 10", item0["n"])
		}
		if _, exists := item0["opt"]; exists {
			t.Errorf("items[0].opt should have been stripped")
		}
		nums, ok := m["nums"].([]any)
		if !ok {
			t.Fatalf("nums = %T, want []any", m["nums"])
		}
		if nums[0] != json.Number("1") || nums[2] != json.Number("3") {
			t.Errorf("nums = %#v, want [1,2,3]", nums)
		}
	})

	t.Run("preserves required nulls, invalid scalars, unknown keys, and ambiguous combinators", func(t *testing.T) {
		badCases := []struct {
			name string
			raw  string
		}{
			{"required null", `{"req_str": null}`},
			{"boolean yes", `{"req_str": "ok", "bool_val": "yes"}`},
			{"boolean 1", `{"req_str": "ok", "bool_val": "1"}`},
			{"boolean TRUE", `{"req_str": "ok", "bool_val": "TRUE"}`},
			{"partial integer", `{"req_str": "ok", "int_val": "42px"}`},
			{"float string for integer", `{"req_str": "ok", "int_val": "3.5"}`},
			{"non-numeric number", `{"req_str": "ok", "num_val": "abc"}`},
			{"unknown null key", `{"req_str": "ok", "bogus": null}`},
			{"ambiguous oneOf scalar", `{"req_str": "ok", "oneof_scalar": "42"}`},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				val, err := DecodeStrictArguments(json.RawMessage(tc.raw))
				if err != nil {
					t.Fatal(err)
				}
				norm, changed := cs.Normalize(val)
				if changed {
					t.Errorf("%s: expected changed=false, got norm=%#v", tc.name, norm)
				}
				if err := cs.Validate(norm); err == nil {
					t.Errorf("%s: expected validation error, got nil", tc.name)
				}
			})
		}
	})
}

func TestParseExactInt64(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"-0", 0},
		{"42", 42},
		{"-7", -7},
		{"9223372036854775807", 9223372036854775807},
	}
	for _, tc := range valid {
		got, ok := ParseExactInt64(tc.in)
		if !ok || got != tc.want {
			t.Errorf("ParseExactInt64(%q) = (%d, %v), want (%d, true)", tc.in, got, ok, tc.want)
		}
	}
	for _, invalid := range []string{"", "-", "+1", "01", " 2 ", "1.5", "1e2", "abc"} {
		if got, ok := ParseExactInt64(invalid); ok {
			t.Errorf("ParseExactInt64(%q) = (%d, true), want (_, false)", invalid, got)
		}
	}
}

func TestCompiledSchemaNormalizePreservesNullsUnderObjectConstraints(t *testing.T) {
	cases := []struct {
		name     string
		schema   string
		raw      string
		wantKeys []string
	}{
		{
			name: "anyOf on object preserves null",
			schema: `{
				"type": "object",
				"properties": {
					"a": {"type": "string"},
					"b": {"type": "string"}
				},
				"anyOf": [
					{"required": ["a"]},
					{"required": ["b"]}
				]
			}`,
			raw:      `{"a": null}`,
			wantKeys: []string{"a"},
		},
		{
			name: "oneOf on object preserves null",
			schema: `{
				"type": "object",
				"properties": {
					"a": {"type": "string"},
					"b": {"type": "string"}
				},
				"oneOf": [
					{"required": ["a"]},
					{"required": ["b"]}
				]
			}`,
			raw:      `{"a": null}`,
			wantKeys: []string{"a"},
		},
		{
			name: "not on object preserves null",
			schema: `{
				"type": "object",
				"properties": {
					"a": {"type": "string"}
				},
				"not": {"required": ["a"]}
			}`,
			raw:      `{"a": null}`,
			wantKeys: []string{"a"},
		},
		{
			name: "if/then/else on object preserves null",
			schema: `{
				"type": "object",
				"properties": {
					"mode": {"type": "string"},
					"target": {"type": "string"}
				},
				"if": {"properties": {"mode": {"const": "strict"}}},
				"then": {"required": ["target"]}
			}`,
			raw:      `{"mode": "strict", "target": null}`,
			wantKeys: []string{"mode", "target"},
		},
		{
			name: "dependentRequired on object preserves null",
			schema: `{
				"type": "object",
				"properties": {
					"credit_card": {"type": "string"},
					"billing_address": {"type": "string"}
				},
				"dependentRequired": {
					"credit_card": ["billing_address"]
				}
			}`,
			raw:      `{"credit_card": null}`,
			wantKeys: []string{"credit_card"},
		},
		{
			name: "minProperties preserves single null",
			schema: `{
				"type": "object",
				"minProperties": 1,
				"properties": {
					"a": {"type": "string"}
				}
			}`,
			raw:      `{"a": null}`,
			wantKeys: []string{"a"},
		},
		{
			name: "minProperties preserves all nulls deterministically when stripping drops below bound",
			schema: `{
				"type": "object",
				"minProperties": 1,
				"properties": {
					"a": {"type": "string"},
					"b": {"type": "string"}
				}
			}`,
			raw:      `{"a": null, "b": null}`,
			wantKeys: []string{"a", "b"},
		},
		{
			name: "allOf propagates minProperties and combinators",
			schema: `{
				"type": "object",
				"properties": {
					"a": {"type": "string"}
				},
				"allOf": [
					{"minProperties": 1}
				]
			}`,
			raw:      `{"a": null}`,
			wantKeys: []string{"a"},
		},
		{
			name: "allOf propagates dependentRequired",
			schema: `{
				"type": "object",
				"properties": {
					"a": {"type": "string"},
					"b": {"type": "string"}
				},
				"allOf": [
					{"dependentRequired": {"a": ["b"]}}
				]
			}`,
			raw:      `{"a": null}`,
			wantKeys: []string{"a"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := CompileInputSchema("constrained_tool", json.RawMessage(tc.schema))
			if err != nil {
				t.Fatalf("CompileInputSchema failed: %v", err)
			}
			val, err := DecodeStrictArguments(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("DecodeStrictArguments failed: %v", err)
			}
			norm, changed := cs.Normalize(val)
			if changed {
				t.Errorf("expected changed=false, got changed=true norm=%#v", norm)
			}
			m, ok := norm.(map[string]any)
			if !ok {
				t.Fatalf("norm = %T, want map[string]any", norm)
			}
			for _, k := range tc.wantKeys {
				if _, exists := m[k]; !exists {
					t.Errorf("expected key %q to be preserved, got %#v", k, m)
				}
			}
			if err := cs.Validate(norm); err == nil {
				t.Errorf("expected validation error for preserved null, got nil")
			}
		})
	}

	t.Run("minProperties still strips optional null when remaining keys satisfy bound", func(t *testing.T) {
		cs, err := CompileInputSchema("min_props_ok", json.RawMessage(`{
			"type": "object",
			"minProperties": 1,
			"properties": {
				"a": {"type": "string"},
				"b": {"type": "string"}
			}
		}`))
		if err != nil {
			t.Fatal(err)
		}
		val, err := DecodeStrictArguments(json.RawMessage(`{"a": "ok", "b": null}`))
		if err != nil {
			t.Fatal(err)
		}
		norm, changed := cs.Normalize(val)
		if !changed {
			t.Fatalf("expected changed=true, got false")
		}
		if err := cs.Validate(norm); err != nil {
			t.Fatalf("normalized value failed validation: %v", err)
		}
		m := norm.(map[string]any)
		if _, exists := m["b"]; exists {
			t.Errorf("expected b to be stripped, got %#v", m)
		}
	})

	t.Run("non-null scalar coercion still runs when null stripping is disabled", func(t *testing.T) {
		cs, err := CompileInputSchema("coerce_with_oneof", json.RawMessage(`{
			"type": "object",
			"properties": {
				"count": {"type": "integer"},
				"note": {"type": "string"}
			},
			"oneOf": [
				{"required": ["count"]},
				{"required": ["note"]}
			]
		}`))
		if err != nil {
			t.Fatal(err)
		}
		val, err := DecodeStrictArguments(json.RawMessage(`{"count": "42", "note": null}`))
		if err != nil {
			t.Fatal(err)
		}
		norm, changed := cs.Normalize(val)
		if !changed {
			t.Fatalf("expected changed=true for count coercion")
		}
		m := norm.(map[string]any)
		if m["count"] != json.Number("42") {
			t.Errorf("count = %#v, want json.Number(\"42\")", m["count"])
		}
		if v, exists := m["note"]; !exists || v != nil {
			t.Errorf("note should remain nil, got exists=%v v=%#v", exists, v)
		}
	})
}

func TestCoerceScalarStringCapsExponentExpansion(t *testing.T) {
	cs, err := CompileInputSchema("num_cap_tool", json.RawMessage(`{
		"type": "object",
		"properties": {
			"int_only": {"type": "integer"},
			"int_or_num": {"type": ["integer", "number"]},
			"num_only": {"type": "number"}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("coerces small scientific notation and large exact int64", func(t *testing.T) {
		val, err := DecodeStrictArguments(json.RawMessage(`{
			"int_only": "1e2",
			"int_or_num": "9007199254740993"
		}`))
		if err != nil {
			t.Fatal(err)
		}
		norm, changed := cs.Normalize(val)
		if !changed {
			t.Fatal("expected changed=true")
		}
		if err := cs.Validate(norm); err != nil {
			t.Fatalf("normalized value failed validation: %v", err)
		}
		m := norm.(map[string]any)
		if m["int_only"] != json.Number("100") {
			t.Errorf("int_only = %#v, want json.Number(\"100\")", m["int_only"])
		}
		if m["int_or_num"] != json.Number("9007199254740993") {
			t.Errorf("int_or_num = %#v, want json.Number(\"9007199254740993\")", m["int_or_num"])
		}
	})

	t.Run("rejects huge exponent expansion for integer-only schema", func(t *testing.T) {
		for _, rawVal := range []string{
			"1e10000",
			"1e31",
			"1000000000000000000000000000000000000000e30",
			strings.Repeat("9", 65),
		} {
			t.Run(rawVal, func(t *testing.T) {
				val := map[string]any{"int_only": rawVal}
				norm, changed := cs.Normalize(val)
				if changed {
					t.Errorf("expected changed=false for %q, got norm=%#v", rawVal, norm)
				}
				m := norm.(map[string]any)
				if m["int_only"] != rawVal {
					t.Errorf("int_only = %#v, want original string %q", m["int_only"], rawVal)
				}
			})
		}
	})

	t.Run("keeps unexpanded json.Number when number type is also allowed", func(t *testing.T) {
		val := map[string]any{
			"int_or_num": "1e10000",
			"num_only":   "1e10000",
		}
		norm, changed := cs.Normalize(val)
		if !changed {
			t.Fatal("expected changed=true")
		}
		m := norm.(map[string]any)
		if m["int_or_num"] != json.Number("1e10000") {
			t.Errorf("int_or_num = %#v, want unexpanded json.Number(\"1e10000\")", m["int_or_num"])
		}
		if m["num_only"] != json.Number("1e10000") {
			t.Errorf("num_only = %#v, want unexpanded json.Number(\"1e10000\")", m["num_only"])
		}
	})
}
