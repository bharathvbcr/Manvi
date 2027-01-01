package schemaval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxValidationReasons = 6

// CompiledSchema caches a tool's compiled JSON Schema and its parsed document
// (used to look up allowed property names when formatting validation errors).
type CompiledSchema struct {
	root *schemaNode
	doc  any
}

// ValidationError represents a schema validation failure node (possibly with
// child causes).
type ValidationError struct {
	InstanceLocation []string
	SchemaLocation   string
	Kind             errorKind
	Causes           []*ValidationError
}

func (e *ValidationError) Error() string {
	if e == nil {
		return ""
	}
	return FormatValidationReasons(nil, e)
}

type errorKind interface {
	isErrorKind()
}

type kindRequired struct {
	Missing []string
}

func (kindRequired) isErrorKind() {}

type kindDependentRequired struct {
	Property string
	Missing  []string
}

func (kindDependentRequired) isErrorKind() {}

type kindAdditionalProperties struct {
	Properties []string
}

func (kindAdditionalProperties) isErrorKind() {}

type kindType struct {
	Got  string
	Want []string
}

func (kindType) isErrorKind() {}

type kindEnum struct {
	Got  any
	Want []any
}

func (kindEnum) isErrorKind() {}

type kindConst struct {
	Want any
}

func (kindConst) isErrorKind() {}

type kindMinimum struct {
	Want *big.Rat
	Got  *big.Rat
}

func (kindMinimum) isErrorKind() {}

type kindMaximum struct {
	Want *big.Rat
	Got  *big.Rat
}

func (kindMaximum) isErrorKind() {}

type kindExclusiveMinimum struct {
	Want *big.Rat
	Got  *big.Rat
}

func (kindExclusiveMinimum) isErrorKind() {}

type kindExclusiveMaximum struct {
	Want *big.Rat
	Got  *big.Rat
}

func (kindExclusiveMaximum) isErrorKind() {}

type kindMultipleOf struct {
	Want *big.Rat
	Got  *big.Rat
}

func (kindMultipleOf) isErrorKind() {}

type kindMinItems struct {
	Want int
	Got  int
}

func (kindMinItems) isErrorKind() {}

type kindMaxItems struct {
	Want int
	Got  int
}

func (kindMaxItems) isErrorKind() {}

type kindUniqueItems struct {
	I int
	J int
}

func (kindUniqueItems) isErrorKind() {}

type kindMinLength struct {
	Want int
	Got  int
}

func (kindMinLength) isErrorKind() {}

type kindMaxLength struct {
	Want int
	Got  int
}

func (kindMaxLength) isErrorKind() {}

type kindPattern struct {
	Want string
}

func (kindPattern) isErrorKind() {}

type kindMinProperties struct {
	Want int
	Got  int
}

func (kindMinProperties) isErrorKind() {}

type kindMaxProperties struct {
	Want int
	Got  int
}

func (kindMaxProperties) isErrorKind() {}

type kindFalseSchema struct{}

func (kindFalseSchema) isErrorKind() {}

type kindGeneric struct {
	Message string
}

func (kindGeneric) isErrorKind() {}

type patternProp struct {
	raw    string
	re     *regexp.Regexp
	schema *schemaNode
}

type schemaNode struct {
	ptr string // JSON Pointer fragment, e.g. "#" or "#/properties/filter"

	boolSchema *bool // non-nil for boolean schemas (true / false)

	ref *schemaNode

	types []string

	hasConst bool
	constVal any

	hasEnum  bool
	enumVals []any

	// Object keywords
	propKeys              []string // sorted keys of properties
	properties            map[string]*schemaNode
	patternProperties     []patternProp
	required              []string
	dependentRequiredKeys []string // sorted keys of dependentRequired
	dependentRequired     map[string][]string
	hasAdditionalProps    bool
	additionalPropsBool   *bool
	additionalPropsNode   *schemaNode
	hasMinProperties      bool
	minProperties         int
	hasMaxProperties      bool
	maxProperties         int

	// Array keywords
	prefixItems []*schemaNode
	items       *schemaNode
	hasMinItems bool
	minItems    int
	hasMaxItems bool
	maxItems    int
	uniqueItems bool

	// String keywords
	hasMinLength bool
	minLength    int
	hasMaxLength bool
	maxLength    int
	patternRaw   string
	patternRe    *regexp.Regexp

	// Numeric keywords
	minimum          *big.Rat
	maximum          *big.Rat
	exclusiveMinimum *big.Rat
	exclusiveMaximum *big.Rat
	multipleOf       *big.Rat

	// Combinators
	allOf []*schemaNode
	anyOf []*schemaNode
	oneOf []*schemaNode
	not   *schemaNode
	ifS   *schemaNode
	thenS *schemaNode
	elseS *schemaNode
}

type compiler struct {
	rootDoc any
	cache   map[string]*schemaNode
}

// CompileInputSchema compiles a tool's InputSchema JSON into a cached validator.
// An empty InputSchema returns (nil, nil) so schema-less synthetic test tools
// continue to register without error.
func CompileInputSchema(toolName string, raw json.RawMessage) (*CompiledSchema, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	doc, err := DecodeStrictJSONValue(trimmed)
	if err != nil {
		return nil, fmt.Errorf("tools: %q has invalid input schema JSON: %w", toolName, err)
	}
	// JSON Schema documents are either objects or booleans.
	switch doc.(type) {
	case map[string]any, bool:
	default:
		return nil, fmt.Errorf("tools: %q input schema must be a JSON object or boolean", toolName)
	}
	c := &compiler{
		rootDoc: doc,
		cache:   make(map[string]*schemaNode),
	}
	root, err := c.compileNode(doc, "#")
	if err != nil {
		return nil, fmt.Errorf("tools: %q input schema failed to compile: %w", toolName, err)
	}
	if err := checkDirectRefCycles(c.cache); err != nil {
		return nil, fmt.Errorf("tools: %q input schema failed to compile: %w", toolName, err)
	}
	return &CompiledSchema{root: root, doc: doc}, nil
}

func checkDirectRefCycles(cache map[string]*schemaNode) error {
	for _, start := range cache {
		if start.ref == nil {
			continue
		}
		visited := map[*schemaNode]bool{start: true}
		cur := start.ref
		for cur != nil {
			if visited[cur] {
				return fmt.Errorf("cyclic $ref at %s", start.ptr)
			}
			visited[cur] = true
			cur = cur.ref
		}
	}
	return nil
}

func (c *compiler) compileNode(raw any, ptr string) (*schemaNode, error) {
	if existing, ok := c.cache[ptr]; ok {
		return existing, nil
	}
	node := &schemaNode{ptr: ptr}
	c.cache[ptr] = node

	switch v := raw.(type) {
	case bool:
		b := v
		node.boolSchema = &b
		return node, nil
	case map[string]any:
		if err := c.compileObjectSchema(node, v, ptr); err != nil {
			delete(c.cache, ptr)
			return nil, err
		}
		return node, nil
	default:
		delete(c.cache, ptr)
		return nil, fmt.Errorf("schema at %s must be an object or boolean", ptr)
	}
}

func (c *compiler) compileObjectSchema(node *schemaNode, obj map[string]any, ptr string) error {
	if refRaw, ok := obj["$ref"]; ok {
		refStr, ok := refRaw.(string)
		if !ok {
			return fmt.Errorf("$ref at %s must be a string", ptr)
		}
		if !strings.HasPrefix(refStr, "#") {
			return fmt.Errorf("external schema reference %q is not supported", refStr)
		}
		targetPtr := refStr
		frag := strings.TrimPrefix(refStr, "#")
		targetDoc := resolveJSONPointer(c.rootDoc, frag)
		if targetDoc == nil {
			// Check if the resolved value was literally JSON null vs missing.
			return fmt.Errorf("unresolved local $ref %q at %s", refStr, ptr)
		}
		targetNode, err := c.compileNode(targetDoc, targetPtr)
		if err != nil {
			return err
		}
		node.ref = targetNode
	}

	if typeRaw, ok := obj["type"]; ok {
		types, err := parseTypes(typeRaw, ptr)
		if err != nil {
			return err
		}
		node.types = types
	}

	if constVal, ok := obj["const"]; ok {
		node.hasConst = true
		node.constVal = constVal
	}

	if enumRaw, ok := obj["enum"]; ok {
		arr, ok := enumRaw.([]any)
		if !ok || len(arr) == 0 {
			return fmt.Errorf("enum at %s must be a non-empty array", ptr)
		}
		node.hasEnum = true
		node.enumVals = arr
	}

	// Object keywords
	if propsRaw, ok := obj["properties"]; ok {
		propsMap, ok := propsRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("properties at %s must be an object", ptr)
		}
		keys := make([]string, 0, len(propsMap))
		for k := range propsMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		node.propKeys = keys
		node.properties = make(map[string]*schemaNode, len(keys))
		for _, k := range keys {
			childPtr := joinPointer(ptr, "properties", k)
			child, err := c.compileNode(propsMap[k], childPtr)
			if err != nil {
				return err
			}
			node.properties[k] = child
		}
	}

	if patPropsRaw, ok := obj["patternProperties"]; ok {
		patMap, ok := patPropsRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("patternProperties at %s must be an object", ptr)
		}
		keys := make([]string, 0, len(patMap))
		for k := range patMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		node.patternProperties = make([]patternProp, 0, len(keys))
		for _, k := range keys {
			re, err := regexp.Compile(k)
			if err != nil {
				return fmt.Errorf("invalid patternProperties regex %q at %s: %w", k, ptr, err)
			}
			childPtr := joinPointer(ptr, "patternProperties", k)
			child, err := c.compileNode(patMap[k], childPtr)
			if err != nil {
				return err
			}
			node.patternProperties = append(node.patternProperties, patternProp{
				raw:    k,
				re:     re,
				schema: child,
			})
		}
	}

	if reqRaw, ok := obj["required"]; ok {
		arr, ok := reqRaw.([]any)
		if !ok {
			return fmt.Errorf("required at %s must be an array", ptr)
		}
		req := make([]string, 0, len(arr))
		for _, item := range arr {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("required entries at %s must be strings", ptr)
			}
			req = append(req, s)
		}
		node.required = req
	}

	if depReqRaw, ok := obj["dependentRequired"]; ok {
		depMap, ok := depReqRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("dependentRequired at %s must be an object", ptr)
		}
		keys := make([]string, 0, len(depMap))
		for k := range depMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		depReq := make(map[string][]string, len(keys))
		for _, k := range keys {
			rawList := depMap[k]
			arr, ok := rawList.([]any)
			if !ok {
				return fmt.Errorf("dependentRequired[%q] at %s must be an array", k, ptr)
			}
			reqs := make([]string, 0, len(arr))
			for _, item := range arr {
				s, ok := item.(string)
				if !ok {
					return fmt.Errorf("dependentRequired[%q] entries at %s must be strings", k, ptr)
				}
				reqs = append(reqs, s)
			}
			depReq[k] = reqs
		}
		node.dependentRequiredKeys = keys
		node.dependentRequired = depReq
	}

	if addRaw, ok := obj["additionalProperties"]; ok {
		node.hasAdditionalProps = true
		switch av := addRaw.(type) {
		case bool:
			b := av
			node.additionalPropsBool = &b
		case map[string]any:
			child, err := c.compileNode(av, joinPointer(ptr, "additionalProperties"))
			if err != nil {
				return err
			}
			node.additionalPropsNode = child
		default:
			return fmt.Errorf("additionalProperties at %s must be a boolean or object", ptr)
		}
	}

	if v, ok := obj["minProperties"]; ok {
		n, err := parseCountBound(v, "minProperties", ptr)
		if err != nil {
			return err
		}
		node.hasMinProperties = true
		node.minProperties = n
	}
	if v, ok := obj["maxProperties"]; ok {
		n, err := parseCountBound(v, "maxProperties", ptr)
		if err != nil {
			return err
		}
		node.hasMaxProperties = true
		node.maxProperties = n
	}

	// Array keywords
	if piRaw, ok := obj["prefixItems"]; ok {
		arr, ok := piRaw.([]any)
		if !ok {
			return fmt.Errorf("prefixItems at %s must be an array", ptr)
		}
		node.prefixItems = make([]*schemaNode, len(arr))
		for i, item := range arr {
			child, err := c.compileNode(item, joinPointer(ptr, "prefixItems", strconv.Itoa(i)))
			if err != nil {
				return err
			}
			node.prefixItems[i] = child
		}
	}

	if itemsRaw, ok := obj["items"]; ok {
		switch iv := itemsRaw.(type) {
		case bool, map[string]any:
			child, err := c.compileNode(iv, joinPointer(ptr, "items"))
			if err != nil {
				return err
			}
			node.items = child
		case []any:
			// Draft 7 tuple validation via array-form items.
			node.prefixItems = make([]*schemaNode, len(iv))
			for i, item := range iv {
				child, err := c.compileNode(item, joinPointer(ptr, "items", strconv.Itoa(i)))
				if err != nil {
					return err
				}
				node.prefixItems[i] = child
			}
		default:
			return fmt.Errorf("items at %s must be a schema", ptr)
		}
	}

	if v, ok := obj["minItems"]; ok {
		n, err := parseCountBound(v, "minItems", ptr)
		if err != nil {
			return err
		}
		node.hasMinItems = true
		node.minItems = n
	}
	if v, ok := obj["maxItems"]; ok {
		n, err := parseCountBound(v, "maxItems", ptr)
		if err != nil {
			return err
		}
		node.hasMaxItems = true
		node.maxItems = n
	}
	if v, ok := obj["uniqueItems"]; ok {
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("uniqueItems at %s must be a boolean", ptr)
		}
		node.uniqueItems = b
	}

	// String keywords
	if v, ok := obj["minLength"]; ok {
		n, err := parseCountBound(v, "minLength", ptr)
		if err != nil {
			return err
		}
		node.hasMinLength = true
		node.minLength = n
	}
	if v, ok := obj["maxLength"]; ok {
		n, err := parseCountBound(v, "maxLength", ptr)
		if err != nil {
			return err
		}
		node.hasMaxLength = true
		node.maxLength = n
	}
	if v, ok := obj["pattern"]; ok {
		pat, ok := v.(string)
		if !ok {
			return fmt.Errorf("pattern at %s must be a string", ptr)
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return fmt.Errorf("invalid pattern %q at %s: %w", pat, ptr, err)
		}
		node.patternRaw = pat
		node.patternRe = re
	}

	// Numeric keywords
	if v, ok := obj["minimum"]; ok {
		r, ok := toRat(v)
		if !ok {
			return fmt.Errorf("minimum at %s must be a number", ptr)
		}
		node.minimum = r
	}
	if v, ok := obj["maximum"]; ok {
		r, ok := toRat(v)
		if !ok {
			return fmt.Errorf("maximum at %s must be a number", ptr)
		}
		node.maximum = r
	}
	if v, ok := obj["exclusiveMinimum"]; ok {
		if b, isBool := v.(bool); isBool {
			// Draft 4 boolean exclusiveMinimum paired with minimum.
			if b && node.minimum != nil {
				node.exclusiveMinimum = node.minimum
				node.minimum = nil
			}
		} else {
			r, ok := toRat(v)
			if !ok {
				return fmt.Errorf("exclusiveMinimum at %s must be a number", ptr)
			}
			node.exclusiveMinimum = r
		}
	}
	if v, ok := obj["exclusiveMaximum"]; ok {
		if b, isBool := v.(bool); isBool {
			// Draft 4 boolean exclusiveMaximum paired with maximum.
			if b && node.maximum != nil {
				node.exclusiveMaximum = node.maximum
				node.maximum = nil
			}
		} else {
			r, ok := toRat(v)
			if !ok {
				return fmt.Errorf("exclusiveMaximum at %s must be a number", ptr)
			}
			node.exclusiveMaximum = r
		}
	}
	if v, ok := obj["multipleOf"]; ok {
		r, ok := toRat(v)
		if !ok || r.Sign() <= 0 {
			return fmt.Errorf("multipleOf at %s must be a positive number", ptr)
		}
		node.multipleOf = r
	}

	// Combinators
	if v, ok := obj["allOf"]; ok {
		list, err := c.compileSchemaArray(v, "allOf", ptr)
		if err != nil {
			return err
		}
		node.allOf = list
	}
	if v, ok := obj["anyOf"]; ok {
		list, err := c.compileSchemaArray(v, "anyOf", ptr)
		if err != nil {
			return err
		}
		node.anyOf = list
	}
	if v, ok := obj["oneOf"]; ok {
		list, err := c.compileSchemaArray(v, "oneOf", ptr)
		if err != nil {
			return err
		}
		node.oneOf = list
	}
	if v, ok := obj["not"]; ok {
		child, err := c.compileNode(v, joinPointer(ptr, "not"))
		if err != nil {
			return err
		}
		node.not = child
	}
	if v, ok := obj["if"]; ok {
		child, err := c.compileNode(v, joinPointer(ptr, "if"))
		if err != nil {
			return err
		}
		node.ifS = child
	}
	if v, ok := obj["then"]; ok {
		child, err := c.compileNode(v, joinPointer(ptr, "then"))
		if err != nil {
			return err
		}
		node.thenS = child
	}
	if v, ok := obj["else"]; ok {
		child, err := c.compileNode(v, joinPointer(ptr, "else"))
		if err != nil {
			return err
		}
		node.elseS = child
	}

	return nil
}

func (c *compiler) compileSchemaArray(raw any, keyword, ptr string) ([]*schemaNode, error) {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%s at %s must be a non-empty array", keyword, ptr)
	}
	out := make([]*schemaNode, len(arr))
	for i, item := range arr {
		child, err := c.compileNode(item, joinPointer(ptr, keyword, strconv.Itoa(i)))
		if err != nil {
			return nil, err
		}
		out[i] = child
	}
	return out, nil
}

func parseTypes(raw any, ptr string) ([]string, error) {
	switch v := raw.(type) {
	case string:
		if !isValidJSONType(v) {
			return nil, fmt.Errorf("invalid type %q at %s", v, ptr)
		}
		return []string{v}, nil
	case []any:
		if len(v) == 0 {
			return nil, fmt.Errorf("type array at %s must not be empty", ptr)
		}
		out := make([]string, 0, len(v))
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok || !isValidJSONType(s) {
				return nil, fmt.Errorf("invalid type entry %v at %s", elem, ptr)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("type at %s must be a string or array of strings", ptr)
	}
}

func isValidJSONType(t string) bool {
	switch t {
	case "object", "array", "string", "number", "integer", "boolean", "null":
		return true
	default:
		return false
	}
}

// parseCountBound parses a non-negative integer JSON Schema count bound
// (minLength, maxLength, minItems, maxItems, minProperties, maxProperties),
// rejecting negative or non-integral values and saturating positive integers
// exceeding math.MaxInt to math.MaxInt.
func parseCountBound(v any, keyword, ptr string) (int, error) {
	r, ok := toRat(v)
	if !ok || !r.IsInt() || r.Sign() < 0 {
		return 0, fmt.Errorf("%s at %s must be a non-negative integer", keyword, ptr)
	}
	maxInt := big.NewInt(int64(math.MaxInt))
	num := r.Num()
	if num.Cmp(maxInt) > 0 {
		return math.MaxInt, nil
	}
	return int(num.Int64()), nil
}

func joinPointer(base string, segs ...string) string {
	var b strings.Builder
	b.WriteString(base)
	for _, s := range segs {
		b.WriteByte('/')
		s = strings.ReplaceAll(s, "~", "~0")
		s = strings.ReplaceAll(s, "/", "~1")
		b.WriteString(s)
	}
	return b.String()
}

// Validate validates a decoded JSON value against the compiled schema.
// A nil CompiledSchema accepts any value.
func (cs *CompiledSchema) Validate(v any) error {
	if cs == nil || cs.root == nil {
		return nil
	}
	causes := cs.root.validate(v, nil)
	if len(causes) == 0 {
		return nil
	}
	if len(causes) == 1 {
		return causes[0]
	}
	return &ValidationError{
		SchemaLocation: cs.root.ptr,
		Causes:         causes,
	}
}

// Normalize applies conservative, schema-guided normalization to a decoded JSON
// value before Validate:
//   - Strips object properties whose value is null when the property is not
//     listed in required and its declared schema does not allow null.
//   - Coerces string values to integer, number, or boolean when the declared
//     schema expects that scalar type, does not allow string, and the trimmed
//     string parses cleanly without loss of precision.
//   - Recurses across nested object properties, array items, allOf, $ref, and
//     unambiguous nullable anyOf/oneOf wrappers while skipping ambiguous
//     combinator branches (multi-branch non-null oneOf/anyOf, not, if/then/else).
//
// Normalize is clone-on-write: when no change is needed it returns (v, false)
// without mutating or allocating copies of maps or slices.
func (cs *CompiledSchema) Normalize(v any) (any, bool) {
	if cs == nil || cs.root == nil {
		return v, false
	}
	return cs.root.normalize(v, nil)
}

// PropertyType describes the resolved JSON Schema type of a top-level object
// property for read-only inspection (such as XML parameter parsing).
type PropertyType struct {
	Type     string
	Nullable bool
}

// PropertyTypes resolves top-level object properties (following $ref, allOf,
// and unambiguous nullable anyOf/oneOf wrappers) into a read-only map of
// property names to their resolved concrete type and nullability.
//
// Ambiguous unions (such as schemas allowing "string" alongside another type,
// allowing more than one non-null concrete type, or using not/if/then/else)
// are omitted from the returned map.
func (cs *CompiledSchema) PropertyTypes() map[string]PropertyType {
	if cs == nil || cs.root == nil {
		return nil
	}
	collected := make(map[string][]*schemaNode)
	collectTopLevelProperties(cs.root, collected, make(map[*schemaNode]bool))
	if len(collected) == 0 {
		return nil
	}
	out := make(map[string]PropertyType, len(collected))
	for name, nodes := range collected {
		var acc resolvedType
		for _, node := range nodes {
			acc = intersectResolvedType(acc, resolveNodeType(node, make(map[*schemaNode]bool)))
			if acc.ambiguous {
				break
			}
		}
		if !acc.ambiguous && acc.hasType && acc.concrete != "" {
			out[name] = PropertyType{
				Type:     acc.concrete,
				Nullable: acc.allowsNull,
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func collectTopLevelProperties(n *schemaNode, out map[string][]*schemaNode, seen map[*schemaNode]bool) {
	if n == nil || n.boolSchema != nil || seen[n] {
		return
	}
	if n.not != nil || n.ifS != nil || n.thenS != nil || n.elseS != nil {
		return
	}
	seen[n] = true
	defer delete(seen, n)

	if n.ref != nil {
		collectTopLevelProperties(n.ref, out, seen)
	}
	for _, k := range n.propKeys {
		out[k] = append(out[k], n.properties[k])
	}
	for _, sub := range n.allOf {
		collectTopLevelProperties(sub, out, seen)
	}
	if unwrapped, _, ok := n.unwrapNullableUnion(); ok {
		collectTopLevelProperties(unwrapped, out, seen)
	}
}

type resolvedType struct {
	hasType    bool
	concrete   string
	allowsNull bool
	ambiguous  bool
}

func intersectResolvedType(a, b resolvedType) resolvedType {
	if a.ambiguous || b.ambiguous {
		return resolvedType{ambiguous: true}
	}
	if !a.hasType {
		return b
	}
	if !b.hasType {
		return a
	}
	allowsNull := a.allowsNull && b.allowsNull
	if a.concrete == b.concrete {
		return resolvedType{hasType: true, concrete: a.concrete, allowsNull: allowsNull}
	}
	if a.concrete == "null" && b.allowsNull {
		return resolvedType{hasType: true, concrete: "null", allowsNull: allowsNull}
	}
	if b.concrete == "null" && a.allowsNull {
		return resolvedType{hasType: true, concrete: "null", allowsNull: allowsNull}
	}
	return resolvedType{ambiguous: true}
}

func resolveNodeType(n *schemaNode, seen map[*schemaNode]bool) resolvedType {
	if n == nil || n.boolSchema != nil || seen[n] {
		return resolvedType{}
	}
	if n.not != nil || n.ifS != nil || n.thenS != nil || n.elseS != nil {
		return resolvedType{ambiguous: true}
	}
	seen[n] = true
	defer delete(seen, n)

	var acc resolvedType

	if len(n.types) > 0 {
		var concrete string
		var allowsNull bool
		for _, t := range n.types {
			if t == "null" {
				allowsNull = true
				continue
			}
			if concrete == "" {
				concrete = t
			} else if concrete != t {
				return resolvedType{ambiguous: true}
			}
		}
		if concrete == "" && allowsNull {
			concrete = "null"
		}
		acc = intersectResolvedType(acc, resolvedType{
			hasType:    concrete != "",
			concrete:   concrete,
			allowsNull: allowsNull,
		})
		if acc.ambiguous {
			return acc
		}
	}

	if n.ref != nil {
		acc = intersectResolvedType(acc, resolveNodeType(n.ref, seen))
		if acc.ambiguous {
			return acc
		}
	}

	for _, sub := range n.allOf {
		acc = intersectResolvedType(acc, resolveNodeType(sub, seen))
		if acc.ambiguous {
			return acc
		}
	}

	if len(n.anyOf) > 0 || len(n.oneOf) > 0 {
		unwrapped, nullCount, ok := n.unwrapNullableUnion()
		if !ok {
			return resolvedType{ambiguous: true}
		}
		sub := resolveNodeType(unwrapped, seen)
		if sub.ambiguous {
			return sub
		}
		if sub.hasType {
			if len(n.anyOf) > 0 {
				sub.allowsNull = true
			} else {
				// oneOf matches null only when exactly one branch matches null.
				sub.allowsNull = nullCount == 1 && !sub.allowsNull
			}
			acc = intersectResolvedType(acc, sub)
		}
	}

	return acc
}

// unwrapNullableUnion unwraps an unambiguous nullable anyOf or oneOf wrapper
// containing exactly one non-null branch and one or more null-only branches.
func (n *schemaNode) unwrapNullableUnion() (nonNull *schemaNode, nullCount int, ok bool) {
	if n == nil || n.boolSchema != nil {
		return nil, 0, false
	}
	if n.not != nil || n.ifS != nil || n.thenS != nil || n.elseS != nil {
		return nil, 0, false
	}
	hasAny := len(n.anyOf) > 0
	hasOne := len(n.oneOf) > 0
	if hasAny == hasOne {
		return nil, 0, false
	}
	branches := n.anyOf
	if hasOne {
		branches = n.oneOf
	}
	for _, b := range branches {
		if isNullOnlySchema(b, nil) {
			nullCount++
			continue
		}
		if nonNull != nil {
			return nil, 0, false
		}
		nonNull = b
	}
	if nullCount == 0 || nonNull == nil {
		return nil, 0, false
	}
	return nonNull, nullCount, true
}

func isNullOnlySchema(n *schemaNode, seen map[*schemaNode]bool) bool {
	if n == nil || n.boolSchema != nil {
		return false
	}
	if n.not != nil || n.ifS != nil || n.thenS != nil || n.elseS != nil {
		return false
	}
	if seen[n] {
		return false
	}
	if n.ref != nil || len(n.allOf) > 0 || len(n.anyOf) > 0 || len(n.oneOf) > 0 {
		if seen == nil {
			seen = make(map[*schemaNode]bool)
		}
		seen[n] = true
		defer delete(seen, n)
	}

	if len(n.types) > 0 {
		for _, t := range n.types {
			if t != "null" {
				return false
			}
		}
		return true
	}
	if n.hasConst {
		return n.constVal == nil
	}
	if n.hasEnum {
		if len(n.enumVals) == 0 {
			return false
		}
		for _, v := range n.enumVals {
			if v != nil {
				return false
			}
		}
		return true
	}
	if n.ref != nil {
		return isNullOnlySchema(n.ref, seen)
	}
	if len(n.allOf) > 0 {
		for _, sub := range n.allOf {
			if isNullOnlySchema(sub, seen) {
				return true
			}
		}
		return false
	}
	if len(n.anyOf) > 0 && len(n.oneOf) == 0 {
		for _, sub := range n.anyOf {
			if !isNullOnlySchema(sub, seen) {
				return false
			}
		}
		return true
	}
	if len(n.oneOf) == 1 && len(n.anyOf) == 0 {
		return isNullOnlySchema(n.oneOf[0], seen)
	}
	return false
}

// ParseExactInt64 parses an exact base-10 JSON integer string (no leading or
// trailing whitespace, no leading '+', no leading zeros except "0"/"-0", no
// fractional part or exponent) into an int64.
func ParseExactInt64(s string) (int64, bool) {
	if !isExactBase10IntString(s) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func isExactBase10IntString(s string) bool {
	if len(s) == 0 {
		return false
	}
	i := 0
	if s[0] == '-' {
		i = 1
		if len(s) == 1 {
			return false
		}
	}
	digits := s[i:]
	if len(digits) > 1 && digits[0] == '0' {
		return false
	}
	for j := 0; j < len(digits); j++ {
		if digits[j] < '0' || digits[j] > '9' {
			return false
		}
	}
	return true
}

func (n *schemaNode) normalize(v any, extraPolicy *objectNullPolicy) (any, bool) {
	return n.normalizeWithSeen(v, extraPolicy, nil)
}

func (n *schemaNode) normalizeWithSeen(v any, extraPolicy *objectNullPolicy, seen map[*schemaNode]bool) (any, bool) {
	if n == nil || n.boolSchema != nil || seen[n] {
		return v, false
	}
	cur := v
	changed := false

	// Collect effective object null policy across this node, $ref, allOf, and
	// unambiguous nullable unions so optional-null stripping respects required
	// keys, minProperties, combinators, conditionals, and dependentRequired from
	// sibling branches.
	var policy objectNullPolicy
	var policyPtr *objectNullPolicy
	if _, isObj := cur.(map[string]any); isObj {
		if extraPolicy != nil {
			policy = *extraPolicy
		} else {
			policy = collectObjectNullPolicy(n)
		}
		policyPtr = &policy
	}

	nextSeen := seen
	if n.ref != nil || len(n.allOf) > 0 || len(n.anyOf) > 0 || len(n.oneOf) > 0 {
		if nextSeen == nil {
			nextSeen = make(map[*schemaNode]bool)
		}
		nextSeen[n] = true
		defer delete(nextSeen, n)
	}

	if n.ref != nil {
		if next, ok := n.ref.normalizeWithSeen(cur, policyPtr, nextSeen); ok {
			cur = next
			changed = true
		}
	}

	switch tv := cur.(type) {
	case map[string]any:
		if next, ok := n.normalizeObject(tv, policy); ok {
			cur = next
			changed = true
		}
	case []any:
		if next, ok := n.normalizeArray(tv); ok {
			cur = next
			changed = true
		}
	case string:
		if !n.hasAmbiguousCombinator() {
			if next, ok := coerceScalarString(tv, n.types); ok {
				cur = next
				changed = true
			}
		}
	}

	// Recurse into unambiguous allOf branches while skipping ambiguous oneOf,
	// anyOf, not, and conditional if/then/else branches.
	for _, sub := range n.allOf {
		if next, ok := sub.normalizeWithSeen(cur, policyPtr, nextSeen); ok {
			cur = next
			changed = true
		}
	}

	// Delegate normalization to the single non-null branch of an unambiguous
	// nullable anyOf or oneOf wrapper when not/if/then/else are absent and only
	// one of anyOf or oneOf is present.
	if unwrapped, _, ok := n.unwrapNullableUnion(); ok {
		if next, ok := unwrapped.normalizeWithSeen(cur, policyPtr, nextSeen); ok {
			cur = next
			changed = true
		}
	}

	return cur, changed
}

func (n *schemaNode) hasAmbiguousCombinator() bool {
	return len(n.oneOf) > 0 || len(n.anyOf) > 0 || n.not != nil || n.ifS != nil || n.thenS != nil || n.elseS != nil
}

type objectNullPolicy struct {
	required             map[string]bool
	minProperties        int
	disableNullStripping bool
}

func collectObjectNullPolicy(n *schemaNode) objectNullPolicy {
	var out objectNullPolicy
	visited := make(map[*schemaNode]bool)
	var walk func(cur *schemaNode)
	walk = func(cur *schemaNode) {
		if cur == nil || cur.boolSchema != nil || visited[cur] {
			return
		}
		visited[cur] = true
		if len(cur.required) > 0 {
			if out.required == nil {
				out.required = make(map[string]bool, len(cur.required))
			}
			for _, k := range cur.required {
				out.required[k] = true
			}
		}
		if cur.hasMinProperties && cur.minProperties > out.minProperties {
			out.minProperties = cur.minProperties
		}
		unwrapped, _, isNullableUnion := cur.unwrapNullableUnion()
		if (!isNullableUnion && (len(cur.anyOf) > 0 || len(cur.oneOf) > 0)) ||
			cur.not != nil ||
			cur.ifS != nil || cur.thenS != nil || cur.elseS != nil ||
			len(cur.dependentRequired) > 0 {
			out.disableNullStripping = true
		}
		if cur.ref != nil {
			walk(cur.ref)
		}
		for _, sub := range cur.allOf {
			walk(sub)
		}
		if isNullableUnion {
			walk(unwrapped)
		}
	}
	walk(n)
	return out
}

func (n *schemaNode) normalizeObject(obj map[string]any, policy objectNullPolicy) (map[string]any, bool) {
	if len(obj) == 0 {
		return obj, false
	}
	if len(n.properties) == 0 && len(n.patternProperties) == 0 && n.additionalPropsNode == nil {
		return obj, false
	}

	allowNullStrip := !policy.disableNullStripping
	if allowNullStrip && policy.minProperties > 0 {
		candidateNulls := 0
		for k, val := range obj {
			if val != nil || policy.required[k] {
				continue
			}
			propSchema := n.propertySchemaForNormalize(k)
			if shouldStripOptionalNull(propSchema) {
				candidateNulls++
			}
		}
		if len(obj)-candidateNulls < policy.minProperties {
			allowNullStrip = false
		}
	}

	var out map[string]any
	ensureCopy := func() {
		if out != nil {
			return
		}
		out = make(map[string]any, len(obj))
		for k, v := range obj {
			out[k] = v
		}
	}

	for k, val := range obj {
		propSchema := n.propertySchemaForNormalize(k)
		if propSchema == nil {
			continue
		}
		if val == nil {
			if allowNullStrip && !policy.required[k] && shouldStripOptionalNull(propSchema) {
				ensureCopy()
				delete(out, k)
			}
			continue
		}
		if next, ok := propSchema.normalize(val, nil); ok {
			ensureCopy()
			out[k] = next
		}
	}

	if out == nil {
		return obj, false
	}
	return out, true
}

func (n *schemaNode) propertySchemaForNormalize(key string) *schemaNode {
	if n.properties != nil {
		if prop, ok := n.properties[key]; ok {
			return prop
		}
	}
	if len(n.patternProperties) > 0 {
		var matched *schemaNode
		for _, pp := range n.patternProperties {
			if pp.re.MatchString(key) {
				if matched != nil {
					// Ambiguous multi-pattern match: skip normalization for this key.
					return nil
				}
				matched = pp.schema
			}
		}
		if matched != nil {
			return matched
		}
	}
	if n.hasAdditionalProps && n.additionalPropsNode != nil {
		return n.additionalPropsNode
	}
	return nil
}

// shouldStripOptionalNull reports whether a non-required property with value
// null should be stripped. Returns false when the schema allows null (including
// via type arrays, enum, const, empty schemas, or anyOf/oneOf) or when the
// property is forbidden by a boolean false schema.
func shouldStripOptionalNull(prop *schemaNode) bool {
	if prop == nil {
		return false
	}
	if prop.boolSchema != nil {
		// true schema allows null; false schema forbids the property outright.
		return false
	}
	return len(prop.validate(nil, nil)) > 0
}

func (n *schemaNode) normalizeArray(arr []any) ([]any, bool) {
	if len(arr) == 0 || (len(n.prefixItems) == 0 && n.items == nil) {
		return arr, false
	}
	var out []any
	for i, elem := range arr {
		var sub *schemaNode
		if i < len(n.prefixItems) {
			sub = n.prefixItems[i]
		} else if n.items != nil {
			sub = n.items
		}
		if sub == nil {
			continue
		}
		if next, ok := sub.normalize(elem, nil); ok {
			if out == nil {
				out = make([]any, len(arr))
				copy(out, arr)
			}
			out[i] = next
		}
	}
	if out == nil {
		return arr, false
	}
	return out, true
}

func coerceScalarString(s string, types []string) (any, bool) {
	if len(types) == 0 {
		return s, false
	}
	var allowString, allowBool, allowInt, allowNum, allowOther bool
	for _, t := range types {
		switch t {
		case "string":
			allowString = true
		case "boolean":
			allowBool = true
		case "integer":
			allowInt = true
		case "number":
			allowNum = true
		case "null":
			// Nullable scalar union like ["integer", "null"] is unambiguous.
		default:
			allowOther = true
		}
	}
	if allowString || allowOther || (!allowBool && !allowInt && !allowNum) {
		return s, false
	}
	if allowBool && (allowInt || allowNum) {
		return s, false
	}

	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return s, false
	}

	if allowBool {
		switch trimmed {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}

	if allowInt || allowNum {
		numVal, err := DecodeStrictJSONValue([]byte(trimmed))
		if err != nil {
			return s, false
		}
		num, ok := numVal.(json.Number)
		if !ok {
			return s, false
		}
		numStr := string(num)
		if allowInt && canExpandIntCoercion(numStr) {
			if r, ok := toRat(num); ok && r.IsInt() {
				intVal := r.Num()
				if intVal.BitLen() <= maxCoerceIntBits {
					expanded := intVal.String()
					digits := strings.TrimPrefix(expanded, "-")
					if len(digits) <= maxCoerceIntDigits {
						return json.Number(expanded), true
					}
				}
			}
		}
		if allowNum && safeDecimalExponent(numStr) {
			return num, true
		}
	}

	return s, false
}

const (
	maxCoerceIntExponent = 30
	maxCoerceIntDigits   = 64
	maxCoerceIntBits     = 216
)

func canExpandIntCoercion(s string) bool {
	idx := strings.IndexAny(s, "eE")
	if idx < 0 {
		return len(s) <= 4096
	}
	exp, err := strconv.Atoi(s[idx+1:])
	if err != nil {
		return false
	}
	return exp >= -maxCoerceIntExponent && exp <= maxCoerceIntExponent
}

func (n *schemaNode) validate(v any, loc []string) []*ValidationError {
	if n == nil {
		return nil
	}
	if n.boolSchema != nil {
		if !*n.boolSchema {
			return []*ValidationError{{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindFalseSchema{},
			}}
		}
		return nil
	}

	var errs []*ValidationError

	if n.ref != nil {
		errs = append(errs, n.ref.validate(v, loc)...)
	}

	if len(n.types) > 0 {
		gotType := jsonTypeOf(v)
		if !matchesAnyType(v, gotType, n.types) {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindType{Got: gotType, Want: n.types},
			})
		}
	}

	if n.hasConst {
		if !jsonEqual(v, n.constVal) {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindConst{Want: n.constVal},
			})
		}
	}

	if n.hasEnum {
		matched := false
		for _, ev := range n.enumVals {
			if jsonEqual(v, ev) {
				matched = true
				break
			}
		}
		if !matched {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindEnum{Got: v, Want: n.enumVals},
			})
		}
	}

	// Type-specific keywords
	switch tv := v.(type) {
	case map[string]any:
		errs = append(errs, n.validateObject(tv, loc)...)
	case []any:
		errs = append(errs, n.validateArray(tv, loc)...)
	case string:
		errs = append(errs, n.validateString(tv, loc)...)
	default:
		if r, ok := toRat(v); ok {
			errs = append(errs, n.validateNumber(r, loc)...)
		}
	}

	// Combinators
	for _, sub := range n.allOf {
		errs = append(errs, sub.validate(v, loc)...)
	}

	if len(n.anyOf) > 0 {
		matched := false
		for _, sub := range n.anyOf {
			if len(sub.validate(v, loc)) == 0 {
				matched = true
				break
			}
		}
		if !matched {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindGeneric{Message: "anyOf failed"},
			})
		}
	}

	if len(n.oneOf) > 0 {
		matches := 0
		for _, sub := range n.oneOf {
			if len(sub.validate(v, loc)) == 0 {
				matches++
			}
		}
		if matches != 1 {
			msg := "oneOf failed, none matched"
			if matches > 1 {
				msg = fmt.Sprintf("oneOf failed, %d matched", matches)
			}
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindGeneric{Message: msg},
			})
		}
	}

	if n.not != nil {
		if len(n.not.validate(v, loc)) == 0 {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindGeneric{Message: "not failed"},
			})
		}
	}

	if n.ifS != nil {
		if len(n.ifS.validate(v, loc)) == 0 {
			if n.thenS != nil {
				errs = append(errs, n.thenS.validate(v, loc)...)
			}
		} else {
			if n.elseS != nil {
				errs = append(errs, n.elseS.validate(v, loc)...)
			}
		}
	}

	return errs
}

func (n *schemaNode) validateObject(obj map[string]any, loc []string) []*ValidationError {
	var errs []*ValidationError

	if n.hasMinProperties && len(obj) < n.minProperties {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindMinProperties{Want: n.minProperties, Got: len(obj)},
		})
	}
	if n.hasMaxProperties && len(obj) > n.maxProperties {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindMaxProperties{Want: n.maxProperties, Got: len(obj)},
		})
	}

	if len(n.required) > 0 {
		var missing []string
		for _, req := range n.required {
			if _, ok := obj[req]; !ok {
				missing = append(missing, req)
			}
		}
		if len(missing) > 0 {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindRequired{Missing: missing},
			})
		}
	}

	for _, trigger := range n.dependentRequiredKeys {
		if _, ok := obj[trigger]; !ok {
			continue
		}
		var missing []string
		var seen map[string]struct{}
		for _, req := range n.dependentRequired[trigger] {
			if _, ok := obj[req]; ok {
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(n.dependentRequired[trigger]))
			}
			if _, dup := seen[req]; dup {
				continue
			}
			seen[req] = struct{}{}
			missing = append(missing, req)
		}
		if len(missing) > 0 {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindDependentRequired{Property: trigger, Missing: missing},
			})
		}
	}

	// Validate declared properties in deterministic sorted order.
	for _, k := range n.propKeys {
		val, ok := obj[k]
		if !ok {
			continue
		}
		childLoc := appendLoc(loc, k)
		errs = append(errs, n.properties[k].validate(val, childLoc)...)
	}

	// Check patternProperties and additionalProperties in deterministic sorted key order.
	if len(n.patternProperties) > 0 || n.hasAdditionalProps {
		objKeys := make([]string, 0, len(obj))
		for k := range obj {
			objKeys = append(objKeys, k)
		}
		sort.Strings(objKeys)

		var extraKeys []string
		for _, k := range objKeys {
			val := obj[k]
			matched := false
			if n.properties != nil {
				if _, ok := n.properties[k]; ok {
					matched = true
				}
			}
			for _, pp := range n.patternProperties {
				if pp.re.MatchString(k) {
					matched = true
					childLoc := appendLoc(loc, k)
					errs = append(errs, pp.schema.validate(val, childLoc)...)
				}
			}
			if !matched && n.hasAdditionalProps {
				if n.additionalPropsBool != nil {
					if !*n.additionalPropsBool {
						extraKeys = append(extraKeys, k)
					}
				} else if n.additionalPropsNode != nil {
					childLoc := appendLoc(loc, k)
					errs = append(errs, n.additionalPropsNode.validate(val, childLoc)...)
				}
			}
		}
		if len(extraKeys) > 0 {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindAdditionalProperties{Properties: extraKeys},
			})
		}
	}

	return errs
}

func (n *schemaNode) validateArray(arr []any, loc []string) []*ValidationError {
	var errs []*ValidationError

	if n.hasMinItems && len(arr) < n.minItems {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindMinItems{Want: n.minItems, Got: len(arr)},
		})
	}
	if n.hasMaxItems && len(arr) > n.maxItems {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindMaxItems{Want: n.maxItems, Got: len(arr)},
		})
	}

	for i, elem := range arr {
		var sub *schemaNode
		if i < len(n.prefixItems) {
			sub = n.prefixItems[i]
		} else if n.items != nil {
			sub = n.items
		}
		if sub != nil {
			childLoc := appendLoc(loc, strconv.Itoa(i))
			errs = append(errs, sub.validate(elem, childLoc)...)
		}
	}

	if n.uniqueItems && len(arr) > 1 {
	outer:
		for i := 0; i < len(arr); i++ {
			for j := i + 1; j < len(arr); j++ {
				if jsonEqual(arr[i], arr[j]) {
					errs = append(errs, &ValidationError{
						InstanceLocation: cloneLoc(loc),
						SchemaLocation:   n.ptr,
						Kind:             kindUniqueItems{I: i, J: j},
					})
					break outer
				}
			}
		}
	}

	return errs
}

func (n *schemaNode) validateString(s string, loc []string) []*ValidationError {
	var errs []*ValidationError
	if n.hasMinLength || n.hasMaxLength {
		runeLen := utf8.RuneCountInString(s)
		if n.hasMinLength && runeLen < n.minLength {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindMinLength{Want: n.minLength, Got: runeLen},
			})
		}
		if n.hasMaxLength && runeLen > n.maxLength {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindMaxLength{Want: n.maxLength, Got: runeLen},
			})
		}
	}
	if n.patternRe != nil && !n.patternRe.MatchString(s) {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindPattern{Want: n.patternRaw},
		})
	}
	return errs
}

func (n *schemaNode) validateNumber(r *big.Rat, loc []string) []*ValidationError {
	var errs []*ValidationError
	if n.minimum != nil && r.Cmp(n.minimum) < 0 {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindMinimum{Want: n.minimum, Got: r},
		})
	}
	if n.maximum != nil && r.Cmp(n.maximum) > 0 {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindMaximum{Want: n.maximum, Got: r},
		})
	}
	if n.exclusiveMinimum != nil && r.Cmp(n.exclusiveMinimum) <= 0 {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindExclusiveMinimum{Want: n.exclusiveMinimum, Got: r},
		})
	}
	if n.exclusiveMaximum != nil && r.Cmp(n.exclusiveMaximum) >= 0 {
		errs = append(errs, &ValidationError{
			InstanceLocation: cloneLoc(loc),
			SchemaLocation:   n.ptr,
			Kind:             kindExclusiveMaximum{Want: n.exclusiveMaximum, Got: r},
		})
	}
	if n.multipleOf != nil {
		quot := new(big.Rat).Quo(r, n.multipleOf)
		if !quot.IsInt() {
			errs = append(errs, &ValidationError{
				InstanceLocation: cloneLoc(loc),
				SchemaLocation:   n.ptr,
				Kind:             kindMultipleOf{Want: n.multipleOf, Got: r},
			})
		}
	}
	return errs
}

func cloneLoc(loc []string) []string {
	if len(loc) == 0 {
		return nil
	}
	out := make([]string, len(loc))
	copy(out, loc)
	return out
}

func appendLoc(loc []string, seg string) []string {
	out := make([]string, len(loc)+1)
	copy(out, loc)
	out[len(loc)] = seg
	return out
}

func toRat(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case json.Number:
		s := string(n)
		if !safeDecimalExponent(s) {
			return nil, false
		}
		r, ok := new(big.Rat).SetString(s)
		return r, ok
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		r, ok := new(big.Rat).SetString(strconv.FormatFloat(n, 'g', -1, 64))
		return r, ok
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		r, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 32))
		return r, ok
	case int:
		return big.NewRat(int64(n), 1), true
	case int64:
		return big.NewRat(n, 1), true
	case int32:
		return big.NewRat(int64(n), 1), true
	case int16:
		return big.NewRat(int64(n), 1), true
	case int8:
		return big.NewRat(int64(n), 1), true
	case uint:
		return new(big.Rat).SetInt(new(big.Int).SetUint64(uint64(n))), true
	case uint64:
		return new(big.Rat).SetInt(new(big.Int).SetUint64(n)), true
	case uint32:
		return big.NewRat(int64(n), 1), true
	case uint16:
		return big.NewRat(int64(n), 1), true
	case uint8:
		return big.NewRat(int64(n), 1), true
	default:
		return nil, false
	}
}

// safeDecimalExponent prevents excessive memory allocation when parsing
// untrusted scientific-notation JSON numbers with huge exponents.
func safeDecimalExponent(s string) bool {
	idx := strings.IndexAny(s, "eE")
	if idx < 0 {
		return len(s) <= 4096
	}
	expStr := s[idx+1:]
	exp, err := strconv.Atoi(expStr)
	if err != nil {
		return false
	}
	return exp >= -10000 && exp <= 10000
}

func jsonTypeOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		if _, ok := toRat(v); ok {
			return "number"
		}
		return fmt.Sprintf("%T", v)
	}
}

func matchesAnyType(v any, got string, wants []string) bool {
	for _, w := range wants {
		if got == w {
			return true
		}
		if w == "integer" && got == "number" {
			if r, ok := toRat(v); ok && r.IsInt() {
				return true
			}
		}
	}
	return false
}

func jsonEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ra, oka := toRat(a); oka {
		rb, okb := toRat(b)
		return okb && ra.Cmp(rb) == 0
	}
	switch va := a.(type) {
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, valA := range va {
			valB, exists := vb[k]
			if !exists || !jsonEqual(valA, valB) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// DecodeStrictArguments parses tool call arguments, treating empty/whitespace
// payloads as "{}", rejecting duplicate keys at any nesting level, rejecting
// trailing tokens, and rejecting top-level null payloads.
func DecodeStrictArguments(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	val, err := DecodeStrictJSONValue(trimmed)
	if err != nil {
		return nil, err
	}
	if val == nil {
		return nil, errors.New("arguments must be a JSON object, got null")
	}
	return val, nil
}

// DecodeStrictJSONValue decodes a single JSON value using json.Number,
// rejecting duplicate object keys at every depth and any trailing tokens.
func DecodeStrictJSONValue(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := readStrictValue(dec, "")
	if err != nil {
		return nil, err
	}
	if _, trailingErr := dec.Token(); !errors.Is(trailingErr, io.EOF) {
		return nil, errors.New("unexpected trailing tokens after JSON value")
	}
	return val, nil
}

func readStrictValue(dec *json.Decoder, path string) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("malformed JSON: %w", err)
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := map[string]any{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("malformed JSON object: %w", err)
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("malformed JSON object key")
			}
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			if _, dup := obj[key]; dup {
				return nil, fmt.Errorf("duplicate key %q", childPath)
			}
			val, err := readStrictValue(dec, childPath)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return nil, errors.New("malformed JSON object: missing closing brace")
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		idx := 0
		for dec.More() {
			childPath := fmt.Sprintf("[%d]", idx)
			if path != "" {
				childPath = fmt.Sprintf("%s[%d]", path, idx)
			}
			val, err := readStrictValue(dec, childPath)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
			idx++
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return nil, errors.New("malformed JSON array: missing closing bracket")
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// FormatValidationError converts a ValidationError tree into a concise,
// single-paragraph error message naming field paths, violations, and allowed
// keys.
func FormatValidationError(toolName string, cs *CompiledSchema, err error) string {
	return fmt.Sprintf("invalid arguments for %s: %s. No action was taken.", toolName, FormatValidationReasons(cs, err))
}

// FormatValidationReasons formats up to maxValidationReasons unique leaf
// validation reasons joined by "; " (with a "(+N more)" suffix when truncated).
func FormatValidationReasons(cs *CompiledSchema, err error) string {
	var ve *ValidationError
	if !errors.As(err, &ve) {
		return singleLine(err.Error())
	}
	var leaves []*ValidationError
	collectLeaves(ve, &leaves)
	if len(leaves) == 0 {
		leaves = []*ValidationError{ve}
	}

	seen := make(map[string]bool, len(leaves))
	reasons := make([]string, 0, min(len(leaves), maxValidationReasons))
	omitted := 0
	for _, leaf := range leaves {
		msg := singleLine(FormatLeaf(leaf, cs))
		if msg == "" || seen[msg] {
			continue
		}
		seen[msg] = true
		if len(reasons) >= maxValidationReasons {
			omitted++
			continue
		}
		reasons = append(reasons, msg)
	}
	if len(reasons) == 0 {
		return "schema validation failed"
	}
	body := strings.Join(reasons, "; ")
	if omitted > 0 {
		body += fmt.Sprintf(" (+%d more)", omitted)
	}
	return body
}

func collectLeaves(ve *ValidationError, out *[]*ValidationError) {
	if ve == nil {
		return
	}
	if len(ve.Causes) == 0 {
		*out = append(*out, ve)
		return
	}
	for _, cause := range ve.Causes {
		collectLeaves(cause, out)
	}
}

// FormatLeaf formats a single leaf ValidationError into a concise human- and
// model-readable reason, including sorted allowed keys and JSON-formatted
// allowed enum values.
func FormatLeaf(ve *ValidationError, cs *CompiledSchema) string {
	path := formatInstancePath(ve.InstanceLocation)
	switch k := ve.Kind.(type) {
	case kindRequired:
		missing := slicesCloneSorted(k.Missing)
		quoted := quoteStrings(missing)
		noun := "field"
		if len(quoted) > 1 {
			noun = "fields"
		}
		if path == "" {
			return fmt.Sprintf("missing required %s %s", noun, strings.Join(quoted, ", "))
		}
		return fmt.Sprintf("%s: missing required %s %s", path, noun, strings.Join(quoted, ", "))
	case kindDependentRequired:
		missing := slicesCloneSorted(k.Missing)
		quoted := quoteStrings(missing)
		noun := "field"
		if len(quoted) > 1 {
			noun = "fields"
		}
		if path == "" {
			return fmt.Sprintf("property %q requires %s %s", k.Property, noun, strings.Join(quoted, ", "))
		}
		return fmt.Sprintf("%s: property %q requires %s %s", path, k.Property, noun, strings.Join(quoted, ", "))
	case kindAdditionalProperties:
		extra := slicesCloneSorted(k.Properties)
		quoted := quoteStrings(extra)
		noun := "field"
		if len(quoted) > 1 {
			noun = "fields"
		}
		allowed := AllowedKeysAt(cs, ve.SchemaLocation)
		var suffix string
		if len(allowed) > 0 {
			suffix = fmt.Sprintf(" (allowed: %s)", strings.Join(allowed, ", "))
		} else {
			suffix = " (no fields allowed)"
		}
		if path == "" {
			return fmt.Sprintf("unknown %s %s%s", noun, strings.Join(quoted, ", "), suffix)
		}
		return fmt.Sprintf("%s: unknown %s %s%s", path, noun, strings.Join(quoted, ", "), suffix)
	case kindType:
		want := strings.Join(k.Want, " or ")
		if path == "" {
			return fmt.Sprintf("expected %s, got %s", want, k.Got)
		}
		return fmt.Sprintf("field %q must be %s, got %s", path, want, k.Got)
	case kindEnum:
		vals := make([]string, 0, len(k.Want))
		for _, v := range k.Want {
			vals = append(vals, formatJSONValue(v))
		}
		gotStr := formatJSONValue(k.Got)
		if path == "" {
			return fmt.Sprintf("must be one of %s, got %s", strings.Join(vals, ", "), gotStr)
		}
		return fmt.Sprintf("field %q must be one of %s, got %s", path, strings.Join(vals, ", "), gotStr)
	case kindConst:
		return formatFieldConstraint(path, fmt.Sprintf("value must be %s", formatJSONValue(k.Want)))
	case kindMinimum:
		return formatFieldConstraint(path, fmt.Sprintf("must be >= %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case kindMaximum:
		return formatFieldConstraint(path, fmt.Sprintf("must be <= %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case kindExclusiveMinimum:
		return formatFieldConstraint(path, fmt.Sprintf("must be > %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case kindExclusiveMaximum:
		return formatFieldConstraint(path, fmt.Sprintf("must be < %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case kindMultipleOf:
		return formatFieldConstraint(path, fmt.Sprintf("must be a multiple of %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case kindMinItems:
		return formatFieldConstraint(path, fmt.Sprintf("must have at least %d item(s), got %d", k.Want, k.Got))
	case kindMaxItems:
		return formatFieldConstraint(path, fmt.Sprintf("must have at most %d item(s), got %d", k.Want, k.Got))
	case kindUniqueItems:
		return formatFieldConstraint(path, fmt.Sprintf("items at %d and %d are equal", k.I, k.J))
	case kindMinLength:
		return formatFieldConstraint(path, fmt.Sprintf("must be at least %d character(s), got %d", k.Want, k.Got))
	case kindMaxLength:
		return formatFieldConstraint(path, fmt.Sprintf("must be at most %d character(s), got %d", k.Want, k.Got))
	case kindPattern:
		return formatFieldConstraint(path, fmt.Sprintf("must match pattern %q", k.Want))
	case kindMinProperties:
		return formatFieldConstraint(path, fmt.Sprintf("minProperties: got %d, want %d", k.Got, k.Want))
	case kindMaxProperties:
		return formatFieldConstraint(path, fmt.Sprintf("maxProperties: got %d, want %d", k.Got, k.Want))
	case kindFalseSchema:
		return formatFieldConstraint(path, "false schema")
	case kindGeneric:
		return formatFieldConstraint(path, k.Message)
	default:
		return formatFieldConstraint(path, "invalid value")
	}
}

func formatJSONValue(v any) string {
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

func formatFieldConstraint(path, detail string) string {
	if path == "" {
		return detail
	}
	return fmt.Sprintf("field %q %s", path, detail)
}

func formatInstancePath(loc []string) string {
	if len(loc) == 0 {
		return ""
	}
	var b strings.Builder
	for _, seg := range loc {
		if _, err := strconv.Atoi(seg); err == nil {
			b.WriteByte('[')
			b.WriteString(seg)
			b.WriteByte(']')
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(seg)
	}
	return b.String()
}

func formatRat(r *big.Rat) string {
	if r == nil {
		return "?"
	}
	if r.IsInt() {
		return r.Num().String()
	}
	f, _ := r.Float64()
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func slicesCloneSorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func quoteStrings(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strconv.Quote(s)
	}
	return out
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

// AllowedKeysAt resolves the JSON Pointer fragment of schemaURL against cs.doc
// and returns the sorted property names declared on that object schema.
func AllowedKeysAt(cs *CompiledSchema, schemaURL string) []string {
	if cs == nil || cs.doc == nil {
		return nil
	}
	ptr := ""
	if _, frag, ok := strings.Cut(schemaURL, "#"); ok {
		ptr = frag
	}
	node := resolveJSONPointer(cs.doc, ptr)
	obj, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	props, ok := obj["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func resolveJSONPointer(doc any, ptr string) any {
	if ptr == "" || ptr == "/" {
		return doc
	}
	ptr = strings.TrimPrefix(ptr, "/")
	cur := doc
	for _, rawSeg := range strings.Split(ptr, "/") {
		seg := strings.ReplaceAll(strings.ReplaceAll(rawSeg, "~1", "/"), "~0", "~")
		if unescaped, err := url.PathUnescape(seg); err == nil {
			seg = unescaped
		}
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil
			}
			cur = node[idx]
		default:
			return nil
		}
	}
	return cur
}
