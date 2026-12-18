package schemaval

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPCorpusThirdPartySchemas(t *testing.T) {
	cases := []struct {
		name        string
		schema      string
		validArgs   string
		invalidArgs string
		wantErrSub  string
	}{
		{
			name: "github_create_issue_with_unknown_format_and_metadata",
			schema: `{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"title": "Create Issue",
				"description": "Creates a GitHub issue",
				"type": "object",
				"required": ["owner", "repo", "title"],
				"additionalProperties": false,
				"properties": {
					"owner": {"type": "string", "minLength": 1, "maxLength": 100},
					"repo": {"type": "string", "minLength": 1},
					"title": {"type": "string", "minLength": 1},
					"body": {"type": "string", "default": ""},
					"due_on": {"type": "string", "format": "date-time"},
					"labels": {
						"type": "array",
						"minItems": 1,
						"maxItems": 5,
						"uniqueItems": true,
						"items": {"type": "string"}
					}
				}
			}`,
			validArgs:   `{"owner":"octocat","repo":"hello","title":"Bug","due_on":"not-checked-format","labels":["bug","p1"]}`,
			invalidArgs: `{"owner":"octocat","repo":"hello"}`,
			wantErrSub:  `missing required field "title"`,
		},
		{
			name: "local_defs_ref_and_nested_object",
			schema: `{
				"$defs": {
					"filter": {
						"type": "object",
						"required": ["field", "op"],
						"additionalProperties": false,
						"properties": {
							"field": {"type": "string", "minLength": 1},
							"op": {"type": "string", "enum": ["eq", "neq", "gt", "lt"]},
							"value": {"type": ["string", "number", "boolean", "null"]}
						}
					}
				},
				"type": "object",
				"required": ["filters"],
				"properties": {
					"filters": {
						"type": "array",
						"items": {"$ref": "#/$defs/filter"}
					}
				}
			}`,
			validArgs:   `{"filters":[{"field":"status","op":"eq","value":"open"}]}`,
			invalidArgs: `{"filters":[{"field":"status","op":"like"}]}`,
			wantErrSub:  `must be one of`,
		},
		{
			name: "numeric_bounds_and_exclusive_bounds",
			schema: `{
				"type": "object",
				"properties": {
					"limit": {"type": "integer", "minimum": 1, "maximum": 100},
					"temperature": {"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 2},
					"step": {"type": "integer", "multipleOf": 5}
				}
			}`,
			validArgs:   `{"limit":50,"temperature":0.7,"step":15}`,
			invalidArgs: `{"limit":50,"temperature":0,"step":15}`,
			wantErrSub:  `must be > 0`,
		},
		{
			name: "anyOf_oneOf_allOf_not_combinators",
			schema: `{
				"type": "object",
				"required": ["target"],
				"properties": {
					"target": {
						"oneOf": [
							{"type": "string", "pattern": "^[0-9a-f]{7,40}$"},
							{"type": "integer", "minimum": 1}
						]
					},
					"mode": {
						"allOf": [
							{"type": "string"},
							{"not": {"const": "forbidden"}}
						]
					}
				}
			}`,
			validArgs:   `{"target":"deadbeef","mode":"safe"}`,
			invalidArgs: `{"target":"not-a-sha","mode":"forbidden"}`,
			wantErrSub:  `invalid arguments`,
		},
		{
			name: "boolean_schemas_true_and_false",
			schema: `{
				"type": "object",
				"properties": {
					"any": true,
					"never": false
				}
			}`,
			validArgs:   `{"any":{"nested":[1,2,3]}}`,
			invalidArgs: `{"never":"x"}`,
			wantErrSub:  `false schema`,
		},
		{
			name: "patternProperties_and_property_counts",
			schema: `{
				"type": "object",
				"minProperties": 1,
				"maxProperties": 2,
				"patternProperties": {
					"^X-": {"type": "string"}
				},
				"additionalProperties": false
			}`,
			validArgs:   `{"X-Trace":"abc"}`,
			invalidArgs: `{"X-Trace":123}`,
			wantErrSub:  `must be string`,
		},
		{
			name: "recursive_local_ref",
			schema: `{
				"$defs": {
					"node": {
						"type": "object",
						"required": ["id"],
						"properties": {
							"id": {"type": "string"},
							"child": {"$ref": "#/$defs/node"}
						}
					}
				},
				"$ref": "#/$defs/node"
			}`,
			validArgs:   `{"id":"root","child":{"id":"leaf"}}`,
			invalidArgs: `{"id":"root","child":{"id":42}}`,
			wantErrSub:  `must be string`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := CompileInputSchema(tc.name, json.RawMessage(tc.schema))
			if err != nil {
				t.Fatalf("CompileInputSchema(%s): %v", tc.name, err)
			}
			validVal, err := DecodeStrictArguments(json.RawMessage(tc.validArgs))
			if err != nil {
				t.Fatalf("DecodeStrictArguments(valid): %v", err)
			}
			if err := cs.Validate(validVal); err != nil {
				t.Fatalf("expected valid args to pass, got: %v", err)
			}
			invalidVal, err := DecodeStrictArguments(json.RawMessage(tc.invalidArgs))
			if err != nil {
				t.Fatalf("DecodeStrictArguments(invalid): %v", err)
			}
			valErr := cs.Validate(invalidVal)
			if valErr == nil {
				t.Fatalf("expected invalid args to fail validation")
			}
			formatted := FormatValidationError(tc.name, cs, valErr)
			if strings.Contains(formatted, "\n") {
				t.Errorf("formatted error must be single-line, got %q", formatted)
			}
			if !strings.Contains(formatted, tc.wantErrSub) {
				t.Errorf("formatted error %q missing substring %q", formatted, tc.wantErrSub)
			}
		})
	}
}

func TestRejectExternalAndRelativeRefs(t *testing.T) {
	refs := []string{
		"https://example.com/a.json",
		"http://localhost:8080/schema.json",
		"file:///etc/hosts",
		"other.json#/$defs/foo",
		"urn:example:schema",
	}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			raw := `{"type":"object","properties":{"x":{"$ref":"` + ref + `"}}}`
			cs, err := CompileInputSchema("ext", json.RawMessage(raw))
			if err == nil || cs != nil {
				t.Fatalf("expected compile error for ref %q, got cs=%v err=%v", ref, cs, err)
			}
		})
	}
}

func FuzzCompileAndValidate(f *testing.F) {
	f.Add([]byte(`{"type":"object","required":["a"],"properties":{"a":{"type":"string"}}}`), []byte(`{"a":"ok"}`))
	f.Add([]byte(`{"type":"object","additionalProperties":false,"properties":{"n":{"type":"integer","minimum":0}}}`), []byte(`{"n":5}`))
	f.Add([]byte(`{"$defs":{"x":{"type":"boolean"}},"$ref":"#/$defs/x"}`), []byte(`true`))
	f.Fuzz(func(t *testing.T, schemaBytes, inputBytes []byte) {
		cs, err := CompileInputSchema("fuzz", json.RawMessage(schemaBytes))
		if err != nil {
			return
		}
		v, err := DecodeStrictJSONValue(json.RawMessage(inputBytes))
		if err != nil {
			return
		}
		if valErr := cs.Validate(v); valErr != nil {
			msg := FormatValidationError("fuzz", cs, valErr)
			if strings.Contains(msg, "\n") {
				t.Fatalf("FormatValidationError returned multiline string: %q", msg)
			}
		}
	})
}
