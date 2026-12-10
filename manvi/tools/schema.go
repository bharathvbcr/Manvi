package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxSchemaErrors = 10

// compiledSchema is an immutable, pre-compiled validator for a tool's
// InputSchema. Safe for concurrent use across parallel dispatch calls.
type compiledSchema struct {
	root *schemaNode
}

type schemaNode struct {
	types []string

	hasProperties         bool
	properties            map[string]*schemaNode
	propNames             []string
	required              []string
	additionalPropsSet    bool
	additionalPropsAllow  bool
	additionalPropsSchema *schemaNode

	items *schemaNode

	hasEnum bool
	enum    []any

	minimum   *float64
	maximum   *float64
	minItems  *int
	maxItems  *int
	maxLength *int
}

type jsonObject struct {
	keys   []string
	fields map[string]any
}

// compileInputSchema parses and compiles a tool's JSON Schema InputSchema once
// at registration time. An empty schema compiles to a free-form object
// validator that still enforces valid, non-null JSON object arguments without
// duplicate keys or trailing tokens.
func compileInputSchema(raw json.RawMessage) (*compiledSchema, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return &compiledSchema{
			root: &schemaNode{types: []string{"object"}},
		}, nil
	}

	val, err := parseJSONStrict(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid InputSchema JSON: %w", err)
	}
	obj, ok := val.(*jsonObject)
	if !ok {
		return nil, fmt.Errorf("InputSchema must be a JSON object, got %s", jsonTypeOf(val))
	}

	root, err := compileNode(obj, "$")
	if err != nil {
		return nil, err
	}
	if len(root.types) == 0 {
		root.types = []string{"object"}
	} else if !slices.Contains(root.types, "object") {
		return nil, fmt.Errorf("top-level InputSchema type must allow \"object\", got %v", root.types)
	}
	return &compiledSchema{root: root}, nil
}

func compileNode(obj *jsonObject, path string) (*schemaNode, error) {
	n := &schemaNode{}

	if rawType, ok := obj.fields["type"]; ok {
		types, err := parseSchemaTypes(rawType, path)
		if err != nil {
			return nil, err
		}
		n.types = types
	}

	if rawProps, ok := obj.fields["properties"]; ok {
		propsObj, ok := rawProps.(*jsonObject)
		if !ok {
			return nil, fmt.Errorf("%s.properties must be an object, got %s", path, jsonTypeOf(rawProps))
		}
		n.hasProperties = true
		n.properties = make(map[string]*schemaNode, len(propsObj.fields))
		n.propNames = make([]string, 0, len(propsObj.fields))
		for k, v := range propsObj.fields {
			subObj, ok := v.(*jsonObject)
			if !ok {
				return nil, fmt.Errorf("%s.properties.%s must be an object, got %s", path, k, jsonTypeOf(v))
			}
			sub, err := compileNode(subObj, path+".properties."+k)
			if err != nil {
				return nil, err
			}
			n.properties[k] = sub
			n.propNames = append(n.propNames, k)
		}
		sort.Strings(n.propNames)
	}

	if rawReq, ok := obj.fields["required"]; ok {
		reqArr, ok := rawReq.([]any)
		if !ok {
			return nil, fmt.Errorf("%s.required must be an array, got %s", path, jsonTypeOf(rawReq))
		}
		n.required = make([]string, 0, len(reqArr))
		for i, elem := range reqArr {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("%s.required[%d] must be a string, got %s", path, i, jsonTypeOf(elem))
			}
			n.required = append(n.required, s)
		}
	}

	if rawAP, ok := obj.fields["additionalProperties"]; ok {
		n.additionalPropsSet = true
		switch v := rawAP.(type) {
		case bool:
			n.additionalPropsAllow = v
		case *jsonObject:
			sub, err := compileNode(v, path+".additionalProperties")
			if err != nil {
				return nil, err
			}
			n.additionalPropsAllow = true
			n.additionalPropsSchema = sub
		default:
			return nil, fmt.Errorf("%s.additionalProperties must be a boolean or object, got %s", path, jsonTypeOf(rawAP))
		}
	}

	if rawItems, ok := obj.fields["items"]; ok {
		itemsObj, ok := rawItems.(*jsonObject)
		if !ok {
			return nil, fmt.Errorf("%s.items must be an object, got %s", path, jsonTypeOf(rawItems))
		}
		sub, err := compileNode(itemsObj, path+".items")
		if err != nil {
			return nil, err
		}
		n.items = sub
	}

	if rawEnum, ok := obj.fields["enum"]; ok {
		enumArr, ok := rawEnum.([]any)
		if !ok {
			return nil, fmt.Errorf("%s.enum must be an array, got %s", path, jsonTypeOf(rawEnum))
		}
		n.hasEnum = true
		n.enum = enumArr
	}

	if rawMin, ok := obj.fields["minimum"]; ok {
		f, err := parseSchemaNumber(rawMin, path+".minimum")
		if err != nil {
			return nil, err
		}
		n.minimum = &f
	}
	if rawMax, ok := obj.fields["maximum"]; ok {
		f, err := parseSchemaNumber(rawMax, path+".maximum")
		if err != nil {
			return nil, err
		}
		n.maximum = &f
	}
	if rawMinItems, ok := obj.fields["minItems"]; ok {
		i, err := parseSchemaNonNegInt(rawMinItems, path+".minItems")
		if err != nil {
			return nil, err
		}
		n.minItems = &i
	}
	if rawMaxItems, ok := obj.fields["maxItems"]; ok {
		i, err := parseSchemaNonNegInt(rawMaxItems, path+".maxItems")
		if err != nil {
			return nil, err
		}
		n.maxItems = &i
	}
	if rawMaxLen, ok := obj.fields["maxLength"]; ok {
		i, err := parseSchemaNonNegInt(rawMaxLen, path+".maxLength")
		if err != nil {
			return nil, err
		}
		n.maxLength = &i
	}

	return n, nil
}

func parseSchemaTypes(raw any, path string) ([]string, error) {
	switch v := raw.(type) {
	case string:
		if !isValidSchemaType(v) {
			return nil, fmt.Errorf("%s.type has unsupported type %q", path, v)
		}
		return []string{v}, nil
	case []any:
		if len(v) == 0 {
			return nil, fmt.Errorf("%s.type array must not be empty", path)
		}
		out := make([]string, 0, len(v))
		for i, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("%s.type[%d] must be a string, got %s", path, i, jsonTypeOf(elem))
			}
			if !isValidSchemaType(s) {
				return nil, fmt.Errorf("%s.type[%d] has unsupported type %q", path, i, s)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s.type must be a string or array of strings, got %s", path, jsonTypeOf(raw))
	}
}

func isValidSchemaType(t string) bool {
	switch t {
	case "object", "array", "string", "integer", "number", "boolean", "null":
		return true
	default:
		return false
	}
}

func parseSchemaNumber(raw any, path string) (float64, error) {
	num, ok := raw.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be a number, got %s", path, jsonTypeOf(raw))
	}
	f, err := strconv.ParseFloat(num.String(), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s is not a valid finite number: %q", path, num.String())
	}
	return f, nil
}

func parseSchemaNonNegInt(raw any, path string) (int, error) {
	num, ok := raw.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be an integer, got %s", path, jsonTypeOf(raw))
	}
	if !isJSONInteger(num) {
		return 0, fmt.Errorf("%s must be an integer, got %s", path, num.String())
	}
	v, err := strconv.Atoi(num.String())
	if err != nil {
		// Handle integer written in float/exponent notation such as 1e2.
		f, ferr := strconv.ParseFloat(num.String(), 64)
		if ferr != nil || f < 0 || f > float64(math.MaxInt) {
			return 0, fmt.Errorf("%s must be a non-negative integer, got %s", path, num.String())
		}
		v = int(f)
	}
	if v < 0 {
		return 0, fmt.Errorf("%s must be non-negative, got %d", path, v)
	}
	return v, nil
}

// validate checks raw call arguments against the compiled schema.
// Empty or whitespace-only arguments are treated as "{}".
func (c *compiledSchema) validate(toolName string, raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	var rootVal any
	if len(trimmed) == 0 {
		rootVal = &jsonObject{fields: map[string]any{}}
	} else {
		var err error
		rootVal, err = parseJSONStrict(trimmed)
		if err != nil {
			return fmt.Errorf("invalid arguments for tool %q (tool was not executed; no changes were made): %v", toolName, err)
		}
	}

	if _, isObj := rootVal.(*jsonObject); !isObj {
		return fmt.Errorf("invalid arguments for tool %q (tool was not executed; no changes were made): arguments must be a JSON object, got %s", toolName, jsonTypeOf(rootVal))
	}

	var errs []string
	c.root.validateValue(rootVal, "", &errs)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("invalid arguments for tool %q (tool was not executed; no changes were made): %s", toolName, strings.Join(errs, "; "))
}

func (n *schemaNode) validateValue(val any, path string, errs *[]string) {
	if len(*errs) >= maxSchemaErrors {
		return
	}

	if len(n.types) > 0 && !matchesTypes(val, n.types) {
		label := path
		if label == "" {
			label = "arguments"
		}
		*errs = append(*errs, fmt.Sprintf("%s: expected %s, got %s", label, strings.Join(n.types, " or "), jsonTypeOf(val)))
		return
	}

	if n.hasEnum && !matchesEnum(val, n.enum) {
		label := path
		if label == "" {
			label = "arguments"
		}
		*errs = append(*errs, fmt.Sprintf("invalid %s %s: must be one of [%s]", label, formatJSONValue(val), formatEnumList(n.enum)))
	}

	switch v := val.(type) {
	case string:
		if n.maxLength != nil {
			if l := utf8.RuneCountInString(v); l > *n.maxLength {
				label := path
				if label == "" {
					label = "arguments"
				}
				*errs = append(*errs, fmt.Sprintf("%s: string length is %d; the limit is %d (maxLength)", label, l, *n.maxLength))
			}
		}

	case json.Number:
		f, err := strconv.ParseFloat(v.String(), 64)
		if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			label := path
			if label == "" {
				label = "arguments"
			}
			if n.minimum != nil && n.maximum != nil {
				if f < *n.minimum || f > *n.maximum {
					*errs = append(*errs, fmt.Sprintf("%s must be in %s..%s, got %s", label, formatFloat(*n.minimum), formatFloat(*n.maximum), v.String()))
				}
			} else if n.minimum != nil && f < *n.minimum {
				*errs = append(*errs, fmt.Sprintf("%s: value %s is less than minimum %s", label, v.String(), formatFloat(*n.minimum)))
			} else if n.maximum != nil && f > *n.maximum {
				*errs = append(*errs, fmt.Sprintf("%s: value %s exceeds maximum %s", label, v.String(), formatFloat(*n.maximum)))
			}
		}

	case []any:
		label := path
		if label == "" {
			label = "arguments"
		}
		if n.minItems != nil && len(v) < *n.minItems {
			*errs = append(*errs, fmt.Sprintf("%s: must have at least %d item(s), got %d", label, *n.minItems, len(v)))
		}
		if n.maxItems != nil && len(v) > *n.maxItems {
			*errs = append(*errs, fmt.Sprintf("%s: must have at most %d item(s), got %d", label, *n.maxItems, len(v)))
		}
		if n.items != nil {
			for i, elem := range v {
				if len(*errs) >= maxSchemaErrors {
					return
				}
				n.items.validateValue(elem, joinIndex(path, i), errs)
			}
		}

	case *jsonObject:
		n.validateObject(v, path, errs)
	}
}

func (n *schemaNode) validateObject(obj *jsonObject, path string, errs *[]string) {
	// Check unknown keys and validate known property values in input key order.
	for _, k := range obj.keys {
		if len(*errs) >= maxSchemaErrors {
			return
		}
		childPath := joinPath(path, k)
		if n.hasProperties {
			if propSchema, ok := n.properties[k]; ok {
				propSchema.validateValue(obj.fields[k], childPath, errs)
				continue
			}
			if n.additionalPropsSchema != nil {
				n.additionalPropsSchema.validateValue(obj.fields[k], childPath, errs)
				continue
			}
			if n.additionalPropsSet && n.additionalPropsAllow {
				continue
			}
			valHint := formatShortScalar(obj.fields[k])
			if len(n.propNames) > 0 {
				if valHint != "" {
					*errs = append(*errs, fmt.Sprintf("unknown field %q (value %s; allowed: %s)", childPath, valHint, strings.Join(n.propNames, ", ")))
				} else {
					*errs = append(*errs, fmt.Sprintf("unknown field %q (allowed: %s)", childPath, strings.Join(n.propNames, ", ")))
				}
			} else {
				*errs = append(*errs, fmt.Sprintf("unknown field %q (no properties are allowed)", childPath))
			}
		} else {
			if n.additionalPropsSet && !n.additionalPropsAllow {
				*errs = append(*errs, fmt.Sprintf("unknown field %q (no properties are allowed)", childPath))
				continue
			}
			if n.additionalPropsSchema != nil {
				n.additionalPropsSchema.validateValue(obj.fields[k], childPath, errs)
			}
		}
	}

	// Check required keys.
	for _, req := range n.required {
		if len(*errs) >= maxSchemaErrors {
			return
		}
		if _, exists := obj.fields[req]; !exists {
			*errs = append(*errs, fmt.Sprintf("missing required field %q", joinPath(path, req)))
		}
	}
}

// parseJSONStrict decodes a single JSON value while rejecting duplicate object
// keys at any depth and any trailing tokens after the root value.
func parseJSONStrict(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := decodeStrictValue(dec, "")
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("unexpected trailing JSON token")
		}
		return nil, fmt.Errorf("unexpected trailing data: %w", err)
	}
	return val, nil
}

func decodeStrictValue(dec *json.Decoder, path string) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := &jsonObject{fields: map[string]any{}}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, fmt.Errorf("expected object key string")
			}
			childPath := joinPath(path, key)
			if _, dup := obj.fields[key]; dup {
				return nil, fmt.Errorf("duplicate key %q", childPath)
			}
			val, err := decodeStrictValue(dec, childPath)
			if err != nil {
				return nil, err
			}
			obj.keys = append(obj.keys, key)
			obj.fields[key] = val
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
			return nil, fmt.Errorf("expected closing '}'")
		}
		return obj, nil

	case '[':
		arr := make([]any, 0)
		for i := 0; dec.More(); i++ {
			elem, err := decodeStrictValue(dec, joinIndex(path, i))
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
			return nil, fmt.Errorf("expected closing ']'")
		}
		return arr, nil

	default:
		return nil, fmt.Errorf("unexpected delimiter %q", delim)
	}
}

func jsonTypeOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case []any:
		return "array"
	case *jsonObject:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func isJSONInteger(n json.Number) bool {
	s := n.String()
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	if _, err := strconv.ParseUint(s, 10, 64); err == nil {
		return true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	return math.Trunc(f) == f
}

func matchesTypes(v any, types []string) bool {
	for _, t := range types {
		switch t {
		case "integer":
			if num, ok := v.(json.Number); ok && isJSONInteger(num) {
				return true
			}
		case "number":
			if num, ok := v.(json.Number); ok {
				if f, err := strconv.ParseFloat(num.String(), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					return true
				}
			}
		default:
			if jsonTypeOf(v) == t {
				return true
			}
		}
	}
	return false
}

func matchesEnum(val any, allowed []any) bool {
	for _, candidate := range allowed {
		if jsonEqual(val, candidate) {
			return true
		}
	}
	return false
}

func jsonEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	switch av := a.(type) {
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		if av.String() == bv.String() {
			return true
		}
		af, aerr := strconv.ParseFloat(av.String(), 64)
		bf, berr := strconv.ParseFloat(bv.String(), 64)
		return aerr == nil && berr == nil && af == bf
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case *jsonObject:
		bv, ok := b.(*jsonObject)
		if !ok || len(av.fields) != len(bv.fields) {
			return false
		}
		for k, v := range av.fields {
			other, exists := bv.fields[k]
			if !exists || !jsonEqual(v, other) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

func joinIndex(base string, idx int) string {
	if base == "" {
		return fmt.Sprintf("[%d]", idx)
	}
	return fmt.Sprintf("%s[%d]", base, idx)
}

func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func formatJSONValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(x)
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	default:
		return jsonTypeOf(v)
	}
}

func formatShortScalar(v any) string {
	switch x := v.(type) {
	case string:
		if utf8.RuneCountInString(x) <= 64 {
			return strconv.Quote(x)
		}
		return ""
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

func formatEnumList(allowed []any) string {
	parts := make([]string, len(allowed))
	for i, v := range allowed {
		parts[i] = formatJSONValue(v)
	}
	return strings.Join(parts, ", ")
}
