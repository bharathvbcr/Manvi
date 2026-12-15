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
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

const maxValidationReasons = 6

var defaultPrinter = message.NewPrinter(language.English)

// CompiledSchema caches a tool's compiled JSON Schema and its parsed document
// (used to look up allowed property names when formatting validation errors).
type CompiledSchema struct {
	schema *jsonschema.Schema
	doc    any
}

// denyExternalLoader blocks remote ($ref to http/https) and local filesystem
// ($ref to file://) schema resolution so untrusted schemas can only resolve
// local in-document references (such as #/$defs/...).
type denyExternalLoader struct{}

func (denyExternalLoader) Load(rawURL string) (any, error) {
	return nil, fmt.Errorf("external schema reference %q is not supported", rawURL)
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
	saturateLargeIntBounds(doc)
	uri := "schema://manvi/tools/" + url.PathEscape(toolName) + ".json"
	c := jsonschema.NewCompiler()
	c.UseLoader(denyExternalLoader{})
	if err := c.AddResource(uri, doc); err != nil {
		return nil, fmt.Errorf("tools: %q input schema could not be loaded: %w", toolName, err)
	}
	compiled, err := c.Compile(uri)
	if err != nil {
		return nil, fmt.Errorf("tools: %q input schema failed to compile: %w", toolName, err)
	}
	return &CompiledSchema{schema: compiled, doc: doc}, nil
}

// saturateLargeIntBounds clamps non-negative integral JSON Schema count bounds
// (minLength, maxLength, minItems, maxItems, minProperties, maxProperties)
// exceeding math.MaxInt to math.MaxInt. jsonschema/v6 converts these keywords
// to Go int, where values like 1e300 would otherwise overflow to 0.
func saturateLargeIntBounds(node any) {
	switch n := node.(type) {
	case map[string]any:
		for k, v := range n {
			switch k {
			case "minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties":
				if num, ok := v.(json.Number); ok {
					if r, ok := new(big.Rat).SetString(num.String()); ok && r.IsInt() && r.Sign() > 0 {
						maxRat := big.NewRat(int64(math.MaxInt), 1)
						if r.Cmp(maxRat) > 0 {
							n[k] = json.Number(strconv.Itoa(math.MaxInt))
						}
					}
				}
			default:
				saturateLargeIntBounds(v)
			}
		}
	case []any:
		for _, elem := range n {
			saturateLargeIntBounds(elem)
		}
	}
}

// Validate validates a decoded JSON value against the compiled schema.
// A nil CompiledSchema accepts any value.
func (cs *CompiledSchema) Validate(v any) error {
	if cs == nil || cs.schema == nil {
		return nil
	}
	return cs.schema.Validate(v)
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

// FormatValidationError converts a jsonschema ValidationError tree into a
// concise, single-paragraph error message naming field paths, violations,
// and allowed keys.
func FormatValidationError(toolName string, cs *CompiledSchema, err error) string {
	return fmt.Sprintf("invalid arguments for %s: %s. No action was taken.", toolName, FormatValidationReasons(cs, err))
}

// FormatValidationReasons formats up to maxValidationReasons unique leaf
// validation reasons joined by "; " (with a "(+N more)" suffix when truncated).
func FormatValidationReasons(cs *CompiledSchema, err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return singleLine(err.Error())
	}
	var leaves []*jsonschema.ValidationError
	collectLeaves(ve, &leaves)
	if len(leaves) == 0 {
		leaves = []*jsonschema.ValidationError{ve}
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

func collectLeaves(ve *jsonschema.ValidationError, out *[]*jsonschema.ValidationError) {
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

// FormatLeaf formats a single leaf jsonschema.ValidationError into a concise
// human- and model-readable reason, including sorted allowed keys and
// JSON-formatted allowed enum values.
func FormatLeaf(ve *jsonschema.ValidationError, cs *CompiledSchema) string {
	path := formatInstancePath(ve.InstanceLocation)
	switch k := ve.ErrorKind.(type) {
	case *kind.Required:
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
	case *kind.AdditionalProperties:
		extra := slicesCloneSorted(k.Properties)
		quoted := quoteStrings(extra)
		noun := "field"
		if len(quoted) > 1 {
			noun = "fields"
		}
		allowed := AllowedKeysAt(cs, ve.SchemaURL)
		suffix := ""
		if len(allowed) > 0 {
			suffix = fmt.Sprintf(" (allowed: %s)", strings.Join(allowed, ", "))
		} else {
			suffix = " (no fields allowed)"
		}
		if path == "" {
			return fmt.Sprintf("unknown %s %s%s", noun, strings.Join(quoted, ", "), suffix)
		}
		return fmt.Sprintf("%s: unknown %s %s%s", path, noun, strings.Join(quoted, ", "), suffix)
	case *kind.Type:
		want := strings.Join(k.Want, " or ")
		if path == "" {
			return fmt.Sprintf("expected %s, got %s", want, k.Got)
		}
		return fmt.Sprintf("field %q must be %s, got %s", path, want, k.Got)
	case *kind.Enum:
		vals := make([]string, 0, len(k.Want))
		for _, v := range k.Want {
			b, err := json.Marshal(v)
			if err == nil {
				vals = append(vals, string(b))
			} else {
				vals = append(vals, fmt.Sprint(v))
			}
		}
		gotStr := fmt.Sprint(k.Got)
		if b, err := json.Marshal(k.Got); err == nil {
			gotStr = string(b)
		}
		if path == "" {
			return fmt.Sprintf("must be one of %s, got %s", strings.Join(vals, ", "), gotStr)
		}
		return fmt.Sprintf("field %q must be one of %s, got %s", path, strings.Join(vals, ", "), gotStr)
	case *kind.Minimum:
		return formatFieldConstraint(path, fmt.Sprintf("must be >= %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case *kind.Maximum:
		return formatFieldConstraint(path, fmt.Sprintf("must be <= %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case *kind.ExclusiveMinimum:
		return formatFieldConstraint(path, fmt.Sprintf("must be > %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case *kind.ExclusiveMaximum:
		return formatFieldConstraint(path, fmt.Sprintf("must be < %s, got %s", formatRat(k.Want), formatRat(k.Got)))
	case *kind.MinItems:
		return formatFieldConstraint(path, fmt.Sprintf("must have at least %d item(s), got %d", k.Want, k.Got))
	case *kind.MaxItems:
		return formatFieldConstraint(path, fmt.Sprintf("must have at most %d item(s), got %d", k.Want, k.Got))
	case *kind.MinLength:
		return formatFieldConstraint(path, fmt.Sprintf("must be at least %d character(s), got %d", k.Want, k.Got))
	case *kind.MaxLength:
		return formatFieldConstraint(path, fmt.Sprintf("must be at most %d character(s), got %d", k.Want, k.Got))
	case *kind.Pattern:
		return formatFieldConstraint(path, fmt.Sprintf("must match pattern %q", k.Want))
	default:
		if ve.ErrorKind == nil {
			return formatFieldConstraint(path, "invalid value")
		}
		return formatFieldConstraint(path, ve.ErrorKind.LocalizedString(defaultPrinter))
	}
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
