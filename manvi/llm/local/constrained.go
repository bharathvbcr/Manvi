package local

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
)

func init() {
	if err := flags.DeclareRuntimeEnv(ConstrainedToolsEnvVar); err != nil {
		panic(err)
	}
}

// ConstrainedToolsEnvVar is the opt-in experiment switch that enables
// runtime-aware constrained local tool decoding (CRANE-style GBNF for
// llama.cpp and XGrammar guided_json for vLLM). It carries the MANVI_EXP_
// prefix because it is an experiment: default-off, and named so the
// experiment contract can adopt it without a rename. When unset or false,
// local requests keep their baseline unconstrained wire format.
const ConstrainedToolsEnvVar = "MANVI_EXP_LOCAL_CONSTRAINED_TOOLS"

const (
	maxConstrainedTools       = 64
	maxSchemaDepth            = 8
	maxObjectProperties       = 64
	maxGrammarRules           = 2048
	maxGrammarBytes           = 128 * 1024
	maxGuidedJSONBytes        = 64 * 1024
	maxConstraintCacheEntries = 64
	maxExactMinItems          = 8
)

var (
	errUnsupportedSchema  = errors.New("local constrained tools: unsupported JSON Schema keyword")
	errComplexityExceeded = errors.New("local constrained tools: schema complexity limit exceeded")
)

// unsupportedSchemaKeywords lists JSON Schema keywords that cannot be safely
// lowered into bounded GBNF or XGrammar tool constraints. Encountering any of
// these causes a clean fallback to unconstrained decoding.
var unsupportedSchemaKeywords = map[string]struct{}{
	"$ref":                  {},
	"$defs":                 {},
	"definitions":           {},
	"$dynamicRef":           {},
	"$recursiveRef":         {},
	"allOf":                 {},
	"not":                   {},
	"if":                    {},
	"then":                  {},
	"else":                  {},
	"dependentRequired":     {},
	"dependentSchemas":      {},
	"dependencies":          {},
	"patternProperties":     {},
	"propertyNames":         {},
	"unevaluatedProperties": {},
	"unevaluatedItems":      {},
	"contains":              {},
	"prefixItems":           {},
	"pattern":               {},
}

// schemaAnnotationKeywords lists pure JSON Schema metadata/annotation keywords
// that impose no validation constraints and may safely appear alongside anyOf
// or oneOf without being silently dropped by compileSchema.
var schemaAnnotationKeywords = map[string]struct{}{
	"title":       {},
	"description": {},
	"default":     {},
	"examples":    {},
	"$comment":    {},
	"deprecated":  {},
	"readOnly":    {},
	"writeOnly":   {},
	"$schema":     {},
	"$id":         {},
}

// ConstrainedToolsEnabled reports whether MANVI_EXP_LOCAL_CONSTRAINED_TOOLS
// is explicitly enabled in the process environment.
func ConstrainedToolsEnabled() bool {
	return localConstrainedToolsEnabled()
}

// ConstrainedToolsApplyOn reports whether this adapter attaches a decoding
// constraint for a server of runtime rt once constrained tools are enabled.
// llama.cpp is the only such runtime: on every other one the constraint fields
// are cleared and the request goes out unconstrained, so a caller recording
// whether a run was constrained asks this rather than reading the opt-in.
func ConstrainedToolsApplyOn(rt Runtime) bool {
	return rt == RuntimeLlamaCPP
}

// constrainedToolsEnabled reports whether constrained local tool decoding is
// enabled either via Adapter Config or via MANVI_EXP_LOCAL_CONSTRAINED_TOOLS.
func (a *Adapter) constrainedToolsEnabled() bool {
	return a.cfg.ConstrainedTools || localConstrainedToolsEnabled()
}

// localConstrainedToolsEnabled reports whether MANVI_EXP_LOCAL_CONSTRAINED_TOOLS
// is explicitly enabled by the operator.
func localConstrainedToolsEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(ConstrainedToolsEnvVar)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type constraintCacheKey struct {
	runtime                Runtime
	assumeReasoningPrefill bool
	toolHash               [sha256.Size]byte
}

type compiledConstraint struct {
	grammar    string
	guidedJSON []byte
	err        error
}

// constraintCache caches compiled GBNF grammars and vLLM guided_json schemas
// (as well as negative fallback results) keyed by runtime and offered tool-set
// hash so repeated agent steps do not recompile constraints.
type constraintCache struct {
	mu           sync.Mutex
	entries      map[constraintCacheKey]compiledConstraint
	compilations int64
}

func newConstraintCache() *constraintCache {
	return &constraintCache{
		entries: make(map[constraintCacheKey]compiledConstraint),
	}
}

func (c *constraintCache) getOrCompile(rt Runtime, assumePrefill bool, tools []llm.ToolSchema) compiledConstraint {
	key := constraintCacheKey{
		runtime:                rt,
		assumeReasoningPrefill: assumePrefill,
		toolHash:               hashToolSchemas(tools),
	}
	c.mu.Lock()
	if hit, ok := c.entries[key]; ok {
		c.mu.Unlock()
		return hit
	}
	c.mu.Unlock()

	var result compiledConstraint
	switch rt {
	case RuntimeLlamaCPP:
		g, err := compileLlamaCPPGrammar(tools, assumePrefill)
		result = compiledConstraint{grammar: g, err: err}
	case RuntimeVLLM:
		gj, err := compileVLLMGuidedJSON(tools)
		result = compiledConstraint{guidedJSON: gj, err: err}
	default:
		result = compiledConstraint{err: fmt.Errorf("local constrained tools: unsupported runtime %q", rt)}
	}

	c.mu.Lock()
	if len(c.entries) >= maxConstraintCacheEntries {
		// Bounded cache: reset when full so long-lived `manvi serve` processes
		// cannot grow unboundedly across changing MCP tool surfaces.
		clear(c.entries)
	}
	c.entries[key] = result
	c.compilations++
	c.mu.Unlock()
	return result
}

func hashToolSchemas(tools []llm.ToolSchema) [sha256.Size]byte {
	h := sha256.New()
	for _, t := range tools {
		_, _ = h.Write([]byte(t.Name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(bytes.TrimSpace(t.InputSchema))
		_, _ = h.Write([]byte{0})
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// constrainedToolsSkipPrefix opens every reason a switched-on request went
// out unconstrained, so an operator reading a notice knows which switch it is
// about.
const constrainedToolsSkipPrefix = "constrained local tool decoding (" + ConstrainedToolsEnvVar + ") not applied: "

// maxReportedConstraintSkips bounds the reasons an adapter remembers having
// reported. Past it the set is cleared, so a reason may be reported again
// rather than the set growing for the life of a serve process.
const maxReportedConstraintSkips = 64

// applyConstrainedTools attaches runtime-specific constrained-decoding wire
// fields when MANVI_EXP_LOCAL_CONSTRAINED_TOOLS is enabled and the request
// can carry them, and returns why it did not when the switch is on and the
// request goes out unconstrained ("" when it was constrained, or when nothing
// was asked of it). mode is the tool mode the request will be sent in.
//
// Only llama.cpp in text-fallback tool mode is constrained: llama-server
// refuses a grammar alongside a wire tools array or a response_format schema,
// and the vLLM arm is refused until it is ported to structured_outputs, given
// a plain-answer branch and tested live, so a vLLM request is sent as the
// baseline (compileVLLMGuidedJSON and Request.GuidedJSON stay, unwired here).
// req.ResponseFormat is left as the caller set it: openaicompat owns the rule
// that a text-prompt tool step (the only kind a grammar rides) omits it from
// the wire, and reports the omission in Decoding.ResponseFormatOmitted.
// NoToolCalls requests and empty tool lists have no tool call to constrain and
// report nothing.
func (a *Adapter) applyConstrainedTools(req *llm.Request, mode openaicompat.ToolMode) string {
	if req.NoToolCalls || len(req.Tools) == 0 {
		clearConstraintFields(req)
		return ""
	}
	rt, _, _, ok := a.cachedRuntime()
	enabled := a.constrainedToolsEnabled()
	if !ok || !ConstrainedToolsApplyOn(rt) {
		clearConstraintFields(req)
		if !enabled {
			return ""
		}
		switch {
		case !ok:
			return constrainedToolsSkipPrefix + "the local server's runtime has not been identified"
		case rt == RuntimeVLLM:
			return constrainedToolsSkipPrefix + "constrained decoding unsupported on vLLM"
		default:
			return constrainedToolsSkipPrefix + fmt.Sprintf("constrained decoding unsupported on runtime %q", rt)
		}
	}
	req.GuidedJSON = nil
	if reason, rejected := a.grammarRejectionReason(); rejected {
		clearConstraintFields(req)
		if !enabled {
			return ""
		}
		return constrainedToolsSkipPrefix + reason
	}
	if !enabled {
		return ""
	}
	if strings.TrimSpace(req.Grammar) != "" {
		return ""
	}
	if mode != openaicompat.ToolModeTextFallback {
		return constrainedToolsSkipPrefix + "llama.cpp takes a grammar only in text-prompt tool mode, and this model is sent native tools"
	}
	if a.constrainedCache == nil {
		a.constrainedCache = newConstraintCache()
	}
	compiled := a.constrainedCache.getOrCompile(RuntimeLlamaCPP, a.cfg.AssumeReasoningPrefill, req.Tools)
	if compiled.err != nil {
		return constrainedToolsSkipPrefix + "the offered tool schemas could not be compiled: " + compiled.err.Error()
	}
	if compiled.grammar == "" {
		return constrainedToolsSkipPrefix + "the compiled grammar was empty"
	}
	req.Grammar = compiled.grammar
	return ""
}

// firstConstraintSkip reports whether this adapter has not yet reported
// reason, and records it. Each reason is reported once per adapter.
func (a *Adapter) firstConstraintSkip(reason string) bool {
	if reason == "" {
		return false
	}
	a.constraintSkipMu.Lock()
	defer a.constraintSkipMu.Unlock()
	if _, seen := a.constraintSkips[reason]; seen {
		return false
	}
	if a.constraintSkips == nil || len(a.constraintSkips) >= maxReportedConstraintSkips {
		a.constraintSkips = make(map[string]struct{})
	}
	a.constraintSkips[reason] = struct{}{}
	return true
}

func clearConstraintFields(req *llm.Request) {
	req.Grammar = ""
	req.GuidedJSON = nil
}

// recordGrammarRejection latches that the server rejected a grammar payload so
// subsequent requests on this adapter skip constrained grammar decoding.
func (a *Adapter) recordGrammarRejection(status int) {
	a.grammarRejectMu.Lock()
	defer a.grammarRejectMu.Unlock()
	if a.grammarRejected {
		return
	}
	a.grammarRejected = true
	if status > 0 {
		a.grammarRejectReason = fmt.Sprintf("server rejected grammar (HTTP %d)", status)
	} else {
		a.grammarRejectReason = "server rejected grammar"
	}
}

func (a *Adapter) isGrammarRejected() bool {
	a.grammarRejectMu.Lock()
	defer a.grammarRejectMu.Unlock()
	return a.grammarRejected
}

func (a *Adapter) grammarRejectionReason() (string, bool) {
	a.grammarRejectMu.Lock()
	defer a.grammarRejectMu.Unlock()
	return a.grammarRejectReason, a.grammarRejected
}

// compileLlamaCPPGrammar compiles offered tool schemas into a CRANE-style GBNF
// grammar (arXiv:2502.09061) for llama.cpp. Reasoning spans inside
// <think>...</think> remain completely unconstrained; any <tool_call> block
// following reasoning is strictly constrained to the offered tool names and
// JSON parameter schemas, while plain final answers without <tool_call> remain
// permitted.
func compileLlamaCPPGrammar(tools []llm.ToolSchema, assumeReasoningPrefill bool) (string, error) {
	if len(tools) == 0 {
		return "", errors.New("local constrained tools: no tools offered")
	}
	if len(tools) > maxConstrainedTools {
		return "", fmt.Errorf("%w: %d tools exceeds limit %d", errComplexityExceeded, len(tools), maxConstrainedTools)
	}

	b := &gbnfBuilder{
		rules: make([]gbnfRule, 0, 32),
	}

	// CRANE-style root: optional leading whitespace and unconstrained
	// <think>...</think> reasoning followed by either constrained <tool_call>
	// blocks or plain non-tool text.
	if assumeReasoningPrefill {
		b.addRule("root", `ws (think-content "</think>" ws)? (tool-calls | plain-text)`)
	} else {
		b.addRule("root", `ws (think-block ws)? (tool-calls | plain-text)`)
		b.addRule("think-block", `"<think>" think-content "</think>"`)
	}
	// Free text is lowered by gbnfTextAvoiding so that a "<" can never begin
	// one of the named tags: the reasoning span cannot swallow its own closing
	// tag, and plain text cannot carry an unchecked <tool_call> or a second
	// <think> block past the grammar.
	b.addRule("think-content", `[^<]* ("<" think-tag-free)*`)
	b.addRule("think-tag-free", gbnfTagFreeContinuation([]string{"</think>"}))
	b.addRule("plain-text", `([^<]+ | "<" plain-tag-free) ("<" plain-tag-free)*`)
	b.addRule("plain-tag-free", gbnfTagFreeContinuation([]string{"<tool_call>", "<think>"}))
	b.addRule("tool-calls", `tool-call (ws tool-call)* ws`)
	b.addRule("tool-call", `"<tool_call>" ws tool-call-body ws "</tool_call>"`)

	seenNames := make(map[string]struct{}, len(tools))
	toolAlts := make([]string, 0, len(tools))
	for i, tool := range tools {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			return "", errors.New("local constrained tools: empty tool name")
		}
		if _, dup := seenNames[name]; dup {
			return "", fmt.Errorf("local constrained tools: duplicate tool name %q", name)
		}
		seenNames[name] = struct{}{}

		schemaObj, err := parseAndValidateSchema(tool.InputSchema, 0)
		if err != nil {
			return "", fmt.Errorf("tool %q: %w", name, err)
		}
		argsRuleName := fmt.Sprintf("tool-args-%d", i)
		argsExpr, err := b.compileSchema(argsRuleName, schemaObj, 0)
		if err != nil {
			return "", fmt.Errorf("tool %q: %w", name, err)
		}
		argsRef := argsExpr
		if !isAtomicGBNFExpr(argsExpr) {
			if err := b.addCheckedRule(argsRuleName, argsExpr); err != nil {
				return "", err
			}
			argsRef = argsRuleName
		}

		callRuleName := fmt.Sprintf("tool-call-%d", i)
		nameLit, err := gbnfJSONStringLiteral(name)
		if err != nil {
			return "", err
		}
		callExpr := fmt.Sprintf(`"{" ws "\"name\"" ws ":" ws %s ws "," ws "\"arguments\"" ws ":" ws %s ws "}"`, nameLit, argsRef)
		if err := b.addCheckedRule(callRuleName, callExpr); err != nil {
			return "", err
		}
		toolAlts = append(toolAlts, callRuleName)
	}

	if err := b.addCheckedRule("tool-call-body", strings.Join(toolAlts, " | ")); err != nil {
		return "", err
	}

	// Standard JSON primitives for GBNF.
	b.addRule("ws", `[ \t\n\r]*`)
	b.addRule("json-string-esc", `"\\" (["\\/bfnrt] | "u" [0-9a-fA-F] [0-9a-fA-F] [0-9a-fA-F] [0-9a-fA-F])`)
	b.addRule("json-string-char", `[^"\\\x00-\x1f] | json-string-esc`)
	b.addRule("json-string", `"\"" json-string-char* "\""`)
	b.addRule("json-integer", `"-"? ("0" | [1-9] [0-9]*)`)
	b.addRule("json-number", `"-"? ("0" | [1-9] [0-9]*) ("." [0-9]+)? ([eE] [+-]? [0-9]+)?`)
	b.addRule("json-boolean", `"true" | "false"`)
	b.addRule("json-null", `"null"`)
	b.addRule("json-value", `json-object | json-array | json-string | json-number | json-boolean | json-null`)
	b.addRule("json-object", `"{" ws (json-pair (ws "," ws json-pair)*)? ws "}"`)
	b.addRule("json-pair", `json-string ws ":" ws json-value`)
	b.addRule("json-array", `"[" ws (json-value (ws "," ws json-value)*)? ws "]"`)

	out := b.render()
	if len(out) > maxGrammarBytes {
		return "", fmt.Errorf("%w: grammar size %d exceeds limit %d", errComplexityExceeded, len(out), maxGrammarBytes)
	}
	return out, nil
}

// compileVLLMGuidedJSON compiles offered tool schemas into an XGrammar-
// compatible JSON Schema (arXiv:2411.15100) for vLLM's guided_json parameter.
// vLLM's reasoning parser keeps <think>...</think> spans unconstrained while
// XGrammar constrains the structured tool-call payload.
func compileVLLMGuidedJSON(tools []llm.ToolSchema) ([]byte, error) {
	if len(tools) == 0 {
		return nil, errors.New("local constrained tools: no tools offered")
	}
	if len(tools) > maxConstrainedTools {
		return nil, fmt.Errorf("%w: %d tools exceeds limit %d", errComplexityExceeded, len(tools), maxConstrainedTools)
	}

	seenNames := make(map[string]struct{}, len(tools))
	variants := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			return nil, errors.New("local constrained tools: empty tool name")
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("local constrained tools: duplicate tool name %q", name)
		}
		seenNames[name] = struct{}{}

		schemaObj, err := parseAndValidateSchema(tool.InputSchema, 0)
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", name, err)
		}
		variants = append(variants, map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":      map[string]any{"const": name},
				"arguments": schemaObj,
			},
			"required":             []string{"name", "arguments"},
			"additionalProperties": false,
		})
	}

	root := map[string]any{
		"anyOf": variants,
	}
	encoded, err := marshalDeterministic(root)
	if err != nil {
		return nil, err
	}
	if len(encoded) > maxGuidedJSONBytes {
		return nil, fmt.Errorf("%w: guided_json size %d exceeds limit %d", errComplexityExceeded, len(encoded), maxGuidedJSONBytes)
	}
	return encoded, nil
}

// marshalDeterministic encodes v with encoding/json/v2, sorting map keys.
// v2 does not sort map keys by default, and both the guided_json body and the
// GBNF literals compiled from a const or enum value must be byte-identical
// across calls: the cache, prompt-prefix reuse on the server, and the literal
// the model is held to all depend on it. v2 also leaves <, > and & unescaped,
// so a literal is the text a model would naturally emit rather than \u003c.
func marshalDeterministic(v any) ([]byte, error) {
	return json.Marshal(v, json.Deterministic(true))
}

// parseAndValidateSchema decodes one tool's input_schema with encoding/json/v2,
// which rejects duplicate member names and invalid UTF-8. A schema the
// decoder refuses falls back to unconstrained decoding rather than being
// lowered from whichever duplicate happened to win.
func parseAndValidateSchema(raw []byte, depth int) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("invalid input_schema JSON: %w", err)
	}
	if obj == nil {
		return nil, errors.New("input_schema must be a JSON object")
	}
	if err := validateSchemaNode(obj, depth); err != nil {
		return nil, err
	}
	return obj, nil
}

func validateSchemaNode(node map[string]any, depth int) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("%w: schema nesting depth exceeds %d", errComplexityExceeded, maxSchemaDepth)
	}
	for k := range node {
		if _, bad := unsupportedSchemaKeywords[k]; bad {
			return fmt.Errorf("%w: %q", errUnsupportedSchema, k)
		}
	}
	if propsRaw, ok := node["properties"]; ok {
		props, ok := propsRaw.(map[string]any)
		if !ok {
			return errors.New("properties must be an object")
		}
		if len(props) > maxObjectProperties {
			return fmt.Errorf("%w: %d properties exceeds limit %d", errComplexityExceeded, len(props), maxObjectProperties)
		}
		for _, v := range props {
			child, ok := v.(map[string]any)
			if !ok {
				return errors.New("property schema must be an object")
			}
			if err := validateSchemaNode(child, depth+1); err != nil {
				return err
			}
		}
	}
	if itemsRaw, ok := node["items"]; ok {
		child, ok := itemsRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: tuple/non-object items", errUnsupportedSchema)
		}
		if err := validateSchemaNode(child, depth+1); err != nil {
			return err
		}
	}
	if apRaw, ok := node["additionalProperties"]; ok {
		switch ap := apRaw.(type) {
		case bool:
		case map[string]any:
			if err := validateSchemaNode(ap, depth+1); err != nil {
				return err
			}
		default:
			return errors.New("additionalProperties must be boolean or object")
		}
	}
	_, hasAnyOf := node["anyOf"]
	_, hasOneOf := node["oneOf"]
	if hasAnyOf && hasOneOf {
		return fmt.Errorf("%w: schema combines both anyOf and oneOf", errUnsupportedSchema)
	}
	if hasAnyOf || hasOneOf {
		comb := "anyOf"
		if hasOneOf {
			comb = "oneOf"
		}
		siblings := make([]string, 0, len(node))
		for k := range node {
			if k == comb {
				continue
			}
			if _, ok := schemaAnnotationKeywords[k]; !ok {
				siblings = append(siblings, k)
			}
		}
		if len(siblings) > 0 {
			sort.Strings(siblings)
			return fmt.Errorf("%w: %s combined with sibling keyword %q", errUnsupportedSchema, comb, siblings[0])
		}
	}
	for _, comb := range []string{"anyOf", "oneOf"} {
		if rawList, ok := node[comb]; ok {
			list, ok := rawList.([]any)
			if !ok || len(list) == 0 {
				return fmt.Errorf("%s must be a non-empty array", comb)
			}
			for _, elem := range list {
				child, ok := elem.(map[string]any)
				if !ok {
					return fmt.Errorf("%s element must be an object", comb)
				}
				if err := validateSchemaNode(child, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// gbnfTagFreeContinuation returns the GBNF for what may follow a "<" in text
// that must not contain any of tags. Every tag starts with "<" and contains no
// other "<", and none is a prefix of another.
//
// The text is lowered as [^<]* ("<" continuation)*: each "<" opens an attempt
// at a tag, and the continuation is a proper prefix of some tag (after the
// "<"), optionally followed by a character that no tag continues with there
// and that is not "<", then any run of non-"<" text. Excluding "<" from that
// break character is what makes this a class fix: a "<" inside the run always
// starts a new attempt, so "<<tool_call>" and "<t<tool_call>" cannot slip a
// tag through the way a [^t]-style negated class let them, while "a << b" and
// "x < y" remain ordinary text.
func gbnfTagFreeContinuation(tags []string) string {
	type node struct {
		children map[byte]*node
		leaf     bool
	}
	root := &node{children: map[byte]*node{}}
	for _, tag := range tags {
		cur := root
		for i := 1; i < len(tag); i++ {
			next := cur.children[tag[i]]
			if next == nil {
				next = &node{children: map[byte]*node{}}
				cur.children[tag[i]] = next
			}
			cur = next
		}
		cur.leaf = true
	}
	var alts []string
	var walk func(prefix string, n *node)
	walk = func(prefix string, n *node) {
		if n.leaf {
			return
		}
		keys := make([]byte, 0, len(n.children))
		for k := range n.children {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		var class strings.Builder
		class.WriteString("[^")
		for _, k := range keys {
			class.WriteByte(k)
		}
		class.WriteString("<]")
		brk := "(" + class.String() + " [^<]*)?"
		if prefix == "" {
			alts = append(alts, brk)
		} else {
			alts = append(alts, gbnfEscapeLiteral(prefix)+" "+brk)
		}
		for _, k := range keys {
			walk(prefix+string(k), n.children[k])
		}
	}
	walk("", root)
	return strings.Join(alts, " | ")
}

// isAtomicGBNFExpr reports whether expr is a single GBNF rule reference or
// string literal that can be inlined directly into a parent rule without
// emitting a redundant wrapper rule.
func isAtomicGBNFExpr(expr string) bool {
	if expr == "" {
		return false
	}
	if expr[0] == '"' {
		if len(expr) < 2 || expr[len(expr)-1] != '"' {
			return false
		}
		escaped := false
		for i := 1; i < len(expr)-1; i++ {
			if escaped {
				escaped = false
				continue
			}
			if expr[i] == '\\' {
				escaped = true
				continue
			}
			if expr[i] == '"' {
				return false
			}
		}
		return !escaped
	}
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// gbnfJSONStringExcluding returns a deterministic GBNF expression matching any
// JSON string except the exact literal spellings of the keys in excluded.
// Modeled on gbnfTagFreeContinuation, it builds a trie over the JSON-encoded
// inner characters of excluded keys so open-object additionalProperties rules
// cannot duplicate declared property keys.
func gbnfJSONStringExcluding(excluded []string) (string, error) {
	if len(excluded) == 0 {
		return "json-string", nil
	}
	sorted := make([]string, len(excluded))
	copy(sorted, excluded)
	sort.Strings(sorted)

	type token struct {
		raw   string
		plain rune // non-zero when isEsc is false
		isEsc bool
	}
	type node struct {
		children map[string]*node
		toks     map[string]token
		leaf     bool
	}
	newNode := func() *node {
		return &node{
			children: make(map[string]*node),
			toks:     make(map[string]token),
		}
	}
	root := newNode()
	for i, key := range sorted {
		if i > 0 && key == sorted[i-1] {
			continue
		}
		raw, err := marshalDeterministic(key)
		if err != nil {
			return "", err
		}
		inner := string(raw[1 : len(raw)-1])
		cur := root
		for pos := 0; pos < len(inner); {
			var tok token
			if inner[pos] == '\\' {
				if pos+1 < len(inner) && inner[pos+1] == 'u' && pos+6 <= len(inner) {
					tok = token{raw: inner[pos : pos+6], isEsc: true}
					pos += 6
				} else if pos+2 <= len(inner) {
					tok = token{raw: inner[pos : pos+2], isEsc: true}
					pos += 2
				} else {
					tok = token{raw: inner[pos:], isEsc: true}
					pos = len(inner)
				}
			} else {
				r, size := utf8.DecodeRuneInString(inner[pos:])
				tok = token{raw: inner[pos : pos+size], plain: r}
				pos += size
			}
			next := cur.children[tok.raw]
			if next == nil {
				next = newNode()
				cur.children[tok.raw] = next
				cur.toks[tok.raw] = tok
			}
			cur = next
		}
		cur.leaf = true
	}

	buildDivergeExpr := func(n *node) string {
		if len(n.children) == 0 {
			return "json-string-char"
		}
		var plainRunes []rune
		excludedSimpleEsc := make(map[byte]bool)
		hasUnicodeEsc := false
		for _, tok := range n.toks {
			if !tok.isEsc {
				plainRunes = append(plainRunes, tok.plain)
				continue
			}
			if len(tok.raw) == 2 && tok.raw[0] == '\\' {
				excludedSimpleEsc[tok.raw[1]] = true
			} else if strings.HasPrefix(tok.raw, `\u`) {
				hasUnicodeEsc = true
			}
		}
		sort.Slice(plainRunes, func(i, j int) bool { return plainRunes[i] < plainRunes[j] })

		var class strings.Builder
		class.WriteString(`[^"\\\x00-\x1f`)
		hasHyphen := false
		for _, r := range plainRunes {
			switch r {
			case '-':
				hasHyphen = true
			case ']':
				class.WriteString(`\]`)
			default:
				class.WriteRune(r)
			}
		}
		if hasHyphen {
			// Place '-' at the end of the character class so it is parsed as a
			// literal hyphen rather than a range operator.
			class.WriteByte('-')
		}
		class.WriteByte(']')
		plainClass := class.String()

		escBranch := "json-string-esc"
		if len(excludedSimpleEsc) > 0 || hasUnicodeEsc {
			var remSimple strings.Builder
			for _, ch := range []byte{'"', '\\', '/', 'b', 'f', 'n', 'r', 't'} {
				if !excludedSimpleEsc[ch] {
					if ch == '"' || ch == '\\' {
						remSimple.WriteByte('\\')
					}
					remSimple.WriteByte(ch)
				}
			}
			var escAlts []string
			if remSimple.Len() > 0 {
				escAlts = append(escAlts, "["+remSimple.String()+"]")
			}
			if !hasUnicodeEsc {
				escAlts = append(escAlts, `"u" [0-9a-fA-F] [0-9a-fA-F] [0-9a-fA-F] [0-9a-fA-F]`)
			}
			if len(escAlts) == 0 {
				escBranch = ""
			} else if len(escAlts) == 1 {
				escBranch = `"\\" ` + escAlts[0]
			} else {
				escBranch = `"\\" (` + strings.Join(escAlts, " | ") + `)`
			}
		}

		if escBranch == "" {
			return plainClass
		}
		return "(" + plainClass + " | " + escBranch + ")"
	}

	var alts []string
	var walk func(prefix string, n *node)
	walk = func(prefix string, n *node) {
		diverge := buildDivergeExpr(n)
		var tail string
		if n.leaf {
			if diverge == "json-string-char" {
				tail = "json-string-char+"
			} else {
				tail = diverge + " json-string-char*"
			}
		} else {
			tail = "(" + diverge + " json-string-char*)?"
		}
		if prefix == "" {
			alts = append(alts, tail)
		} else {
			alts = append(alts, gbnfEscapeLiteral(prefix)+" "+tail)
		}

		keys := make([]string, 0, len(n.children))
		for k := range n.children {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walk(prefix+k, n.children[k])
		}
	}
	walk("", root)
	return `"\"" (` + strings.Join(alts, " | ") + `) "\""`, nil
}

type gbnfRule struct {
	name string
	expr string
}

type gbnfBuilder struct {
	rules   []gbnfRule
	counter int
}

func (b *gbnfBuilder) nextName(prefix string) string {
	b.counter++
	return fmt.Sprintf("%s-%d", prefix, b.counter)
}

func (b *gbnfBuilder) addRule(name, expr string) {
	b.rules = append(b.rules, gbnfRule{name: name, expr: expr})
}

func (b *gbnfBuilder) addCheckedRule(name, expr string) error {
	if len(b.rules) >= maxGrammarRules {
		return fmt.Errorf("%w: rule count exceeds %d", errComplexityExceeded, maxGrammarRules)
	}
	b.rules = append(b.rules, gbnfRule{name: name, expr: expr})
	return nil
}

func (b *gbnfBuilder) render() string {
	var sb strings.Builder
	for _, r := range b.rules {
		sb.WriteString(r.name)
		sb.WriteString(" ::= ")
		sb.WriteString(r.expr)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func (b *gbnfBuilder) compileSchema(hint string, node map[string]any, depth int) (string, error) {
	if depth > maxSchemaDepth {
		return "", fmt.Errorf("%w: depth exceeds %d", errComplexityExceeded, maxSchemaDepth)
	}

	if cVal, hasConst := node["const"]; hasConst {
		return gbnfJSONValueLiteral(cVal)
	}
	if enumRaw, hasEnum := node["enum"]; hasEnum {
		vals, ok := enumRaw.([]any)
		if !ok || len(vals) == 0 {
			return "", errors.New("enum must be a non-empty array")
		}
		alts := make([]string, 0, len(vals))
		for _, v := range vals {
			lit, err := gbnfJSONValueLiteral(v)
			if err != nil {
				return "", err
			}
			alts = append(alts, lit)
		}
		return "(" + strings.Join(alts, " | ") + ")", nil
	}

	for _, comb := range []string{"anyOf", "oneOf"} {
		if rawList, ok := node[comb]; ok {
			list, ok := rawList.([]any)
			if !ok {
				return "", fmt.Errorf("%w: %s is not a list", errUnsupportedSchema, comb)
			}
			alts := make([]string, 0, len(list))
			for i, elem := range list {
				subHint := fmt.Sprintf("%s-%s-%d", hint, comb, i)
				variant, ok := elem.(map[string]any)
				if !ok {
					return "", fmt.Errorf("%w: non-object %s variant", errUnsupportedSchema, comb)
				}
				expr, err := b.compileSchema(subHint, variant, depth+1)
				if err != nil {
					return "", err
				}
				if isAtomicGBNFExpr(expr) {
					alts = append(alts, expr)
					continue
				}
				subName := b.nextName(subHint)
				if err := b.addCheckedRule(subName, expr); err != nil {
					return "", err
				}
				alts = append(alts, subName)
			}
			return "(" + strings.Join(alts, " | ") + ")", nil
		}
	}

	types, err := extractSchemaTypes(node)
	if err != nil {
		return "", err
	}
	if len(types) == 0 {
		if _, hasProps := node["properties"]; hasProps {
			return b.compileObject(hint, node, depth)
		}
		return "json-value", nil
	}
	if len(types) == 1 {
		return b.compileTyped(hint, types[0], node, depth)
	}

	alts := make([]string, 0, len(types))
	for _, typ := range types {
		expr, err := b.compileTyped(hint+"-"+typ, typ, node, depth)
		if err != nil {
			return "", err
		}
		alts = append(alts, expr)
	}
	return "(" + strings.Join(alts, " | ") + ")", nil
}

func (b *gbnfBuilder) compileTyped(hint, typ string, node map[string]any, depth int) (string, error) {
	switch typ {
	case "object":
		return b.compileObject(hint, node, depth)
	case "array":
		return b.compileArray(hint, node, depth)
	case "string":
		return "json-string", nil
	case "integer":
		return "json-integer", nil
	case "number":
		return "json-number", nil
	case "boolean":
		return "json-boolean", nil
	case "null":
		return "json-null", nil
	default:
		return "", fmt.Errorf("%w: unknown type %q", errUnsupportedSchema, typ)
	}
}

func (b *gbnfBuilder) compileArray(hint string, node map[string]any, depth int) (string, error) {
	itemExpr := "json-value"
	if itemsRaw, ok := node["items"]; ok {
		items, ok := itemsRaw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("%w: tuple/non-object items", errUnsupportedSchema)
		}
		expr, err := b.compileSchema(hint+"-item", items, depth+1)
		if err != nil {
			return "", err
		}
		if isAtomicGBNFExpr(expr) {
			itemExpr = expr
		} else {
			itemRuleName := b.nextName(hint + "-item")
			if err := b.addCheckedRule(itemRuleName, expr); err != nil {
				return "", err
			}
			itemExpr = itemRuleName
		}
	}

	minItems := 0
	if rawMin, ok := node["minItems"]; ok {
		if n, ok := jsonInt(rawMin); ok && n > 0 {
			minItems = n
		}
	}
	if minItems == 0 {
		return fmt.Sprintf(`"[" ws (%s (ws "," ws %s)*)? ws "]"`, itemExpr, itemExpr), nil
	}
	if minItems > maxExactMinItems {
		minItems = maxExactMinItems
	}
	parts := make([]string, 0, minItems)
	for range minItems {
		parts = append(parts, itemExpr)
	}
	return fmt.Sprintf(`"[" ws %s (ws "," ws %s)* ws "]"`, strings.Join(parts, ` ws "," ws `), itemExpr), nil
}

func (b *gbnfBuilder) compileObject(hint string, node map[string]any, depth int) (string, error) {
	props, _ := node["properties"].(map[string]any)
	reqSet := make(map[string]bool)
	if reqRaw, ok := node["required"]; ok {
		reqList, ok := reqRaw.([]any)
		if !ok {
			return "", errors.New("required must be an array")
		}
		for _, item := range reqList {
			s, ok := item.(string)
			if !ok {
				return "", errors.New("required entries must be strings")
			}
			reqSet[s] = true
		}
	}

	allowAdditional := true
	var additionalSchema map[string]any
	if apRaw, ok := node["additionalProperties"]; ok {
		switch ap := apRaw.(type) {
		case bool:
			allowAdditional = ap
		case map[string]any:
			allowAdditional = true
			additionalSchema = ap
		}
	}

	// Collect all declared + required keys deterministically.
	allKeySet := make(map[string]struct{}, len(props)+len(reqSet))
	for k := range props {
		allKeySet[k] = struct{}{}
	}
	for k := range reqSet {
		allKeySet[k] = struct{}{}
	}

	if len(allKeySet) == 0 {
		if !allowAdditional {
			return `"{" ws "}"`, nil
		}
		if additionalSchema != nil {
			expr, err := b.compileSchema(hint+"-apval", additionalSchema, depth+1)
			if err != nil {
				return "", err
			}
			valExpr := expr
			if !isAtomicGBNFExpr(expr) {
				valName := b.nextName(hint + "-apval")
				if err := b.addCheckedRule(valName, expr); err != nil {
					return "", err
				}
				valExpr = valName
			}
			pairName := b.nextName(hint + "-appair")
			if err := b.addCheckedRule(pairName, fmt.Sprintf(`json-string ws ":" ws %s`, valExpr)); err != nil {
				return "", err
			}
			return fmt.Sprintf(`"{" ws (%s (ws "," ws %s)*)? ws "}"`, pairName, pairName), nil
		}
		return "json-object", nil
	}

	reqKeys := make([]string, 0, len(reqSet))
	optKeys := make([]string, 0, len(allKeySet))
	for k := range allKeySet {
		if reqSet[k] {
			reqKeys = append(reqKeys, k)
		} else {
			optKeys = append(optKeys, k)
		}
	}
	sort.Strings(reqKeys)
	sort.Strings(optKeys)

	compilePropRule := func(key string) (string, error) {
		var valExpr string
		if rawChild, ok := props[key]; ok {
			child, ok := rawChild.(map[string]any)
			if !ok {
				return "", fmt.Errorf("%w: non-object schema for property %q", errUnsupportedSchema, key)
			}
			expr, err := b.compileSchema(hint+"-val", child, depth+1)
			if err != nil {
				return "", err
			}
			if isAtomicGBNFExpr(expr) {
				valExpr = expr
			} else {
				valRuleName := b.nextName(hint + "-val")
				if err := b.addCheckedRule(valRuleName, expr); err != nil {
					return "", err
				}
				valExpr = valRuleName
			}
		} else {
			valExpr = "json-value"
		}
		keyLit, err := gbnfJSONStringLiteral(key)
		if err != nil {
			return "", err
		}
		propRuleName := b.nextName(hint + "-prop")
		if err := b.addCheckedRule(propRuleName, fmt.Sprintf(`%s ws ":" ws %s`, keyLit, valExpr)); err != nil {
			return "", err
		}
		return propRuleName, nil
	}

	reqRules := make([]string, 0, len(reqKeys))
	for _, k := range reqKeys {
		r, err := compilePropRule(k)
		if err != nil {
			return "", err
		}
		reqRules = append(reqRules, r)
	}
	optRules := make([]string, 0, len(optKeys))
	for _, k := range optKeys {
		r, err := compilePropRule(k)
		if err != nil {
			return "", err
		}
		optRules = append(optRules, r)
	}

	extraPairRule := ""
	if allowAdditional {
		declaredKeys := make([]string, 0, len(allKeySet))
		for k := range allKeySet {
			declaredKeys = append(declaredKeys, k)
		}
		sort.Strings(declaredKeys)

		extraKeyExpr, err := gbnfJSONStringExcluding(declaredKeys)
		if err != nil {
			return "", err
		}
		extraKeyRule := b.nextName(hint + "-apkey")
		if err := b.addCheckedRule(extraKeyRule, extraKeyExpr); err != nil {
			return "", err
		}

		valExpr := "json-value"
		if additionalSchema != nil {
			expr, err := b.compileSchema(hint+"-apval", additionalSchema, depth+1)
			if err != nil {
				return "", err
			}
			if isAtomicGBNFExpr(expr) {
				valExpr = expr
			} else {
				valName := b.nextName(hint + "-apval")
				if err := b.addCheckedRule(valName, expr); err != nil {
					return "", err
				}
				valExpr = valName
			}
		}

		extraPairRule = b.nextName(hint + "-appair")
		if err := b.addCheckedRule(extraPairRule, fmt.Sprintf(`%s ws ":" ws %s`, extraKeyRule, valExpr)); err != nil {
			return "", err
		}
	}

	if len(reqRules) > 0 {
		var body strings.Builder
		body.WriteString(`"{" ws `)
		body.WriteString(strings.Join(reqRules, ` ws "," ws `))
		for _, opt := range optRules {
			body.WriteString(` (ws "," ws `)
			body.WriteString(opt)
			body.WriteString(`)?`)
		}
		if extraPairRule != "" {
			body.WriteString(` (ws "," ws `)
			body.WriteString(extraPairRule)
			body.WriteString(`)*`)
		}
		body.WriteString(` ws "}"`)
		return body.String(), nil
	}

	// All properties are optional: build linear-size chained suffix rules so
	// commas appear only between emitted properties.
	restRules := make([]string, len(optRules)+1)
	if extraPairRule != "" {
		tailName := b.nextName(hint + "-rest")
		if err := b.addCheckedRule(tailName, fmt.Sprintf(`(ws "," ws %s)*`, extraPairRule)); err != nil {
			return "", err
		}
		restRules[len(optRules)] = tailName
	}
	for i := len(optRules) - 1; i >= 0; i-- {
		restName := b.nextName(hint + "-rest")
		next := restRules[i+1]
		var expr string
		if next != "" {
			expr = fmt.Sprintf(`(ws "," ws %s)? %s`, optRules[i], next)
		} else {
			expr = fmt.Sprintf(`(ws "," ws %s)?`, optRules[i])
		}
		if err := b.addCheckedRule(restName, expr); err != nil {
			return "", err
		}
		restRules[i] = restName
	}

	startAlts := make([]string, 0, len(optRules)+1)
	for i, opt := range optRules {
		next := restRules[i+1]
		if next != "" {
			startAlts = append(startAlts, fmt.Sprintf(`(%s %s)`, opt, next))
		} else {
			startAlts = append(startAlts, opt)
		}
	}
	if extraPairRule != "" {
		startAlts = append(startAlts, fmt.Sprintf(`(%s (ws "," ws %s)*)`, extraPairRule, extraPairRule))
	}
	startRuleName := b.nextName(hint + "-opt")
	if err := b.addCheckedRule(startRuleName, strings.Join(startAlts, " | ")); err != nil {
		return "", err
	}
	return fmt.Sprintf(`"{" ws (%s)? ws "}"`, startRuleName), nil
}

func extractSchemaTypes(node map[string]any) ([]string, error) {
	raw, ok := node["type"]
	if !ok {
		return nil, nil
	}
	switch v := raw.(type) {
	case string:
		return []string{v}, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, errors.New("type array elements must be strings")
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, errors.New("type must be a string or array of strings")
	}
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case int:
		return n, true
	}
	return 0, false
}

func gbnfJSONStringLiteral(s string) (string, error) {
	raw, err := marshalDeterministic(s)
	if err != nil {
		return "", err
	}
	return gbnfEscapeLiteral(string(raw)), nil
}

func gbnfJSONValueLiteral(v any) (string, error) {
	raw, err := marshalDeterministic(v)
	if err != nil {
		return "", err
	}
	return gbnfEscapeLiteral(string(raw)), nil
}

func gbnfEscapeLiteral(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			sb.WriteString(`\"`)
		case '\\':
			sb.WriteString(`\\`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			if r < 0x20 {
				sb.WriteString(`\x`)
				hex := strconv.FormatInt(int64(r), 16)
				if len(hex) < 2 {
					sb.WriteByte('0')
				}
				sb.WriteString(hex)
			} else {
				sb.WriteRune(r)
			}
		}
	}
	sb.WriteByte('"')
	return sb.String()
}
