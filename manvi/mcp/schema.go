package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxSchemaDepth = 32

// ValidateToolArguments checks tool call arguments against a cached JSON Schema
// using only the Go standard library. It recursively validates type, const,
// enum, required, properties, additionalProperties (boolean and schema, applied
// to keys that match no declared property and no patternProperties pattern),
// numeric minimum/maximum, string minLength/maxLength, array
// minItems/maxItems/items, and boolean subschemas up to depth 32. Advanced JSON Schema Draft 2020-12 keywords (such as $ref,
// oneOf, anyOf, pattern) are intentionally left to the MCP server.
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

	var schema map[string]any
	if err := json.Unmarshal(trimmed, &schema); err != nil {
		return nil
	}

	if allowed, ok := parseSchemaTypesAny(schema["type"]); ok && !containsString(allowed, "object") {
		return fmt.Errorf("schema expects top-level type %s, got object", strings.Join(allowed, "|"))
	}

	if args == nil {
		return fmt.Errorf("arguments must be a JSON object")
	}

	return validateSchemaValue(schema, args, "", 0, patternCache{})
}

func validateSchemaValue(schema map[string]any, val any, path string, depth int, patterns patternCache) error {
	if depth > maxSchemaDepth || schema == nil {
		return nil
	}

	if allowed, ok := parseSchemaTypesAny(schema["type"]); ok && len(allowed) > 0 {
		if !matchesAnySchemaType(val, allowed) {
			if path == "" {
				return fmt.Errorf("schema expects top-level type %s, got %s", strings.Join(allowed, "|"), jsonValueTypeName(val))
			}
			return fmt.Errorf("argument %q: expected %s, got %s", path, strings.Join(allowed, "|"), jsonValueTypeName(val))
		}
	}

	if rawConst, hasConst := schema["const"]; hasConst {
		if !jsonValuesEqual(val, rawConst) {
			return schemaArgErr(path, fmt.Sprintf("must equal %v", rawConst))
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
			return schemaArgErr(path, fmt.Sprintf("value %v is not one of the allowed enum values", val))
		}
	}

	switch v := val.(type) {
	case map[string]any:
		return validateSchemaObject(schema, v, path, depth, patterns)
	case []any:
		return validateSchemaArray(schema, v, path, depth, patterns)
	case string:
		return validateSchemaString(schema, v, path)
	default:
		if num, ok := asJSONFloat(val); ok {
			return validateSchemaNumber(schema, num, path)
		}
	}
	return nil
}

func validateSchemaObject(schema map[string]any, obj map[string]any, path string, depth int, patterns patternCache) error {
	if reqRaw, ok := schema["required"].([]any); ok {
		for _, item := range reqRaw {
			key, ok := item.(string)
			if !ok {
				continue
			}
			if _, exists := obj[key]; !exists {
				if path == "" {
					return fmt.Errorf("missing required argument %q", key)
				}
				return fmt.Errorf("argument %q: missing required property %q", path, key)
			}
		}
	}

	props, _ := schema["properties"].(map[string]any)
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	addl, hasAddl := schema["additionalProperties"]

	for _, key := range keys {
		childPath := key
		if path != "" {
			childPath = path + "." + key
		}
		if propSchemaRaw, ok := props[key]; ok {
			if err := validateSubSchema(propSchemaRaw, obj[key], childPath, depth+1, patterns); err != nil {
				return err
			}
			continue
		}
		// additionalProperties applies only to keys that match neither a
		// declared property nor any patternProperties pattern. Pattern
		// subschemas themselves are left to the MCP server, and patterns are
		// compiled only when such a key has to be decided.
		if !hasAddl || patterns.mayMatch(schema["patternProperties"], key) {
			continue
		}
		switch ap := addl.(type) {
		case bool:
			if !ap {
				if path == "" {
					return fmt.Errorf("unexpected argument %q (additionalProperties is false)", key)
				}
				return fmt.Errorf("argument %q: unexpected property %q (additionalProperties is false)", path, key)
			}
		case map[string]any:
			if err := validateSchemaValue(ap, obj[key], childPath, depth+1, patterns); err != nil {
				return err
			}
		}
	}
	return nil
}

// patternCache memoizes compiled patternProperties regexes for one
// ValidateToolArguments call, keyed by pattern source, so a pattern shared by
// many objects (for example every element of an array whose items schema
// carries patternProperties) is compiled once per call, not once per object.
// A nil entry records a pattern Go's RE2 engine cannot compile (for example an
// ECMA-262 lookahead).
type patternCache map[string]*regexp.Regexp

// mayMatch reports whether key may match one of the patterns in a
// patternProperties value. A pattern that cannot be compiled is treated as
// possibly matching every key, so the client never refuses a call the server
// would accept.
func (c patternCache) mayMatch(raw any, key string) bool {
	pp, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	for pattern := range pp {
		re, seen := c[pattern]
		if !seen {
			re, _ = regexp.Compile(pattern) // nil when RE2 cannot compile it
			c[pattern] = re
		}
		if re == nil || re.MatchString(key) {
			return true
		}
	}
	return false
}

func validateSchemaArray(schema map[string]any, arr []any, path string, depth int, patterns patternCache) error {
	if minItems, ok := asJSONInt(schema["minItems"]); ok && len(arr) < minItems {
		return schemaArgErr(path, fmt.Sprintf("array length %d is less than minItems %d", len(arr), minItems))
	}
	if maxItems, ok := asJSONInt(schema["maxItems"]); ok && len(arr) > maxItems {
		return schemaArgErr(path, fmt.Sprintf("array length %d exceeds maxItems %d", len(arr), maxItems))
	}
	if itemsRaw, hasItems := schema["items"]; hasItems {
		for i, elem := range arr {
			elemPath := fmt.Sprintf("%s[%d]", path, i)
			if err := validateSubSchema(itemsRaw, elem, elemPath, depth+1, patterns); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSchemaString(schema map[string]any, s string, path string) error {
	n := utf8.RuneCountInString(s)
	if minLen, ok := asJSONInt(schema["minLength"]); ok && n < minLen {
		return schemaArgErr(path, fmt.Sprintf("string length %d is less than minLength %d", n, minLen))
	}
	if maxLen, ok := asJSONInt(schema["maxLength"]); ok && n > maxLen {
		return schemaArgErr(path, fmt.Sprintf("string length %d exceeds maxLength %d", n, maxLen))
	}
	return nil
}

func validateSchemaNumber(schema map[string]any, n float64, path string) error {
	if minVal, ok := asJSONFloat(schema["minimum"]); ok && n < minVal {
		return schemaArgErr(path, fmt.Sprintf("value %v is less than minimum %v", n, minVal))
	}
	if maxVal, ok := asJSONFloat(schema["maximum"]); ok && n > maxVal {
		return schemaArgErr(path, fmt.Sprintf("value %v exceeds maximum %v", n, maxVal))
	}
	return nil
}

func validateSubSchema(raw any, val any, path string, depth int, patterns patternCache) error {
	switch sub := raw.(type) {
	case bool:
		if !sub {
			return schemaArgErr(path, "value is disallowed by schema")
		}
		return nil
	case map[string]any:
		return validateSchemaValue(sub, val, path, depth, patterns)
	default:
		return nil
	}
}

func parseSchemaTypesAny(raw any) ([]string, bool) {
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

func schemaArgErr(path, msg string) error {
	if path == "" {
		return fmt.Errorf("%s", msg)
	}
	return fmt.Errorf("argument %q: %s", path, msg)
}

func jsonValuesEqual(a, b any) bool {
	if fa, okA := asJSONFloat(a); okA {
		if fb, okB := asJSONFloat(b); okB {
			return fa == fb
		}
		return false
	}
	if _, okB := asJSONFloat(b); okB {
		return false
	}
	switch va := a.(type) {
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonValuesEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, elemA := range va {
			elemB, exists := vb[k]
			if !exists || !jsonValuesEqual(elemA, elemB) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func asJSONInt(v any) (int, bool) {
	f, ok := asJSONFloat(v)
	if !ok || math.Trunc(f) != f {
		return 0, false
	}
	// Saturate: an out-of-range float-to-int conversion is implementation-
	// defined. float64(math.MaxInt) rounds up to 2^63 on 64-bit, hence >=.
	if f >= float64(math.MaxInt) {
		return math.MaxInt, true
	}
	if f <= float64(math.MinInt) {
		return math.MinInt, true
	}
	return int(f), true
}

func asJSONFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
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
