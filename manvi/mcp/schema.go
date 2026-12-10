package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// ValidateToolArguments checks tool call arguments against a cached JSON Schema
// using only the Go standard library. It validates top-level object type,
// required properties, primitive property types, and additionalProperties: false.
// Advanced JSON Schema Draft 2020-12 keywords (such as $ref, oneOf, anyOf,
// pattern) are intentionally left to the MCP server.
func ValidateToolArguments(schemaRaw json.RawMessage, args map[string]any) error {
	trimmed := bytes.TrimSpace(schemaRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("true")) {
		return nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return fmt.Errorf("tool input schema does not accept any arguments")
	}
	if trimmed[0] != '{' {
		return nil
	}

	var schema struct {
		Type                 json.RawMessage            `json:"type"`
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
		AdditionalProperties json.RawMessage            `json:"additionalProperties"`
	}
	if err := json.Unmarshal(trimmed, &schema); err != nil {
		return nil
	}

	if len(bytes.TrimSpace(schema.Type)) > 0 {
		allowed, ok := parseSchemaTypes(schema.Type)
		if ok && !containsString(allowed, "object") {
			return fmt.Errorf("schema expects top-level type %s, got object", strings.Join(allowed, "|"))
		}
	}

	if args == nil {
		return fmt.Errorf("arguments must be a JSON object")
	}

	for _, req := range schema.Required {
		if _, exists := args[req]; !exists {
			return fmt.Errorf("missing required argument %q", req)
		}
	}

	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if bytes.Equal(bytes.TrimSpace(schema.AdditionalProperties), []byte("false")) {
		for _, k := range keys {
			if _, defined := schema.Properties[k]; !defined {
				return fmt.Errorf("unexpected argument %q (additionalProperties is false)", k)
			}
		}
	}

	for _, k := range keys {
		propRaw, defined := schema.Properties[k]
		if !defined {
			continue
		}
		propTrimmed := bytes.TrimSpace(propRaw)
		if len(propTrimmed) == 0 || propTrimmed[0] != '{' {
			continue
		}
		var prop struct {
			Type json.RawMessage `json:"type"`
		}
		if err := json.Unmarshal(propTrimmed, &prop); err != nil {
			continue
		}
		allowed, ok := parseSchemaTypes(prop.Type)
		if !ok || len(allowed) == 0 {
			continue
		}
		if !matchesAnySchemaType(args[k], allowed) {
			return fmt.Errorf("argument %q: expected %s, got %s", k, strings.Join(allowed, "|"), jsonValueTypeName(args[k]))
		}
	}

	return nil
}

func parseSchemaTypes(raw json.RawMessage) ([]string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	var single string
	if err := json.Unmarshal(trimmed, &single); err == nil && single != "" {
		return []string{single}, true
	}
	var multi []string
	if err := json.Unmarshal(trimmed, &multi); err == nil && len(multi) > 0 {
		return multi, true
	}
	return nil, false
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func matchesAnySchemaType(v any, allowed []string) bool {
	for _, t := range allowed {
		if matchesSchemaType(v, t) {
			return true
		}
	}
	return false
}

func matchesSchemaType(v any, expected string) bool {
	switch expected {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		return isJSONNumber(v)
	case "integer":
		return isJSONInteger(v)
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	default:
		// Unknown JSON Schema type keyword: do not falsely reject.
		return true
	}
}

func isJSONNumber(v any) bool {
	switch n := v.(type) {
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		return !math.IsNaN(float64(n)) && !math.IsInf(float64(n), 0)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case json.Number:
		_, err := n.Float64()
		return err == nil
	default:
		return false
	}
}

func isJSONInteger(v any) bool {
	switch n := v.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
	case float32:
		f := float64(n)
		return !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	case json.Number:
		if _, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
			return true
		}
		f, err := n.Float64()
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	default:
		return false
	}
}

func jsonValueTypeName(v any) string {
	switch {
	case v == nil:
		return "null"
	case isJSONInteger(v):
		return "integer"
	case isJSONNumber(v):
		return "number"
	}
	switch v.(type) {
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}
