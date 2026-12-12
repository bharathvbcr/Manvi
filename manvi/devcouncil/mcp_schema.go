package devcouncil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"
)

const maxMCPSchemaDepth = 32

// validateMCPArguments validates a decoded MCP tool arguments object against
// the tool's cached JSON Schema InputSchema. Empty or unparseable schemas are
// treated as unconstrained so malformed server metadata does not block valid
// calls.
func validateMCPArguments(schemaRaw json.RawMessage, args map[string]any) error {
	trimmed := bytes.TrimSpace(schemaRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	var boolSchema bool
	if err := json.Unmarshal(trimmed, &boolSchema); err == nil {
		if !boolSchema {
			return fmt.Errorf("arguments rejected by schema")
		}
		return nil
	}

	var schema map[string]any
	if err := json.Unmarshal(trimmed, &schema); err != nil {
		return nil
	}
	if args == nil {
		args = map[string]any{}
	}
	return validateSchemaValue(schema, args, "", 0)
}

func validateSchemaValue(schema map[string]any, val any, path string, depth int) error {
	if depth > maxMCPSchemaDepth || schema == nil {
		return nil
	}

	if types, ok := schemaTypes(schema["type"]); ok && len(types) > 0 {
		if !matchesAnyJSONType(val, types) {
			return schemaErr(path, fmt.Sprintf("expected %s, got %s", strings.Join(types, " or "), jsonValueType(val)))
		}
	}

	if rawConst, hasConst := schema["const"]; hasConst {
		if !jsonValuesEqual(val, rawConst) {
			return schemaErr(path, fmt.Sprintf("must equal %v", rawConst))
		}
	}

	if rawEnum, ok := schema["enum"].([]any); ok && len(rawEnum) > 0 {
		matched := false
		for _, candidate := range rawEnum {
			if jsonValuesEqual(val, candidate) {
				matched = true
				break
			}
		}
		if !matched {
			return schemaErr(path, fmt.Sprintf("value %v is not one of the allowed enum values", val))
		}
	}

	switch v := val.(type) {
	case map[string]any:
		return validateSchemaObject(schema, v, path, depth)
	case []any:
		return validateSchemaArray(schema, v, path, depth)
	case string:
		return validateSchemaString(schema, v, path)
	case float64:
		return validateSchemaNumber(schema, v, path)
	case int:
		return validateSchemaNumber(schema, float64(v), path)
	case int64:
		return validateSchemaNumber(schema, float64(v), path)
	}
	return nil
}

func validateSchemaObject(schema map[string]any, obj map[string]any, path string, depth int) error {
	if reqRaw, ok := schema["required"].([]any); ok {
		for _, item := range reqRaw {
			key, ok := item.(string)
			if !ok {
				continue
			}
			if _, exists := obj[key]; !exists {
				return schemaErr(path, fmt.Sprintf("missing required property %q", key))
			}
		}
	}

	props, _ := schema["properties"].(map[string]any)
	// Sort keys for deterministic error reporting.
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	_, hasPatternProps := schema["patternProperties"].(map[string]any)
	addl, hasAddl := schema["additionalProperties"]

	for _, key := range keys {
		childPath := key
		if path != "" {
			childPath = path + "." + key
		}
		if propSchemaRaw, ok := props[key]; ok {
			if err := validateSubSchema(propSchemaRaw, obj[key], childPath, depth+1); err != nil {
				return err
			}
			continue
		}
		if hasAddl && !hasPatternProps {
			switch ap := addl.(type) {
			case bool:
				if !ap {
					return schemaErr(path, fmt.Sprintf("unexpected property %q", key))
				}
			case map[string]any:
				if err := validateSchemaValue(ap, obj[key], childPath, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateSchemaArray(schema map[string]any, arr []any, path string, depth int) error {
	if minItems, ok := asInt(schema["minItems"]); ok && len(arr) < minItems {
		return schemaErr(path, fmt.Sprintf("array length %d is less than minItems %d", len(arr), minItems))
	}
	if maxItems, ok := asInt(schema["maxItems"]); ok && len(arr) > maxItems {
		return schemaErr(path, fmt.Sprintf("array length %d exceeds maxItems %d", len(arr), maxItems))
	}
	if itemsRaw, hasItems := schema["items"]; hasItems {
		for i, elem := range arr {
			elemPath := fmt.Sprintf("%s[%d]", path, i)
			if err := validateSubSchema(itemsRaw, elem, elemPath, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSchemaString(schema map[string]any, s string, path string) error {
	n := utf8.RuneCountInString(s)
	if minLen, ok := asInt(schema["minLength"]); ok && n < minLen {
		return schemaErr(path, fmt.Sprintf("string length %d is less than minLength %d", n, minLen))
	}
	if maxLen, ok := asInt(schema["maxLength"]); ok && n > maxLen {
		return schemaErr(path, fmt.Sprintf("string length %d exceeds maxLength %d", n, maxLen))
	}
	return nil
}

func validateSchemaNumber(schema map[string]any, n float64, path string) error {
	if minVal, ok := asFloat(schema["minimum"]); ok && n < minVal {
		return schemaErr(path, fmt.Sprintf("value %v is less than minimum %v", n, minVal))
	}
	if maxVal, ok := asFloat(schema["maximum"]); ok && n > maxVal {
		return schemaErr(path, fmt.Sprintf("value %v exceeds maximum %v", n, maxVal))
	}
	return nil
}

func validateSubSchema(raw any, val any, path string, depth int) error {
	switch sub := raw.(type) {
	case bool:
		if !sub {
			return schemaErr(path, "value is disallowed by schema")
		}
		return nil
	case map[string]any:
		return validateSchemaValue(sub, val, path, depth)
	default:
		return nil
	}
}

func schemaTypes(raw any) ([]string, bool) {
	switch t := raw.(type) {
	case string:
		if t == "" {
			return nil, false
		}
		return []string{t}, true
	case []any:
		out := make([]string, 0, len(t))
		for _, elem := range t {
			if s, ok := elem.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out, len(out) > 0
	default:
		return nil, false
	}
}

func matchesAnyJSONType(val any, types []string) bool {
	for _, t := range types {
		if matchesJSONType(val, t) {
			return true
		}
	}
	return false
}

func matchesJSONType(val any, want string) bool {
	switch want {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "number":
		switch v := val.(type) {
		case float64:
			return !math.IsNaN(v) && !math.IsInf(v, 0)
		case int, int64, uint64:
			return true
		case json.Number:
			_, err := v.Float64()
			return err == nil
		default:
			return false
		}
	case "integer":
		switch v := val.(type) {
		case float64:
			return !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v
		case int, int64, uint64:
			return true
		case json.Number:
			if _, err := v.Int64(); err == nil {
				return true
			}
			f, err := v.Float64()
			return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
		default:
			return false
		}
	default:
		return true
	}
}

func jsonValueType(val any) string {
	switch v := val.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v {
			return "integer"
		}
		return "number"
	case int, int64, uint64:
		return "integer"
	default:
		return fmt.Sprintf("%T", val)
	}
}

func jsonValuesEqual(a, b any) bool {
	if fa, okA := asFloat(a); okA {
		if fb, okB := asFloat(b); okB {
			return fa == fb
		}
	}
	return reflect.DeepEqual(a, b)
}

func asInt(v any) (int, bool) {
	f, ok := asFloat(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	return int(f), true
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func schemaErr(path, msg string) error {
	if path == "" {
		return fmt.Errorf("%s", msg)
	}
	return fmt.Errorf("property %q: %s", path, msg)
}
