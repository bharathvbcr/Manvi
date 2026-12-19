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
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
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
	// batchCancelGrace is the brief window runBatch waits after ctx.Done() for
	// cooperative inner handlers to finish returning their outcome before
	// detaching from hung workers.
	batchCancelGrace = 50 * time.Millisecond
	// batchWaitCap bounds how long runBatch waits for its inner calls when
	// the turn itself is not cancelled. It is a ceiling against a handler that
	// never returns, not a pace: MaxBatchCalls run batchConcurrency at a time
	// is four waves, and the slowest batchable tool bounds itself at two
	// minutes (devcouncil gitTimeout), so a batch that is merely slow finishes
	// well inside it. When it is reached the handlers' context is cancelled
	// and the calls still running are reported as abandoned.
	batchWaitCap = 10 * time.Minute
)

// errBatchWaitCap is the cancellation cause runBatch's handlers see when the
// batch outlives batchWaitCap.
var errBatchWaitCap = errors.New("batch wait cap reached")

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
	item          batchItem
	id            llm.CallID
	refusal       string
	schemaInvalid bool
	filter        *regexp.Regexp
	limit         int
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
	decodeInput := trimmed
	var fields map[string]jsontext.Value
	if json.Unmarshal(trimmed, &fields) == nil {
		changed := false
		for _, optKey := range []string{"match", "max_lines"} {
			if rawVal, ok := fields[optKey]; ok && rawVal.Kind() == 'n' {
				delete(fields, optKey)
				changed = true
			}
		}
		if rawMax, ok := fields["max_lines"]; ok && rawMax.Kind() == '"' {
			var s string
			if json.Unmarshal(rawMax, &s) == nil {
				if n, ok := schemaval.ParseExactInt64(s); ok {
					fields["max_lines"] = jsontext.Value(strconv.FormatInt(n, 10))
					changed = true
				}
			}
		}
		if changed {
			if normalized, err := json.Marshal(fields); err == nil {
				decodeInput = normalized
			}
		}
	}
	var item batchItem
	err := decodeStrictArgs(decodeInput, &item)
	if err == nil {
		return item, ""
	}
	if fields != nil {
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

type preparedBatch struct {
	slots     []*batchSlot
	remaining int
	badArgs   *tools.Result
}

func (l *Loop) prepareBatch(ctx context.Context, out *Outcome, tally *stepTally, call tools.Call) *preparedBatch {
	var args struct {
		Calls []jsontext.Value `json:"calls"`
	}
	if err := decodeStrictArgs(call.Arguments, &args); err != nil {
		res := tools.Errorf("bad arguments to %s: %v", tools.BatchToolName, err)
		res.SchemaValidationError = true
		return &preparedBatch{badArgs: &res}
	}
	if len(args.Calls) == 0 || len(args.Calls) > tools.MaxBatchCalls {
		res := tools.Errorf("%s takes 1..%d calls, got %d", tools.BatchToolName, tools.MaxBatchCalls, len(args.Calls))
		res.SchemaValidationError = true
		return &preparedBatch{badArgs: &res}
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
			slot.schemaInvalid = true
			continue
		}
		slot.refusal = l.admitBatchItem(out, tally, slot)
	}

	remaining := maxBatchBytes
	if ctx.Err() == nil {
		remaining = min(maxBatchBytes, l.toolResultCapBytesFor(ctx))
	}
	return &preparedBatch{slots: slots, remaining: remaining}
}

func (l *Loop) batchSlotTask(slot *batchSlot) *schedTask {
	slotID := slot.id
	toolName := slot.item.Tool
	toolArgs := append([]byte(nil), slot.item.Args...)
	limit := slot.limit
	filtered := slot.filter != nil
	access := l.tools.PathAccess(toolName, toolArgs)
	return &schedTask{
		access: access,
		run: func(runCtx context.Context) tools.Result {
			view := tools.View{MaxLines: limit, MaxBytes: maxBatchCallBytes, Filtered: filtered, DeferCap: true}
			return l.tools.Run(tools.WithView(runCtx, view),
				tools.Call{ID: slotID, Name: toolName, Arguments: toolArgs})
		},
	}
}

func assembleBatchResult(ctx context.Context, prep *preparedBatch) tools.Result {
	if prep.badArgs != nil {
		return *prep.badArgs
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%d call(s):\n", len(prep.slots))
	remaining := prep.remaining
	var shown []func()
	succeeded := 0
	schemaErrors := 0
	otherErrors := 0
	for i, slot := range prep.slots {
		fmt.Fprintf(&text, "\n## [%d] %s", i+1, slot.item.Tool)
		if slot.refusal != "" {
			if slot.schemaInvalid {
				schemaErrors++
			} else {
				otherErrors++
			}
			fmt.Fprintf(&text, " — refused, not run\n%s\n", slot.refusal)
			continue
		}
		if slot.result.IsError {
			if slot.result.SchemaValidationError {
				schemaErrors++
			} else {
				otherErrors++
			}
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
	res := tools.Result{
		Text:                  text.String(),
		IsError:               succeeded == 0,
		SchemaValidationError: succeeded == 0 && schemaErrors > 0 && otherErrors == 0,
	}
	if len(shown) > 0 {
		res.OnShown = func() {
			for _, fn := range shown {
				fn()
			}
		}
	}
	return res
}

func (l *Loop) foldBatchOutcomes(out *Outcome, tally *stepTally, prep *preparedBatch) (bool, error) {
	if prep.badArgs != nil {
		return false, nil
	}
	progressed := false
	for i, slot := range prep.slots {
		if slot.refusal != "" || !slot.ran {
			continue
		}
		out.ToolCalls++
		if l.account(out, tally, slot.item.Tool, []byte(slot.item.Args), slot.result) {
			progressed = true
		}
		if err := l.recordCallOutcome(out, scopeBatchInner, slot.id, slot.item.Tool, slot.result); err != nil {
			return progressed, fmt.Errorf("recording batch call %d: %w", i+1, err)
		}
	}
	return progressed, nil
}

func (l *Loop) runBatch(ctx context.Context, out *Outcome, tally *stepTally, call tools.Call) (tools.Result, bool, error) {
	prep := l.prepareBatch(ctx, out, tally, call)
	if prep.badArgs != nil {
		return *prep.badArgs, false, nil
	}

	slotTasks := make([]*schedTask, len(prep.slots))
	var tasks []*schedTask
	for i, slot := range prep.slots {
		if slot.refusal != "" {
			continue
		}
		if ctx.Err() != nil {
			slot.result = tools.Errorf("not run: %v", ctx.Err())
			continue
		}
		t := l.batchSlotTask(slot)
		slotTasks[i] = t
		tasks = append(tasks, t)
	}

	if len(tasks) > 0 {
		l.newStepScheduler().execute(ctx, tasks)
		for i, t := range slotTasks {
			if t != nil {
				prep.slots[i].ran = t.ran
				prep.slots[i].result = t.result
			}
		}
	}

	// Fold serially, in call order, so accounting and the evidence trail read
	// exactly as if the calls had been made one after another.
	progressed, err := l.foldBatchOutcomes(out, tally, prep)
	if err != nil {
		return tools.Result{}, progressed, err
	}
	return assembleBatchResult(ctx, prep), progressed, nil
}

// batchStopCause names why runCtx stopped the batch: the turn's own
// cancellation, or the batch wait cap. It never returns nil, because a slot
// reported as stopped must say why.
func batchStopCause(runCtx context.Context) error {
	if err := context.Cause(runCtx); err != nil {
		return err
	}
	return context.Canceled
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
func (l *Loop) admitBatchItem(out *Outcome, tally *stepTally, slot *batchSlot) string {
	args, refusal, schemaInvalid, ok := l.admitCallDetailed(out, tally, scopeBatchInner, "a batch", slot.item.Tool, []byte(slot.item.Args))
	if !ok {
		slot.schemaInvalid = schemaInvalid
		return refusal
	}
	slot.item.Args = jsontext.Value(args)
	if slot.item.MaxLines < 0 || slot.item.MaxLines > maxBatchLines {
		slot.schemaInvalid = true
		return fmt.Sprintf("max_lines must be in 1..%d", maxBatchLines)
	}
	slot.limit = slot.item.MaxLines
	if slot.limit == 0 {
		slot.limit = defaultBatchLines
	}
	if slot.item.Match != "" {
		if len(slot.item.Match) > maxBatchPattern {
			slot.schemaInvalid = true
			return fmt.Sprintf("match is longer than %d bytes", maxBatchPattern)
		}
		re, err := regexp.Compile(slot.item.Match)
		if err != nil {
			slot.schemaInvalid = true
			return fmt.Sprintf("match is not a valid regular expression: %v", err)
		}
		slot.filter = re
	}
	return ""
}

// admitInner delegates to the unified admitCall gate for direct unit tests
// that inspect inner-call admission without a full step tally.
func (l *Loop) admitInner(where, name string, args jsontext.Value) (jsontext.Value, string) {
	normalized, refusal, _ := l.admitCall(nil, nil, scopeBatchInner, where, name, []byte(args))
	return jsontext.Value(normalized), refusal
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

func isJSONObject(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	return jsontext.Value(trimmed).IsValid()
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
	if slot.filter == nil && budget > 0 && isJSONObject(slot.result.Text) {
		overBytes := len(slot.result.Text) > budget
		overLines := slot.limit > 0 && total > slot.limit
		if overBytes {
			capped, truncated := tools.CapTextToBytes(slot.item.Tool, slot.result.Text, budget)
			if !strings.HasSuffix(capped, "\n") {
				capped += "\n"
			}
			return capped, !truncated
		}
		if overLines {
			compact := jsontext.Value(strings.TrimSpace(slot.result.Text))
			if err := compact.Compact(); err == nil && len(compact) <= budget {
				return string(compact) + "\n", true
			}
			capped, truncated := tools.CapTextToBytes(slot.item.Tool, slot.result.Text, budget)
			if !strings.HasSuffix(capped, "\n") {
				capped += "\n"
			}
			return capped, !truncated
		}
	}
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
	case shown < total && !(clipped && shown == 0 && total == 1):
		fmt.Fprintf(&kept, "[%d of %d lines shown; raise max_lines or read the rest on its own]\n", shown, total)
	}
	return kept.String(), slot.filter == nil && !clipped && shown == total
}
