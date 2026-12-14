package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The batch: several independent lookups in one step.
//
// A model that reads five files one step at a time pays five round trips, and
// every one of them re-sends the whole conversation. A batch is one step: the
// loop admits each inner call through the same checks a top-level call passes,
// runs the admitted ones concurrently, and returns one result holding only the
// lines each call asked to keep. It is batching, not scripting — a call cannot
// see another's result. The tools it may carry are the registry's Batchable
// ones and nothing else.
//
// What the inner calls are not: tool_use blocks. They are never logged as
// session.ToolCall or session.ToolResult, because the session projection turns
// those into provider messages, and a result answering a call the provider
// never issued is an orphan it rejects. The batch call itself carries the one
// result; the gate's verdict on each inner call is still recorded, under a
// derived ID, by recordPolicy.

const (
	// batchConcurrency bounds how many inner calls run at once. Each can start
	// a subprocess (dcgrep, devmap, git), so this is a bound on processes too.
	batchConcurrency = 4
	// defaultBatchLines is how many lines of one call's answer are kept when
	// the call names no max_lines.
	defaultBatchLines = 200
	// maxBatchLines is the most max_lines may ask for.
	maxBatchLines = 2000
	// maxBatchPattern bounds a match expression.
	maxBatchPattern = 512
	// maxBatchCallBytes bounds what one call contributes. Line caps alone do
	// not bound a result: a minified file is one line.
	maxBatchCallBytes = 32 << 10
	// maxBatchBytes bounds what the calls' answers contribute to a batch
	// result together; each section's one-line header comes on top.
	maxBatchBytes = 128 << 10
)

// batchCallBudget is the byte budget the call whose turn it is gets in the
// fold: its own bound, or what the calls before it left of the batch, whichever
// is less. Sixteen small answers therefore do not shrink each other's room, and
// one large answer gets the full per-call bound when the rest are small.
//
// It is decided as the fold proceeds, in call order, so a handler running
// concurrently cannot know it; the MaxBytes in its View is the per-call bound,
// an upper limit. A handler whose side effect depends on its answer being shown
// whole defers it on Result.OnShown, and runBatch commits that only after
// batchKeep has said the answer was kept in full.
func batchCallBudget(remaining int) int {
	return max(0, min(maxBatchCallBytes, remaining))
}

type batchItem struct {
	Tool     string         `json:"tool"`
	Args     jsontext.Value `json:"args"`
	Match    string         `json:"match"`
	MaxLines int            `json:"max_lines"`
}

// batchSlot is one inner call: admitted and run, or refused with a reason.
type batchSlot struct {
	item    batchItem
	id      llm.CallID
	refusal string
	filter  *regexp.Regexp
	limit   int
	// ran is true only when the registry reached the handler: a slot held
	// back after a cancel, by the batch or by the registry, did not run.
	ran    bool
	result tools.Result
}

// decodeStrictArgs decodes a tool call's JSON arguments into dst, requiring a
// single JSON object with no unknown fields, no duplicate keys, and no trailing
// tokens. Rejects empty, null, and non-object payloads.
func decodeStrictArgs(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("arguments must be a JSON object")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return errors.New("arguments must be a JSON object, got null")
	}
	if trimmed[0] != '{' {
		return errors.New("arguments must be a JSON object")
	}
	return json.Unmarshal(trimmed, dst, json.RejectUnknownMembers(true))
}

// decodeBatchItem decodes one element of a devcouncil_batch calls array with
// unknown-member rejection. On failure it returns a partial batchItem (with
// Tool populated when readable) and a refusal naming any unknown keys and
// reminding the model to place tool parameters inside "args".
func decodeBatchItem(raw jsontext.Value) (batchItem, string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return batchItem{}, `invalid arguments for batch item: call entry must be a JSON object with "tool" and optional "args", "match", "max_lines"; put tool parameters inside "args"`
	}
	var item batchItem
	err := decodeStrictArgs(trimmed, &item)
	if err == nil {
		return item, ""
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(trimmed, &fields) == nil {
		var toolName string
		if rawTool, ok := fields["tool"]; ok {
			_ = json.Unmarshal(rawTool, &toolName)
		}
		var unknown []string
		for k := range fields {
			switch k {
			case "tool", "args", "match", "max_lines":
			default:
				unknown = append(unknown, k)
			}
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			quoted := make([]string, len(unknown))
			for i, k := range unknown {
				quoted[i] = strconv.Quote(k)
			}
			return batchItem{Tool: toolName}, fmt.Sprintf(
				`invalid arguments for batch item: unknown key(s) %s (allowed item keys: args, match, max_lines, tool); put tool parameters inside "args"`,
				strings.Join(quoted, ", "),
			)
		}
		return batchItem{Tool: toolName}, fmt.Sprintf(`invalid arguments for batch item: %v; put tool parameters inside "args"`, err)
	}
	return batchItem{}, fmt.Sprintf(`invalid arguments for batch item: %v; put tool parameters inside "args"`, err)
}

func (l *Loop) runBatch(ctx context.Context, out *Outcome, tally *stepTally, call tools.Call) tools.Result {
	var args struct {
		Calls []jsontext.Value `json:"calls"`
	}
	if err := decodeStrictArgs(call.Arguments, &args); err != nil {
		return tools.Errorf("bad arguments to %s: %v", tools.BatchToolName, err)
	}
	if len(args.Calls) == 0 || len(args.Calls) > tools.MaxBatchCalls {
		return tools.Errorf("%s takes 1..%d calls, got %d", tools.BatchToolName, tools.MaxBatchCalls, len(args.Calls))
	}

	// Admission is serial and in order, because the repeat ledger and the
	// offered set are unsynchronised loop state and because a refusal has to
	// be the same whatever the scheduler does.
	slots := make([]*batchSlot, len(args.Calls))
	for i, rawItem := range args.Calls {
		slot := &batchSlot{id: llm.CallID(fmt.Sprintf("%s#%d", call.ID, i+1))}
		slots[i] = slot
		item, refusal := decodeBatchItem(rawItem)
		slot.item = item
		if refusal != "" {
			slot.refusal = refusal
			continue
		}
		slot.refusal = l.admitBatchItem(slot)
	}

	// Run what was admitted, bounded. Only the handlers run concurrently;
	// nothing here touches loop state.
	var wg sync.WaitGroup
	sem := make(chan struct{}, batchConcurrency)
	for _, slot := range slots {
		if slot.refusal != "" {
			continue
		}
		if ctx.Err() != nil {
			slot.result = tools.Errorf("not run: %v", ctx.Err())
			continue
		}
		wg.Add(1)
		go func(slot *batchSlot) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				slot.result = tools.Errorf("not run: %v", ctx.Err())
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				slot.result = tools.Errorf("not run: %v", ctx.Err())
				return
			}
			view := tools.View{MaxLines: slot.limit, MaxBytes: maxBatchCallBytes, Filtered: slot.filter != nil, DeferCap: true}
			res := l.tools.Run(tools.WithView(ctx, view),
				tools.Call{ID: slot.id, Name: slot.item.Tool, Arguments: []byte(slot.item.Args)})
			if res.CancelledBeforeRun {
				// The cancel landed between the check above and the
				// registry's own, so the handler was never invoked. That is
				// the same slot the check above holds back, and it is
				// reported and counted the same way: not run.
				err := ctx.Err()
				if err == nil {
					err = context.Canceled
				}
				slot.result = tools.Errorf("not run: %v", err)
				return
			}
			slot.ran = true
			slot.result = res
		}(slot)
	}
	wg.Wait()

	// Fold serially, in call order, so accounting and the evidence trail read
	// exactly as if the calls had been made one after another.
	var text strings.Builder
	fmt.Fprintf(&text, "%d call(s):\n", len(slots))
	remaining := min(maxBatchBytes, l.toolResultCapBytes())
	var shown []func()
	succeeded := 0
	for i, slot := range slots {
		fmt.Fprintf(&text, "\n## [%d] %s", i+1, slot.item.Tool)
		if slot.refusal != "" {
			fmt.Fprintf(&text, " — refused, not run\n%s\n", slot.refusal)
			continue
		}
		if slot.ran {
			out.ToolCalls++
			l.account(out, tally, slot.item.Tool, []byte(slot.item.Args), slot.result)
			if err := l.recordPolicy(out, slot.id, slot.item.Tool, slot.result); err != nil {
				return tools.Errorf("recording batch call %d: %v", i+1, err)
			}
		}
		if slot.result.IsError {
			text.WriteString(" — error")
		} else if slot.ran {
			succeeded++
		}
		text.WriteString("\n")
		kept, whole := batchKeep(slot, batchCallBudget(remaining))
		text.WriteString(kept)
		remaining -= len(kept)
		// Collected only for an answer the fold kept whole, and deferred onto
		// the batch result's OnShown so the loop commits it only once the
		// model actually receives the batch result uncompacted.
		if ctx.Err() == nil && whole && !slot.result.IsError && slot.result.OnShown != nil {
			shown = append(shown, slot.result.OnShown)
		}
	}
	res := tools.Result{Text: text.String(), IsError: succeeded == 0}
	if len(shown) > 0 {
		res.OnShown = func() {
			for _, fn := range shown {
				fn()
			}
		}
	}
	return res
}

// singleLookup reports whether a step's calls are one lookup: one batchable
// call, or a batch holding exactly one call. Used for passive lookup-pattern
// telemetry in session.Log; it never refuses or modifies tool results.
func (l *Loop) singleLookup(calls []llm.ToolCallBlock) bool {
	if l.tools == nil || len(calls) != 1 {
		return false
	}
	call := calls[0]
	if call.Name != tools.BatchToolName {
		return l.tools.Batchable(call.Name)
	}
	var probe struct {
		Calls []jsontext.Value `json:"calls"`
	}
	if err := json.Unmarshal(call.Arguments, &probe); err != nil {
		return false
	}
	return len(probe.Calls) == 1
}

// admitBatchItem returns why one inner call may not run, or "" when it may.
func (l *Loop) admitBatchItem(slot *batchSlot) string {
	args, refusal := l.admitInner("a batch", slot.item.Tool, slot.item.Args)
	if refusal != "" {
		return refusal
	}
	slot.item.Args = args
	if slot.item.MaxLines < 0 || slot.item.MaxLines > maxBatchLines {
		return fmt.Sprintf("max_lines must be in 1..%d", maxBatchLines)
	}
	slot.limit = slot.item.MaxLines
	if slot.limit == 0 {
		slot.limit = defaultBatchLines
	}
	if slot.item.Match != "" {
		if len(slot.item.Match) > maxBatchPattern {
			return fmt.Sprintf("match is longer than %d bytes", maxBatchPattern)
		}
		re, err := regexp.Compile(slot.item.Match)
		if err != nil {
			return fmt.Sprintf("match is not a valid regular expression: %v", err)
		}
		slot.filter = re
	}
	return ""
}

// admitInner is the admission every call made inside a batch passes: a tool the
// registry has, offered this step, a read-only lookup, not a batch itself, and
// within the repeat ledger a top-level call is counted in. where names the
// container in the refusal ("a batch"). It returns the arguments to run with
// (an absent object becomes {}) and the refusal, "" when the call may run.
func (l *Loop) admitInner(where, name string, args jsontext.Value) (jsontext.Value, string) {
	switch {
	case name == "":
		return args, "a call needs a tool name"
	case name == tools.BatchToolName:
		return args, fmt.Sprintf("%s cannot contain a batch", where)
	case !l.tools.Has(name):
		// A model that read a short name somewhere sends it here; saying "not
		// batchable" sent it off to make every lookup on its own.
		if full := "devcouncil_" + name; l.tools.Batchable(full) && l.allows(full) {
			return args, fmt.Sprintf("no tool is named %s; the lookup is %s", boundField(name), full)
		}
		return args, fmt.Sprintf("no tool is named %s", boundField(name))
	case !l.tools.Batchable(name):
		return args, fmt.Sprintf("%s cannot run inside %s: only read-only lookups can. Call it on its own.", boundField(name), where)
	case !l.allows(name):
		return args, l.notOfferedText(name)
	}
	trimmed := strings.TrimSpace(string(args))
	if trimmed == "" {
		args = jsontext.Value("{}")
	} else {
		if trimmed[0] == '"' {
			var inner string
			if err := json.Unmarshal([]byte(trimmed), &inner); err != nil {
				return args, l.formatNonObjectArgsRefusal(name)
			}
			trimmed = strings.TrimSpace(inner)
		}
		v := jsontext.Value(trimmed)
		if !v.IsValid() || v.Kind() != '{' {
			return args, l.formatNonObjectArgsRefusal(name)
		}
		args = v
	}
	if schema, ok := l.tools.Schema(name); ok {
		if refusal := validateInnerArgs(name, schema, args); refusal != "" {
			return args, refusal
		}
	}
	// The same ledger a top-level call is counted in, so a container is not a
	// way round the repeat refusal.
	if repeat := l.repeats.seen(name, []byte(args)); repeat > RepeatLimit {
		return args, fmt.Sprintf("this exact call to %s was already made %d times since the last "+
			"workspace change with the same arguments, so it was not run again", name, repeat-1)
	}
	return args, ""
}

func (l *Loop) formatNonObjectArgsRefusal(name string) string {
	if schema, ok := l.tools.Schema(name); ok {
		if allowed := schemaPropertyNames(schema.InputSchema); len(allowed) > 0 {
			return fmt.Sprintf("args must be a JSON object (allowed parameters for %s: %s)", name, strings.Join(allowed, ", "))
		}
	}
	return "args must be a JSON object"
}

// unsupportedInnerSchemaKeywords are JSON Schema keywords outside the subset
// validated by validateInnerArgs. When any appears in a tool's InputSchema,
// admitInner falls back to object-only validation to avoid false-positive
// refusals.
var unsupportedInnerSchemaKeywords = map[string]bool{
	"oneOf":                 true,
	"anyOf":                 true,
	"allOf":                 true,
	"not":                   true,
	"$ref":                  true,
	"$dynamicRef":           true,
	"if":                    true,
	"then":                  true,
	"else":                  true,
	"patternProperties":     true,
	"unevaluatedProperties": true,
	"dependentRequired":     true,
	"dependentSchemas":      true,
	"dependencies":          true,
	"propertyNames":         true,
}

func hasUnsupportedSchemaKeyword(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			if unsupportedInnerSchemaKeywords[k] {
				return true
			}
			if hasUnsupportedSchemaKeyword(child) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasUnsupportedSchemaKeyword(item) {
				return true
			}
		}
	}
	return false
}

func schemaPropertyNames(raw []byte) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil
	}
	props, ok := root["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	names := make([]string, 0, len(props))
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// validateInnerArgs validates a batch inner call's JSON object arguments
// against the target tool's InputSchema subset (type, properties, required,
// additionalProperties). It returns "" when valid or when the schema uses
// unsupported keywords (falling back to object-only validation).
func validateInnerArgs(name string, schema llm.ToolSchema, args jsontext.Value) string {
	trimmed := bytes.TrimSpace(schema.InputSchema)
	if len(trimmed) == 0 {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return ""
	}
	if hasUnsupportedSchemaKeyword(root) {
		return ""
	}
	if rootType, ok := root["type"].(string); ok && rootType != "object" {
		return ""
	}

	var obj map[string]jsontext.Value
	if err := json.Unmarshal([]byte(args), &obj); err != nil {
		return fmt.Sprintf("invalid args for %s: %v", name, err)
	}

	props, _ := root["properties"].(map[string]any)
	allowed := make([]string, 0, len(props))
	for k := range props {
		allowed = append(allowed, k)
	}
	sort.Strings(allowed)

	// Reject unknown keys when additionalProperties is explicitly false, or
	// when it is omitted and the schema declares explicit properties. Open
	// object schemas ({"type":"object"} or {"type":"object","properties":{}})
	// allow arbitrary keys unless additionalProperties is false.
	rejectUnknown := len(props) > 0
	if ap, exists := root["additionalProperties"]; exists {
		if apBool, ok := ap.(bool); ok {
			rejectUnknown = !apBool
		} else {
			rejectUnknown = false
		}
	}

	var reasons []string

	// 1. Missing required fields.
	if reqRaw, ok := root["required"].([]any); ok {
		var missing []string
		for _, item := range reqRaw {
			if reqName, ok := item.(string); ok {
				if _, present := obj[reqName]; !present {
					missing = append(missing, reqName)
				}
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			reasons = append(reasons, formatKeyList("missing required", missing))
		}
	}

	// 2. Unknown fields.
	if rejectUnknown {
		var unknown []string
		for k := range obj {
			if _, ok := props[k]; !ok {
				unknown = append(unknown, k)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			reasons = append(reasons, formatKeyList("unknown", unknown))
		}
	}

	// 3. Primitive JSON types for declared properties.
	if len(props) > 0 {
		presentKeys := make([]string, 0, len(obj))
		for k := range obj {
			if _, ok := props[k]; ok {
				presentKeys = append(presentKeys, k)
			}
		}
		sort.Strings(presentKeys)
		for _, k := range presentKeys {
			propSchema, ok := props[k].(map[string]any)
			if !ok {
				continue
			}
			wantTypes := extractSchemaTypes(propSchema["type"])
			if len(wantTypes) == 0 {
				continue
			}
			if !matchesAnyJSONType(obj[k], wantTypes) {
				reasons = append(reasons, fmt.Sprintf("field %q must be %s, got %s",
					k, strings.Join(wantTypes, " or "), jsonKindName(obj[k])))
			}
		}
	}

	if len(reasons) == 0 {
		return ""
	}
	suffix := " (no parameters allowed)"
	if len(allowed) > 0 {
		suffix = fmt.Sprintf(" (allowed parameters: %s)", strings.Join(allowed, ", "))
	}
	return fmt.Sprintf("invalid args for %s: %s%s", name, strings.Join(reasons, "; "), suffix)
}

func formatKeyList(prefix string, keys []string) string {
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = strconv.Quote(k)
	}
	noun := "field"
	if len(quoted) > 1 {
		noun = "fields"
	}
	return fmt.Sprintf("%s %s %s", prefix, noun, strings.Join(quoted, ", "))
}

func extractSchemaTypes(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func matchesAnyJSONType(val jsontext.Value, wantTypes []string) bool {
	k := val.Kind()
	for _, want := range wantTypes {
		switch want {
		case "string":
			if k == '"' {
				return true
			}
		case "boolean":
			if k == 't' || k == 'f' {
				return true
			}
		case "number":
			if k == '0' {
				return true
			}
		case "integer":
			if k == '0' && isJSONInteger(val) {
				return true
			}
		case "array":
			if k == '[' {
				return true
			}
		case "object":
			if k == '{' {
				return true
			}
		case "null":
			if k == 'n' {
				return true
			}
		}
	}
	return false
}

func isJSONInteger(val jsontext.Value) bool {
	s := strings.TrimSpace(string(val))
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) && math.Trunc(f) == f
}

func jsonKindName(val jsontext.Value) string {
	switch val.Kind() {
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case '0':
		return "number"
	case '[':
		return "array"
	case '{':
		return "object"
	case 'n':
		return "null"
	default:
		return "invalid"
	}
}

// batchKeep is the part of one answer the call asked to keep, and a line that
// says what was left out. A filtered answer that did not say so would read as
// the whole answer. whole is true only when nothing at all was left out: no
// filter, no line cap reached, no byte bound reached.
func batchKeep(slot *batchSlot, budget int) (text string, whole bool) {
	if len(slot.result.Content) > 0 {
		return "[this answer is not text and was left out of the batch; call the tool on its own]\n", false
	}
	lines := strings.SplitAfter(slot.result.Text, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	total := len(lines)
	var kept strings.Builder
	matched, shown := 0, 0
	clipped := false
	for _, line := range lines {
		if slot.filter != nil && !slot.filter.MatchString(line) {
			continue
		}
		matched++
		// Once a line has not fit, nothing after it is shown: keeping a later,
		// shorter line would leave a gap the model reads as consecutive text.
		// Matches are still counted so the filter note stays accurate.
		if clipped || shown >= slot.limit {
			continue
		}
		if kept.Len()+len(line) > budget {
			clipped = true
			continue
		}
		shown++
		kept.WriteString(line)
		if !strings.HasSuffix(line, "\n") {
			kept.WriteString("\n")
		}
	}
	if clipped {
		fmt.Fprintf(&kept, "[the answer stops after %d line(s): the next one passed the batch's byte bound, and nothing after it is shown; call the tool on its own for the rest]\n", shown)
	}
	switch {
	case slot.filter != nil:
		fmt.Fprintf(&kept, "[%d of %d lines matched; %d shown]\n", matched, total, shown)
	case shown < total:
		fmt.Fprintf(&kept, "[%d of %d lines shown; raise max_lines or read the rest on its own]\n", shown, total)
	}
	return kept.String(), slot.filter == nil && !clipped && shown == total
}
