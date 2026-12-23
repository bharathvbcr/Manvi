package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func registerBatchable(t *testing.T, h *harness, name string, handler tools.Handler) {
	t.Helper()
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: name, Description: name,
			InputSchema: []byte(`{"type":"object","properties":{}}`)},
		ReadOnly: true, Batchable: true, Handler: handler,
	}); err != nil {
		t.Fatal(err)
	}
}

func withBatch(t *testing.T, h *harness) {
	t.Helper()
	if err := h.tools.Register(tools.BatchTool()); err != nil {
		t.Fatal(err)
	}
}

// toolResults is every tool result the session projects onto the wire, by call.
func toolResults(t *testing.T, h *harness) map[llm.CallID]string {
	t.Helper()
	msgs, err := h.log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	out := map[llm.CallID]string{}
	for _, m := range msgs {
		for _, block := range m.Content {
			if r, ok := block.(llm.ToolResultBlock); ok {
				var text strings.Builder
				for _, c := range r.Content {
					if tb, ok := c.(llm.TextBlock); ok {
						text.WriteString(tb.Text)
					}
				}
				out[r.ToolCallID] = text.String()
			}
		}
	}
	return out
}

// The point of a batch: its lookups run at the same time, and the model gets
// one result for one call — inner calls never become wire messages.
func TestBatchRunsLookupsConcurrentlyBehindOneResult(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"left"},{"tool":"right"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	var started sync.WaitGroup
	started.Add(2)
	both := make(chan struct{})
	go func() { started.Wait(); close(both) }()
	meet := func(answer string) tools.Handler {
		return func(context.Context, tools.Call) tools.Result {
			started.Done()
			select {
			case <-both:
				return tools.Result{Text: answer}
			case <-time.After(5 * time.Second):
				return tools.Errorf("the other lookup never started: the batch ran serially")
			}
		}
	}
	registerBatchable(t, h, "left", meet("left answer"))
	registerBatchable(t, h, "right", meet("right answer"))

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	results := toolResults(t, h)
	if len(results) != 1 {
		t.Fatalf("the wire carries %d tool results, want exactly the batch's: %v", len(results), results)
	}
	text := results["b1"]
	for _, want := range []string{"left answer", "right answer", "## [1] left", "## [2] right"} {
		if !strings.Contains(text, want) {
			t.Errorf("batch result lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "serially") {
		t.Fatalf("lookups did not overlap:\n%s", text)
	}
	if out.ToolCalls != 3 {
		t.Errorf("ToolCalls = %d, want 3 (the batch and its two lookups)", out.ToolCalls)
	}
}

// Anything that is not a registered, batchable, offered lookup is refused
// inside a batch and never runs.
func TestBatchRefusesWhatIsNotABatchableLookup(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"writer"},{"tool":"devcouncil_batch"},{"tool":"ghost"},{"tool":""},{"tool":"look"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	wrote := 0
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "writer", Description: "writer",
			InputSchema: []byte(`{"type":"object","properties":{}}`)},
		ReadOnly: true, // ReadOnly alone does not admit a tool
		Handler:  func(context.Context, tools.Call) tools.Result { wrote++; return tools.Result{Text: "wrote"} },
	}); err != nil {
		t.Fatal(err)
	}
	registerBatchable(t, h, "look", func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "looked"} })

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if wrote != 0 {
		t.Fatalf("a tool that is not batchable ran %d time(s) inside a batch", wrote)
	}
	text := toolResults(t, h)["b1"]
	for _, want := range []string{"writer cannot run inside a batch", "a batch cannot contain a batch",
		"ghost", "needs a tool name", "looked"} {
		if !strings.Contains(text, want) {
			t.Errorf("batch result lacks %q:\n%s", want, text)
		}
	}
}

func TestBatchKeepsOnlyTheLinesAskedFor(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"lines","match":"^keep"},{"tool":"lines","args":{"n":2},"max_lines":2}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "lines", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "keep one\ndrop\nkeep two\ndrop again\n"}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	text := toolResults(t, h)["b1"]
	first, second, _ := strings.Cut(text, "## [2]")
	if strings.Contains(first, "drop") || !strings.Contains(first, "keep two") ||
		!strings.Contains(first, "[2 of 4 lines matched; 2 shown]") {
		t.Errorf("match filter wrong:\n%s", first)
	}
	if strings.Contains(second, "keep two") || !strings.Contains(second, "[2 of 4 lines shown") {
		t.Errorf("max_lines cap wrong:\n%s", second)
	}
}

// A batch is not a way round the repeat ledger.
func TestBatchCountsInTheRepeatLedger(t *testing.T) {
	call := `{"tool":"probe"}`
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, fmt.Sprintf(`{"calls":[%s,%s,%s,%s]}`, call, call, call, call)),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	var ran atomic.Int32
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		ran.Add(1)
		return tools.Result{Text: "same"}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if got := ran.Load(); got != RepeatLimit {
		t.Fatalf("the identical call ran %d times, want %d", got, RepeatLimit)
	}
	if !strings.Contains(toolResults(t, h)["b1"], "already made") {
		t.Error("the repeat refusal is not in the batch result")
	}
}

func TestBatchArgumentsAreBounded(t *testing.T) {
	var many []string
	for range tools.MaxBatchCalls + 1 {
		many = append(many, `{"tool":"probe"}`)
	}
	for name, args := range map[string]string{
		"empty":                  `{"calls":[]}`,
		"too many":               `{"calls":[` + strings.Join(many, ",") + `]}`,
		"calls not a list":       `{"calls":"read everything"}`,
		"unknown top-level key":  `{"items":[{"tool":"probe"}]}`,
		"extra top-level key":    `{"calls":[{"tool":"probe"}],"extra":true}`,
		"unknown item arguments": `{"calls":[{"tool":"probe","arguments":{"path":"a.go"}}]}`,
		"unknown item params":    `{"calls":[{"tool":"probe","params":{"path":"a.go"}}]}`,
		"flattened parameter":    `{"calls":[{"tool":"probe","path":"a.go"}]}`,
		"bad re":                 `{"calls":[{"tool":"probe","match":"("}]}`,
		"bad cap":                `{"calls":[{"tool":"probe","max_lines":99999}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := build(t, []replay.Turn{toolTurn("b1", tools.BatchToolName, args), textTurn("done")}, nil)
			withBatch(t, h)
			ran := 0
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result { ran++; return tools.Result{Text: "x"} })
			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if ran != 0 {
				t.Errorf("a malformed batch ran %d lookup(s)", ran)
			}
			if !toolResultBlock(t, h, "b1").IsError {
				t.Errorf("malformed batch %s returned IsError=false", name)
			}
			if out.Denied != 0 {
				t.Errorf("argument refusal recorded %d policy denial(s), want 0", out.Denied)
			}
		})
	}
}

// Consecutive single lookups are never scolded or refused; instead they are
// recorded passively as telemetry in session.Log.
func TestSerialLookupsRecordPassiveTelemetryWithoutNotes(t *testing.T) {
	for _, offered := range []bool{true, false} {
		t.Run(fmt.Sprint("batch offered=", offered), func(t *testing.T) {
			h := build(t, []replay.Turn{
				toolTurn("s1", "probe", `{"n":1}`),
				toolTurn("s2", "probe", `{"n":2}`),
				toolTurn("s3", "probe", `{"n":3}`),
				textTurn("done"),
			}, nil)
			if offered {
				withBatch(t, h)
			}
			n := 0
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
				n++
				return tools.Result{Text: fmt.Sprintf("answer %d", n)}
			})
			if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
				t.Fatal(err)
			}
			results := toolResults(t, h)
			for _, id := range []llm.CallID{"s1", "s2", "s3"} {
				if strings.Contains(results[id], "[harness:") {
					t.Errorf("%s carries a harness scolding note: %q", id, results[id])
				}
			}
			var observed []session.SerialLookupData
			for _, ev := range h.log.Events() {
				if ev.Type != session.SerialLookupObserved {
					continue
				}
				var d session.SerialLookupData
				if err := json.Unmarshal(ev.Data, &d); err != nil {
					t.Fatal(err)
				}
				observed = append(observed, d)
			}
			if len(observed) != 3 {
				t.Fatalf("observed %d serial lookup telemetry events, want 3", len(observed))
			}
			for i, d := range observed {
				if d.Tool != "probe" || d.Consecutive != i+1 || d.BatchOffered != offered {
					t.Errorf("telemetry[%d] = %+v, want tool=probe consecutive=%d batch_offered=%v",
						i, d, i+1, offered)
				}
			}
		})
	}
}

// The reason inner calls record their gate verdicts through recordPolicy: a
// batch whose lookup the gate refused must leave the same evidence a top-level
// refusal does, under an ID that never reaches the wire, and the log must still
// project into a valid conversation.
func TestBatchRecordsTheGatesVerdictOnEachInnerCall(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"secret"},{"tool":"qualified"},{"tool":"plain"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "secret", func(context.Context, tools.Call) tools.Result {
		return tools.Result{IsError: true, Blocked: true, Rule: "path.secret", Severity: "hard", Text: "refused: credential path"}
	})
	registerBatchable(t, h, "qualified", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "answered", Rule: "scope.unplanned", Degraded: []string{"index stale"}}
	})
	registerBatchable(t, h, "plain", func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "fine"} })

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Denied != 1 || out.Qualified != 1 {
		t.Fatalf("Denied=%d Qualified=%d, want 1 and 1", out.Denied, out.Qualified)
	}
	var denied, qualified []string
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.PolicyDenied:
			var d session.DenialData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			denied = append(denied, string(d.ToolCallID)+"/"+d.Tool+"/"+d.Rule)
		case session.PolicyQualified:
			var q session.QualificationData
			if err := json.Unmarshal(e.Data, &q); err != nil {
				t.Fatal(err)
			}
			qualified = append(qualified, string(q.ToolCallID)+"/"+q.Tool)
		}
	}
	if len(denied) != 1 || denied[0] != "b1#1/secret/path.secret" {
		t.Errorf("denials recorded = %v, want the inner call's under b1#1", denied)
	}
	if len(qualified) != 1 || qualified[0] != "b1#2/qualified" {
		t.Errorf("qualifications recorded = %v, want the inner call's under b1#2", qualified)
	}
	results := toolResults(t, h)
	if len(results) != 1 || !strings.Contains(results["b1"], "refused: credential path") {
		t.Errorf("the wire must carry one result, holding the refusal: %v", results)
	}
}

// Line caps do not bound a result whose answer is one enormous line.
func TestBatchBoundsBytesAsWellAsLines(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"minified"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "minified", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: strings.Repeat("x", 4*maxBatchCallBytes) + "\nsecond line\n"}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	text := toolResults(t, h)["b1"]
	if len(text) > maxBatchCallBytes+1024 {
		t.Errorf("a one-line answer of %d bytes produced a %d-byte batch result", 4*maxBatchCallBytes, len(text))
	}
	if !strings.Contains(text, "byte bound") || strings.Contains(text, "second line") {
		t.Errorf("the clip must be named and nothing after the line that did not fit kept:\n%.300s", text)
	}
}

func TestBatchSingleLineNonJSONOmitsRaiseMaxLinesWhenClippedAtZero(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"minified"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "minified", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: strings.Repeat("x", maxBatchCallBytes+1024)}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	text := toolResults(t, h)["b1"]
	if !strings.Contains(text, "byte bound") {
		t.Errorf("expected byte bound note in:\n%s", text)
	}
	if strings.Contains(text, "raise max_lines") {
		t.Errorf("single-line non-JSON payload clipped at 0 lines must not suggest raise max_lines:\n%s", text)
	}
}

func TestBatchCapsOversizedSingleLineJSONWithinBudget(t *testing.T) {
	var matches []map[string]any
	for i := range 600 {
		matches = append(matches, map[string]any{
			"path": fmt.Sprintf("pkg/module%03d/handler.go", i),
			"line": i + 1,
			"text": fmt.Sprintf("func HandleRequest%03d(ctx context.Context) error { return processNeedle(%d) }", i, i),
		})
	}
	raw, err := json.Marshal(map[string]any{
		"pattern":   "processNeedle",
		"truncated": true,
		"count":     len(matches),
		"matches":   matches,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= maxBatchCallBytes {
		t.Fatalf("fixture is %d bytes, want > %d", len(raw), maxBatchCallBytes)
	}

	var shown atomic.Int64
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"devcouncil_grep"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "devcouncil_grep", func(context.Context, tools.Call) tools.Result {
		return tools.Result{
			Text:    string(raw),
			OnShown: func() { shown.Add(1) },
		}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	text := toolResults(t, h)["b1"]
	if strings.Contains(text, "raise max_lines") {
		t.Errorf("capped JSON batch result must not contain raise max_lines:\n%s", text)
	}
	if shown.Load() != 0 {
		t.Errorf("OnShown fired %d times on truncated JSON batch result, want 0", shown.Load())
	}
	header := "## [1] devcouncil_grep\n"
	idx := strings.Index(text, header)
	if idx < 0 {
		t.Fatalf("missing section header %q in:\n%s", header, text)
	}
	body := strings.TrimSpace(text[idx+len(header):])
	if len(body) == 0 || len(body) > maxBatchCallBytes {
		t.Fatalf("capped JSON body len = %d, want 1..%d", len(body), maxBatchCallBytes)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("batch JSON body is not valid JSON: %v\n%.400s", err, body)
	}
	if trunc, _ := parsed["output_truncated"].(bool); !trunc {
		t.Errorf("output_truncated = %v, want true", parsed["output_truncated"])
	}
	if origTrunc, _ := parsed["truncated"].(bool); !origTrunc {
		t.Errorf("protected key truncated = %v, want true", parsed["truncated"])
	}
}

func TestBatchPreservesCodeGraphMetadataOnOversizedMultilineResult(t *testing.T) {
	items := make([]map[string]any, 0, 260)
	for i := range 260 {
		items = append(items, map[string]any{
			"file":      fmt.Sprintf("pkg/sub_%03d/file_%03d.go", i, i),
			"line":      i + 1,
			"signature": fmt.Sprintf("func Handler%03d(ctx context.Context, req *Request) (*Response, error) // %s", i, strings.Repeat("x", 90)),
		})
	}
	answerJSON, err := json.Marshal(map[string]any{
		"definitions": map[string]any{
			"items":     items,
			"truncated": true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Construct a pretty-printed >200-line and >32 KiB devcouncil_code envelope.
	envelope := map[string]any{
		"answer":            jsontext.Value(answerJSON),
		"answer_is_partial": true,
		"completeness":      map[string]any{"reasons": []string{"truncated", "stale_index"}},
		"degraded":          []string{"index generation 7 is older than the working tree"},
		"kind":              "explore",
		"stale":             true,
	}
	raw, err := json.Marshal(envelope, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= maxBatchCallBytes || strings.Count(string(raw), "\n") <= defaultBatchLines {
		t.Fatalf("fixture len=%d lines=%d, want >%d bytes and >%d lines",
			len(raw), strings.Count(string(raw), "\n"), maxBatchCallBytes, defaultBatchLines)
	}

	var shown atomic.Int64
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"devcouncil_code"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "devcouncil_code", func(context.Context, tools.Call) tools.Result {
		return tools.Result{
			Text:    string(raw),
			OnShown: func() { shown.Add(1) },
		}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	text := toolResults(t, h)["b1"]
	if shown.Load() != 0 {
		t.Errorf("OnShown fired %d times on truncated devcouncil_code batch result, want 0", shown.Load())
	}
	for _, key := range []string{`"answer_is_partial"`, `"completeness"`, `"degraded"`, `"stale"`} {
		if !strings.Contains(text, key) {
			t.Errorf("truncated devcouncil_code batch result dropped %s", key)
		}
	}
	header := "## [1] devcouncil_code\n"
	idx := strings.Index(text, header)
	if idx < 0 {
		t.Fatalf("missing section header %q", header)
	}
	body := strings.TrimSpace(text[idx+len(header):])
	if len(body) > maxBatchCallBytes {
		t.Errorf("devcouncil_code batch body len = %d, want <= %d", len(body), maxBatchCallBytes)
	}
}

// Each inner handler is told how much of its answer will reach the model, so a
// side effect that assumes the whole answer was seen can decline.
func TestBatchTellsEachHandlerWhatItsAnswerWillBeCutTo(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"see","args":{"n":1}},{"tool":"see","args":{"n":2},"match":"x","max_lines":7}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	var mu sync.Mutex
	views := map[string]tools.View{}
	registerBatchable(t, h, "see", func(ctx context.Context, call tools.Call) tools.Result {
		v, ok := tools.ViewFrom(ctx)
		if !ok {
			return tools.Errorf("no view")
		}
		mu.Lock()
		views[string(call.Arguments)] = v
		mu.Unlock()
		return tools.Result{Text: "x"}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if v := views[`{"n":1}`]; v.MaxLines != defaultBatchLines || v.Filtered || v.MaxBytes != maxBatchCallBytes {
		t.Errorf("default view = %+v", v)
	}
	if v := views[`{"n":2}`]; v.MaxLines != 7 || !v.Filtered {
		t.Errorf("filtered view = %+v", v)
	}
}

// serialProbe registers a batchable "probe" whose every answer differs, so
// each run reads as progress, and returns how many times it ran.
func serialProbe(t *testing.T, h *harness) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: fmt.Sprintf("answer %d", n.Add(1))}
	})
	return &n
}

func probeTurns(ids ...string) []replay.Turn {
	var turns []replay.Turn
	for i, id := range ids {
		turns = append(turns, toolTurn(id, "probe", fmt.Sprintf(`{"n":%d}`, i)))
	}
	return turns
}

func longTurn(c *Config) { c.MaxSteps = 40 }

// Consecutive single lookups are never refused, even past 5 in a row, and
// every lookup runs normally while consecutive counts are recorded in session.Log.
func TestSerialLookupsNeverRefuseAndRecordTelemetry(t *testing.T) {
	turns := probeTurns("s1", "s2", "s3", "s4", "s5", "s6")
	h := build(t, append(turns, textTurn("done")), longTurn)
	withBatch(t, h)
	ran := serialProbe(t, h)

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	results := toolResults(t, h)
	for _, id := range []llm.CallID{"s1", "s2", "s3", "s4", "s5", "s6"} {
		if !strings.HasPrefix(results[id], "answer ") {
			t.Errorf("%s did not run: %q", id, results[id])
		}
		if strings.Contains(results[id], "[harness:") || strings.Contains(results[id], "refused") {
			t.Errorf("%s carried harness scolding or refusal: %q", id, results[id])
		}
	}
	if ran.Load() != 6 {
		t.Errorf("probe ran %d times, want 6", ran.Load())
	}
	var maxRun int
	for _, ev := range h.log.Events() {
		if ev.Type != session.SerialLookupObserved {
			continue
		}
		var d session.SerialLookupData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Consecutive > maxRun {
			maxRun = d.Consecutive
		}
	}
	if maxRun != 6 {
		t.Errorf("max recorded consecutive serial lookups = %d, want 6", maxRun)
	}
}

// Wrapping a lone lookup in a one-call batch is still recorded as a single lookup
// in telemetry, and runs without refusal.
func TestSerialLookupsCountAOneCallBatchInTelemetry(t *testing.T) {
	turns := append(probeTurns("s1", "s2", "s3", "s4"),
		toolTurn("b5", tools.BatchToolName, `{"calls":[{"tool":"probe","args":{"n":"wrapped"}}]}`),
		textTurn("done"))
	h := build(t, turns, longTurn)
	withBatch(t, h)
	ran := serialProbe(t, h)
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 5 {
		t.Errorf("probe ran %d times, want 5", ran.Load())
	}
	var last session.SerialLookupData
	for _, ev := range h.log.Events() {
		if ev.Type == session.SerialLookupObserved {
			if err := json.Unmarshal(ev.Data, &last); err != nil {
				t.Fatal(err)
			}
		}
	}
	if last.Tool != tools.BatchToolName || last.Consecutive != 5 {
		t.Errorf("last telemetry = %+v, want tool=%s consecutive=5", last, tools.BatchToolName)
	}
}

// A step that batches two lookups, or makes a call that is not a lookup, resets
// the passive telemetry consecutive counter.
func TestSerialLookupsResetOnABatchOrANonLookup(t *testing.T) {
	for name, breaker := range map[string]replay.Turn{
		"two-call batch": toolTurn("x", tools.BatchToolName, `{"calls":[{"tool":"probe","args":{"n":"a"}},{"tool":"probe","args":{"n":"b"}}]}`),
		"non-lookup":     toolTurn("x", "edit", `{}`),
	} {
		t.Run(name, func(t *testing.T) {
			turns := append(probeTurns("s1", "s2"), breaker)
			turns = append(turns, probeTurns("t1", "t2")...)
			h := build(t, append(turns, textTurn("done")), longTurn)
			withBatch(t, h)
			serialProbe(t, h)
			if err := h.tools.Register(tools.Tool{
				Schema:  llm.ToolSchema{Name: "edit", Description: "edit", InputSchema: []byte(`{"type":"object","properties":{}}`)},
				Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "edited"} },
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
				t.Fatal(err)
			}
			var seq []int
			for _, ev := range h.log.Events() {
				if ev.Type != session.SerialLookupObserved {
					continue
				}
				var d session.SerialLookupData
				if err := json.Unmarshal(ev.Data, &d); err != nil {
					t.Fatal(err)
				}
				seq = append(seq, d.Consecutive)
			}
			want := []int{1, 2, 1, 2}
			if fmt.Sprint(seq) != fmt.Sprint(want) {
				t.Errorf("consecutive telemetry sequence = %v, want %v", seq, want)
			}
		})
	}
}

// Stringified JSON object arguments in devcouncil_batch are unwrapped once;
// triple-encoded strings, plain strings, empty strings, and non-object values
// are refused before dispatch.
func TestBatchUnwrapsStringifiedObjectArgsOnce(t *testing.T) {
	t.Run("single-wrapped object dispatches unwrapped", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe","args":"{\"path\":\"a.go\"}"}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		var gotArgs string
		registerBatchable(t, h, "probe", func(_ context.Context, call tools.Call) tools.Result {
			gotArgs = string(call.Arguments)
			return tools.Result{Text: "ok"}
		})
		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		if gotArgs != `{"path":"a.go"}` {
			t.Fatalf("inner tool received %q, want %q", gotArgs, `{"path":"a.go"}`)
		}
		if text := toolResults(t, h)["b1"]; !strings.Contains(text, "ok") || strings.Contains(text, "refused") {
			t.Fatalf("unexpected batch result:\n%s", text)
		}
	})

	for _, tc := range []struct {
		name string
		args string
	}{
		{"triple-encoded string", `"\"{\\\"path\\\":\\\"a.go\\\"}\""`},
		{"plain string", `"not an object"`},
		{"empty string", `""`},
		{"stringified array", `"[1,2]"`},
		{"number", `42`},
		{"array", `[1,2]`},
		{"null", `null`},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"calls":[{"tool":"probe","args":%s}]}`, tc.args)
			h := build(t, []replay.Turn{
				toolTurn("b1", tools.BatchToolName, payload),
				textTurn("done"),
			}, nil)
			withBatch(t, h)
			var ran atomic.Int32
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "ran"}
			})
			if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
				t.Fatal(err)
			}
			if ran.Load() != 0 {
				t.Fatalf("%s ran %d time(s), want 0", tc.name, ran.Load())
			}
			if text := toolResults(t, h)["b1"]; !strings.Contains(text, "refused, not run") {
				t.Fatalf("expected refusal in batch result:\n%s", text)
			}
		})
	}
}

// Mixing object and equivalent single-wrapped args in a batch shares the same
// repeat-ledger entry so stringifying cannot bypass RepeatLimit.
func TestBatchRepeatLedgerNormalizesStringifiedArgs(t *testing.T) {
	objCall := `{"tool":"probe","args":{"path":"a.go"}}`
	strCall := `{"tool":"probe","args":"{\"path\":\"a.go\"}"}`
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, fmt.Sprintf(`{"calls":[%s,%s,%s,%s]}`, objCall, strCall, objCall, strCall)),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	var ran atomic.Int32
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		ran.Add(1)
		return tools.Result{Text: "same"}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if got := ran.Load(); got != RepeatLimit {
		t.Fatalf("equivalent object/stringified calls ran %d times, want %d", got, RepeatLimit)
	}
	if !strings.Contains(toolResults(t, h)["b1"], "already made") {
		t.Error("expected repeat refusal in batch result")
	}
}

// One malformed item with flattened or unknown keys is refused with guidance to
// place parameters inside "args", while valid sibling items in the same batch
// still execute and the batch returns IsError=false.
func TestBatchPerItemStrictDecodePreservesValidSiblings(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"good","args":{"path":"a.go"}},{"tool":"good","path":"b.go"},{"tool":"good","arguments":{"path":"c.go"}},{"tool":"good","params":{"path":"d.go"}}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	var gotArgs []string
	registerBatchable(t, h, "good", func(_ context.Context, call tools.Call) tools.Result {
		gotArgs = append(gotArgs, string(call.Arguments))
		return tools.Result{Text: "read:" + string(call.Arguments)}
	})

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(gotArgs) != 1 || gotArgs[0] != `{"path":"a.go"}` {
		t.Fatalf("valid sibling runs = %v, want exactly [{\"path\":\"a.go\"}]", gotArgs)
	}
	block := toolResultBlock(t, h, "b1")
	if block.IsError {
		t.Fatalf("expected IsError=false when a sibling succeeded, got true:\n%s", toolResults(t, h)["b1"])
	}
	if out.Denied != 0 {
		t.Fatalf("out.Denied = %d, want 0 (argument refusals must not log policy denials)", out.Denied)
	}
	text := toolResults(t, h)["b1"]
	for _, want := range []string{
		`read:{"path":"a.go"}`,
		`"path"`,
		`"arguments"`,
		`"params"`,
		`put tool parameters inside "args"`,
		"refused, not run",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("batch result missing %q:\n%s", want, text)
		}
	}
}

// Non-object args (null, non-object strings, arrays, numbers, booleans) are
// refused before handler execution and never enter the repeat ledger.
func TestBatchRefusesNonObjectArgsWithoutEnteringRepeatLedger(t *testing.T) {
	cases := []struct {
		name string
		args string
	}{
		{"null", `null`},
		{"plain string", `"not an object"`},
		{"triple-encoded string", `"\"{\\\"path\\\":\\\"a.go\\\"}\""`},
		{"stringified array", `"[1,2]"`},
		{"array", `[1,2]`},
		{"number", `42`},
		{"boolean true", `true`},
		{"boolean false", `false`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"calls":[{"tool":"probe","args":%s}]}`, tc.args)
			h := build(t, []replay.Turn{
				toolTurn("b1", tools.BatchToolName, payload),
				textTurn("done"),
			}, nil)
			withBatch(t, h)
			var ran atomic.Int32
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "ran"}
			})

			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if ran.Load() != 0 {
				t.Fatalf("%s ran %d time(s), want 0", tc.name, ran.Load())
			}
			if out.Denied != 0 {
				t.Fatalf("out.Denied = %d, want 0", out.Denied)
			}
			block := toolResultBlock(t, h, "b1")
			if !block.IsError {
				t.Fatalf("expected IsError=true when all items refused (%s)", tc.name)
			}
			text := toolResults(t, h)["b1"]
			if !strings.Contains(text, "args must be a JSON object") {
				t.Errorf("expected object guard refusal for %s, got:\n%s", tc.name, text)
			}
			for key := range h.loop.repeats.counts {
				if strings.HasPrefix(key, "probe:") {
					t.Errorf("refused non-object args (%s) entered repeat ledger under key %q", tc.name, key)
				}
			}
		})
	}
}

// ToolResultBlock.IsError is true when zero inner calls succeed (all refused or
// all returning error) and false when at least one inner call succeeds.
func TestBatchIsErrorReflectsInnerOutcomes(t *testing.T) {
	t.Run("all inner calls return error", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"fail"},{"tool":"fail","args":{"n":2}}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		registerBatchable(t, h, "fail", func(context.Context, tools.Call) tools.Result {
			return tools.Errorf("boom")
		})
		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		if !toolResultBlock(t, h, "b1").IsError {
			t.Fatalf("expected IsError=true when every inner call returned an error")
		}
	})

	t.Run("all inner calls refused", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"ghost"},{"tool":"probe","args":null}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		})
		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		if !toolResultBlock(t, h, "b1").IsError {
			t.Fatalf("expected IsError=true when every inner call was refused")
		}
	})

	t.Run("partial success returns IsError false", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"fail"},{"tool":"ok"},{"tool":"ghost"}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		registerBatchable(t, h, "fail", func(context.Context, tools.Call) tools.Result {
			return tools.Errorf("boom")
		})
		registerBatchable(t, h, "ok", func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "worked"}
		})
		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		if toolResultBlock(t, h, "b1").IsError {
			t.Fatalf("expected IsError=false on partial success, got true")
		}
		if text := toolResults(t, h)["b1"]; !strings.Contains(text, "worked") {
			t.Fatalf("batch result missing successful sibling output:\n%s", text)
		}
	})
}

func TestBatchSchemaValidationRefusalsAndHints(t *testing.T) {
	readSchema := []byte(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}},"required":["path"],"additionalProperties":false}`)

	t.Run("misnamed and missing args refused with parameter hints and valid sibling runs", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[`+
				`{"tool":"devcouncil_read_file","args":{"file":"main.go"}},`+
				`{"tool":"devcouncil_read_file","args":{"path":"main.go","offset":"bad"}},`+
				`{"tool":"devcouncil_read_file","args":null},`+
				`{"tool":"devcouncil_read_file","args":{"path":"main.go","limit":10}}`+
				`]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: "devcouncil_read_file", Description: "read", InputSchema: readSchema},
			ReadOnly: true, Batchable: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "read:" + string(call.Arguments)}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if ran.Load() != 1 {
			t.Fatalf("handler ran %d times, want 1 (only the valid sibling)", ran.Load())
		}
		if out.Denied != 0 {
			t.Fatalf("Denied = %d, want 0 (argument refusals must not set Rule or PolicyDenied)", out.Denied)
		}
		resBlock := toolResultBlock(t, h, "b1")
		if resBlock.IsError {
			t.Fatalf("expected IsError=false on partial success, got true")
		}
		text := toolResults(t, h)["b1"]
		for _, want := range []string{
			`missing required field "path"`,
			`unknown field "file"`,
			`allowed: limit, offset, path`,
			`field "offset" must be integer, got string`,
			`args must be a JSON object`,
			`read:{"path":"main.go","limit":10}`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("batch result missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("refused schema calls do not consume repeat ledger", func(t *testing.T) {
		bad := `{"tool":"devcouncil_read_file","args":{"file":"main.go"}}`
		good := `{"tool":"devcouncil_read_file","args":{"path":"main.go"}}`
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, fmt.Sprintf(`{"calls":[%s,%s,%s,%s]}`, bad, bad, bad, bad)),
			toolTurn("b2", tools.BatchToolName, fmt.Sprintf(`{"calls":[%s]}`, good)),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: "devcouncil_read_file", Description: "read", InputSchema: readSchema},
			ReadOnly: true, Batchable: true,
			Handler: func(context.Context, tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		if ran.Load() != 1 {
			t.Fatalf("handler ran %d times, want 1", ran.Load())
		}
		if strings.Contains(toolResults(t, h)["b1"], "already made") {
			t.Fatalf("refused invalid calls should not hit repeat ledger:\n%s", toolResults(t, h)["b1"])
		}
		if !toolResultBlock(t, h, "b1").IsError {
			t.Fatal("b1: expected IsError=true when all items refused")
		}
		if toolResultBlock(t, h, "b2").IsError {
			t.Fatal("b2: expected IsError=false when valid call succeeds")
		}
	})

	t.Run("direct runBatch decodes items strictly per-item so valid sibling still runs", func(t *testing.T) {
		h := build(t, []replay.Turn{textTurn("done")}, nil)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: "devcouncil_read_file", Description: "read", InputSchema: readSchema},
			ReadOnly: true, Batchable: true,
			Handler: func(context.Context, tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}
		h.loop.offered = map[string]struct{}{"devcouncil_read_file": {}}
		h.loop.candidates = h.loop.offered

		res, _, err := h.loop.runBatch(context.Background(), &Outcome{}, &stepTally{}, tools.Call{
			ID:   "b1",
			Name: tools.BatchToolName,
			Arguments: []byte(`{"calls":[` +
				`{"tool":"devcouncil_read_file","pattern":"Run"},` +
				`{"tool":"devcouncil_read_file","args":{"path":"main.go"}}` +
				`]}`),
		})
		if err != nil {
			t.Fatalf("runBatch err = %v, want nil", err)
		}
		if res.IsError {
			t.Fatalf("expected IsError=false when valid sibling succeeded; text:\n%s", res.Text)
		}
		if ran.Load() != 1 {
			t.Fatalf("ran = %d, want 1", ran.Load())
		}
		if !strings.Contains(res.Text, "refused, not run") || !strings.Contains(res.Text, "allowed item keys") {
			t.Fatalf("expected per-item refusal with allowed item keys:\n%s", res.Text)
		}
	})
}

func TestBatchSchemaValidationCompositeSchemas(t *testing.T) {
	cases := []struct {
		name        string
		schema      string
		invalidArgs string
		validArgs   string
	}{
		{
			name:        "oneOf at root",
			schema:      `{"type":"object","properties":{"id":{"type":"string"},"slug":{"type":"string"}},"oneOf":[{"required":["id"]},{"required":["slug"]}],"additionalProperties":false}`,
			invalidArgs: `{"id":"1","extra":"rejected"}`,
			validArgs:   `{"id":"1"}`,
		},
		{
			name:        "anyOf at root",
			schema:      `{"type":"object","properties":{"a":{"type":"string"}},"anyOf":[{"required":["a"]}]}`,
			invalidArgs: `{"unknown":true}`,
			validArgs:   `{"a":"ok"}`,
		},
		{
			name:        "$ref in property",
			schema:      `{"$defs":{"tag":{"type":"string"}},"type":"object","properties":{"tag":{"$ref":"#/$defs/tag"}},"required":["tag"],"additionalProperties":false}`,
			invalidArgs: `{"tag":42}`,
			validArgs:   `{"tag":"v1"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{textTurn("done")}, nil)
			withBatch(t, h)
			if err := h.tools.Register(tools.Tool{
				Schema:   llm.ToolSchema{Name: "complex", Description: "complex", InputSchema: []byte(tc.schema)},
				ReadOnly: true, Batchable: true,
				Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
			}); err != nil {
				t.Fatal(err)
			}
			h.loop.offered = map[string]struct{}{"complex": {}}
			h.loop.candidates = h.loop.offered

			if _, refusal := h.loop.admitInner(t.Context(), "a batch", "complex", []byte(tc.invalidArgs)); refusal == "" {
				t.Fatalf("expected composite schema to reject invalid args %s", tc.invalidArgs)
			}
			if _, refusal := h.loop.admitInner(t.Context(), "a batch", "complex", []byte(tc.validArgs)); refusal != "" {
				t.Fatalf("expected composite schema to admit valid args %s, got refusal: %s", tc.validArgs, refusal)
			}
			if _, refusal := h.loop.admitInner(t.Context(), "a batch", "complex", []byte(`null`)); refusal == "" {
				t.Fatalf("expected non-object args to be refused")
			}
		})
	}
}

func TestBatchSchemaValidationFullRulesAndHooks(t *testing.T) {
	t.Run("enum, minimum/maximum, and array items enforced before execution", func(t *testing.T) {
		graphSchema := []byte(`{
			"type":"object",
			"properties":{
				"kind":{"type":"string","enum":["callers","callees"]},
				"depth":{"type":"integer","minimum":1,"maximum":5},
				"targets":{"type":"array","items":{"type":"string"}}
			},
			"required":["kind"],
			"additionalProperties":false
		}`)
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[`+
				`{"tool":"devcouncil_code","args":{"kind":"invalid"}},`+
				`{"tool":"devcouncil_code","args":{"kind":"callers","depth":0}},`+
				`{"tool":"devcouncil_code","args":{"kind":"callers","depth":6}},`+
				`{"tool":"devcouncil_code","args":{"kind":"callers","targets":[123]}},`+
				`{"tool":"devcouncil_code","args":{"kind":"callers","depth":2,"targets":["Foo"]}}`+
				`]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: "devcouncil_code", Description: "code graph", InputSchema: graphSchema},
			ReadOnly: true, Batchable: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "graph:" + string(call.Arguments)}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if ran.Load() != 1 {
			t.Fatalf("handler ran %d times, want 1 (only valid sibling)", ran.Load())
		}
		if out.Denied != 0 {
			t.Fatalf("Denied = %d, want 0", out.Denied)
		}
		if toolResultBlock(t, h, "b1").IsError {
			t.Fatalf("expected IsError=false on partial success")
		}
		text := toolResults(t, h)["b1"]
		for _, want := range []string{
			`"callers"`,
			`"callees"`,
			`depth`,
			`targets`,
			`graph:{"kind":"callers","depth":2,"targets":["Foo"]}`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("batch result missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("omitted additionalProperties allows extra keys per JSON Schema", func(t *testing.T) {
		openSchema := []byte(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"open_lookup","args":{"path":"main.go","extra":true}}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: "open_lookup", Description: "open", InputSchema: openSchema},
			ReadOnly: true, Batchable: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "open:" + string(call.Arguments)}
			},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		if ran.Load() != 1 {
			t.Fatalf("handler ran %d times, want 1", ran.Load())
		}
		if toolResultBlock(t, h, "b1").IsError {
			t.Fatalf("expected IsError=false for open-object schema:\n%s", toolResults(t, h)["b1"])
		}
	})

	t.Run("OnValidationError hook runs and rejected calls do not pollute repeat ledger or ToolCalls", func(t *testing.T) {
		readSchema := []byte(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`)
		h := build(t, []replay.Turn{textTurn("done")}, nil)
		withBatch(t, h)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: "devcouncil_read_file", Description: "read", InputSchema: readSchema},
			ReadOnly: true, Batchable: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "read:" + string(call.Arguments)}
			},
			OnValidationError: func(_ context.Context, call tools.Call, errRes tools.Result) tools.Result {
				var args struct {
					Path   string `json:"path"`
					Offset int    `json:"offset"`
					Limit  int    `json:"limit"`
				}
				if err := json.Unmarshal(call.Arguments, &args, json.RejectUnknownMembers(true)); err == nil &&
					args.Path != "" && (args.Offset < 0 || args.Limit < 0) {
					return tools.Errorf("offset and limit must not be negative")
				}
				return errRes
			},
		}); err != nil {
			t.Fatal(err)
		}
		h.loop.offered = map[string]struct{}{"devcouncil_read_file": {}}
		h.loop.candidates = h.loop.offered

		// Issue RepeatLimit+2 identical invalid calls with negative offset so any
		// repeat-ledger entry would trip the repeat limit.
		negCall := `{"tool":"devcouncil_read_file","args":{"path":"main.go","offset":-1}}`
		calls := make([]string, RepeatLimit+2)
		for i := range calls {
			calls[i] = negCall
		}
		out := &Outcome{}
		res, progressed, err := h.loop.runBatch(context.Background(), out, &stepTally{}, tools.Call{
			ID:        "b1",
			Name:      tools.BatchToolName,
			Arguments: []byte(fmt.Sprintf(`{"calls":[%s]}`, strings.Join(calls, ","))),
		})
		if err != nil {
			t.Fatalf("runBatch err = %v, want nil", err)
		}
		if progressed {
			t.Fatalf("progressed = true, want false when all inner calls refused")
		}
		if !res.IsError {
			t.Fatalf("expected IsError=true when all inner calls refused")
		}
		if ran.Load() != 0 {
			t.Fatalf("handler ran %d times, want 0", ran.Load())
		}
		if out.ToolCalls != 0 {
			t.Fatalf("out.ToolCalls = %d, want 0", out.ToolCalls)
		}
		if out.Repeated != 0 {
			t.Fatalf("out.Repeated = %d, want 0", out.Repeated)
		}
		if out.Denied != 0 {
			t.Fatalf("out.Denied = %d, want 0", out.Denied)
		}
		if !strings.Contains(res.Text, "offset and limit must not be negative") {
			t.Fatalf("expected OnValidationError message in batch result:\n%s", res.Text)
		}
		if strings.Contains(res.Text, "already made") {
			t.Fatalf("refused invalid calls must not hit repeat ledger:\n%s", res.Text)
		}
	})
}

func TestBatchRepeatCountResetsAfterWorkspaceMutation(t *testing.T) {
	const cycles = RepeatLimit + 2
	batchArgs := `{"calls":[{"tool":"read_file","args":{"path":"main.go"}}]}`
	var turns []replay.Turn
	for i := 0; i < cycles; i++ {
		turns = append(turns,
			toolTurn(fmt.Sprintf("e%d", i), "edit_file", fmt.Sprintf(`{"path":"main.go","version":%d}`, i)),
			toolTurn(fmt.Sprintf("b%d", i), tools.BatchToolName, batchArgs),
		)
	}
	turns = append(turns, textTurn("done"))

	h := build(t, turns, func(c *Config) { c.MaxSteps = 100 })
	withBatch(t, h)
	var editRan int
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name: "edit_file", Description: "edit_file",
			InputSchema: []byte(`{"type":"object","properties":{}}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			editRan++
			return tools.Result{Text: "edited", Wrote: []string{"main.go"}}
		},
	}); err != nil {
		t.Fatal(err)
	}
	var readRan atomic.Int32
	registerBatchable(t, h, "read_file", func(context.Context, tools.Call) tools.Result {
		n := readRan.Add(1)
		return tools.Result{Text: fmt.Sprintf("version %d\n", n)}
	})

	out, err := h.loop.Run(context.Background(), userMsg("edit and inspect"))
	if err != nil {
		t.Fatal(err)
	}
	if editRan != cycles {
		t.Fatalf("edit_file ran %d times, want %d", editRan, cycles)
	}
	if got := int(readRan.Load()); got != cycles {
		t.Fatalf("read_file inside batch ran %d times, want %d", got, cycles)
	}
	if out.Repeated != 0 {
		t.Fatalf("Repeated = %d, want 0", out.Repeated)
	}
	results := toolResults(t, h)
	for i := 0; i < cycles; i++ {
		text := results[llm.CallID(fmt.Sprintf("b%d", i))]
		if strings.Contains(text, "refused, not run") || strings.Contains(text, "already made") {
			t.Fatalf("batch b%d unexpectedly refused:\n%s", i, text)
		}
	}
}

func TestBatchRepeatRefusalMentionsWorkspaceChange(t *testing.T) {
	call := `{"tool":"probe"}`
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, fmt.Sprintf(`{"calls":[%s,%s,%s,%s]}`, call, call, call, call)),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "same"}
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if text := toolResults(t, h)["b1"]; !strings.Contains(text, "since the last workspace change") {
		t.Fatalf("expected batch repeat refusal to mention workspace change:\n%s", text)
	}
}

func TestBatchNormalizesOptionalNullsAndQuotedScalars(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[
			{"tool":"read_chunk","args":{"path":"main.go","offset":"10","limit":"50","ratio":"0.5","raw":"true","filter":null}},
			{"tool":"read_chunk","args":{"path":null,"limit":"bad"}}
		]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)

	var gotArgs []byte
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "read_chunk",
			Description: "read a chunk",
			InputSchema: []byte(`{
				"type":"object",
				"required":["path"],
				"additionalProperties":false,
				"properties":{
					"path":{"type":"string"},
					"offset":{"type":"integer"},
					"limit":{"type":"integer"},
					"ratio":{"type":"number"},
					"raw":{"type":"boolean"},
					"filter":{"type":"string"}
				}
			}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			gotArgs = append([]byte(nil), call.Arguments...)
			return tools.Result{Text: "chunk-ok\n"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	resText := toolResults(t, h)["b1"]
	if !strings.Contains(resText, "chunk-ok") {
		t.Fatalf("first batch item should have been normalized and executed:\n%s", resText)
	}
	if !strings.Contains(resText, "refused, not run") {
		t.Fatalf("second batch item with required null should have been refused:\n%s", resText)
	}

	var decoded struct {
		Path   string  `json:"path"`
		Offset int     `json:"offset"`
		Limit  int     `json:"limit"`
		Ratio  float64 `json:"ratio"`
		Raw    bool    `json:"raw"`
	}
	if err := json.Unmarshal(gotArgs, &decoded); err != nil {
		t.Fatalf("handler received unparseable normalized batch args %q: %v", string(gotArgs), err)
	}
	if decoded.Path != "main.go" || decoded.Offset != 10 || decoded.Limit != 50 || decoded.Ratio != 0.5 || !decoded.Raw {
		t.Fatalf("unexpected normalized batch args %q -> %+v", string(gotArgs), decoded)
	}
	if strings.Contains(string(gotArgs), `"filter"`) {
		t.Errorf("optional null field filter should be omitted from normalized batch args: %s", string(gotArgs))
	}
}
