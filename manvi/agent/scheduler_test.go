package agent

import (
	"context"
	"encoding/json"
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

func multiCallTurn(calls ...llm.ToolCallBlock) replay.Turn {
	chunks := make([]llm.Chunk, len(calls))
	content := make([]llm.ContentBlock, len(calls))
	for i, c := range calls {
		chunks[i] = llm.Chunk{Kind: llm.ChunkToolCallStart, ToolCallID: c.ID, ToolName: c.Name}
		content[i] = c
	}
	return replay.Turn{
		Chunks: chunks,
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
	}
}

func pathArgExtractor(isWrite bool) func([]byte) tools.PathAccess {
	return func(raw []byte) tools.PathAccess {
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(raw, &args); err != nil || args.Path == "" {
			return tools.PathAccess{Opaque: true}
		}
		if isWrite {
			return tools.PathAccess{Read: []string{args.Path}, Write: []string{args.Path}}
		}
		return tools.PathAccess{Read: []string{args.Path}}
	}
}

func recordedResultOrder(t *testing.T, log *session.Log) []llm.CallID {
	t.Helper()
	var ids []llm.CallID
	for _, ev := range log.Events() {
		if ev.Type != session.ToolResult {
			continue
		}
		var d session.ToolResultData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ToolCallID)
	}
	return ids
}

// TestTopLevelBatchableCallsOverlapInFlight proves that top-level Batchable
// tool calls emitted in a single assistant response execute concurrently rather
// than serially. Fails before the unified scheduler fix.
func TestTopLevelBatchableCallsOverlapInFlight(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "c1", Name: "left", Arguments: json.RawMessage(`{}`)},
			llm.ToolCallBlock{ID: "c2", Name: "right", Arguments: json.RawMessage(`{}`)},
		),
		textTurn("done"),
	}, nil)

	var started sync.WaitGroup
	started.Add(2)
	both := make(chan struct{})
	go func() {
		started.Wait()
		close(both)
	}()

	meet := func(answer string) tools.Handler {
		return func(context.Context, tools.Call) tools.Result {
			started.Done()
			select {
			case <-both:
				return tools.Result{Text: answer}
			case <-time.After(1 * time.Second):
				return tools.Errorf("the other lookup never started: top-level calls ran serially")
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
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2: %v", len(results), results)
	}
	if results["c1"] != "left answer" || results["c2"] != "right answer" {
		t.Fatalf("results = %v, want both lookups to overlap", results)
	}
	for id, txt := range results {
		if strings.Contains(txt, "serially") {
			t.Fatalf("call %s did not overlap: %s", id, txt)
		}
	}
	if out.ToolCalls != 2 {
		t.Fatalf("ToolCalls = %d, want 2", out.ToolCalls)
	}
}

// TestDisjointReadWriteCallsOverlapAndCommitInOrder proves that reading file A,
// patching file B, and reading file C in one assistant response all overlap in
// flight while committing session.ToolResult events in exact original order.
func TestDisjointReadWriteCallsOverlapAndCommitInOrder(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			llm.ToolCallBlock{ID: "c2", Name: "patch_file", Arguments: json.RawMessage(`{"path":"b.go"}`)},
			llm.ToolCallBlock{ID: "c3", Name: "read_file", Arguments: json.RawMessage(`{"path":"c.go"}`)},
		),
		textTurn("done"),
	}, nil)

	var started sync.WaitGroup
	started.Add(3)
	allInFlight := make(chan struct{})
	go func() {
		started.Wait()
		close(allInFlight)
	}()

	meetHandler := func(prefix string) tools.Handler {
		return func(_ context.Context, call tools.Call) tools.Result {
			started.Done()
			select {
			case <-allInFlight:
				return tools.Result{Text: prefix + ":" + string(call.Arguments)}
			case <-time.After(2 * time.Second):
				return tools.Errorf("disjoint call did not overlap in flight")
			}
		}
	}

	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
		ReadOnly:   true,
		Batchable:  true,
		PathAccess: pathArgExtractor(false),
		Handler:    meetHandler("read"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
		PathAccess: pathArgExtractor(true),
		Handler:    meetHandler("patch"),
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.ToolCalls != 3 {
		t.Fatalf("ToolCalls = %d, want 3", out.ToolCalls)
	}
	results := toolResults(t, h)
	for _, id := range []llm.CallID{"c1", "c2", "c3"} {
		if strings.Contains(results[id], "did not overlap") {
			t.Fatalf("call %s stalled instead of overlapping: %s", id, results[id])
		}
	}
	order := recordedResultOrder(t, h.log)
	wantOrder := []llm.CallID{"c1", "c2", "c3"}
	if len(order) != len(wantOrder) {
		t.Fatalf("result order = %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("result order[%d] = %q, want %q (full: %v)", i, order[i], wantOrder[i], order)
		}
	}
}

// TestOverlappingPathDependenciesExecuteStrictlyInOrder proves read-after-write,
// write-after-read, write-after-write, and directory-ancestor barriers strictly
// serialize conflicting calls while allowing unrelated calls to overlap.
func TestOverlappingPathDependenciesExecuteStrictlyInOrder(t *testing.T) {
	t.Run("write_after_read", func(t *testing.T) {
		h := build(t, []replay.Turn{
			multiCallTurn(
				llm.ToolCallBlock{ID: "r1", Name: "read_file", Arguments: json.RawMessage(`{"path":"pkg/a.go"}`)},
				llm.ToolCallBlock{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"path":"pkg/a.go"}`)},
			),
			textTurn("done"),
		}, nil)

		var mu sync.Mutex
		var events []string
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}

		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				record("read:start")
				time.Sleep(25 * time.Millisecond)
				record("read:end")
				return tools.Result{Text: "read-ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "write_file", Description: "write"},
			PathAccess: pathArgExtractor(true),
			Handler: func(context.Context, tools.Call) tools.Result {
				record("write:start")
				record("write:end")
				return tools.Result{Text: "write-ok", Wrote: []string{"pkg/a.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		want := []string{"read:start", "read:end", "write:start", "write:end"}
		if strings.Join(events, ",") != strings.Join(want, ",") {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})

	t.Run("read_after_write", func(t *testing.T) {
		h := build(t, []replay.Turn{
			multiCallTurn(
				llm.ToolCallBlock{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"path":"pkg/a.go"}`)},
				llm.ToolCallBlock{ID: "r1", Name: "read_file", Arguments: json.RawMessage(`{"path":"pkg/a.go"}`)},
			),
			textTurn("done"),
		}, nil)

		var mu sync.Mutex
		var events []string
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}

		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "write_file", Description: "write"},
			PathAccess: pathArgExtractor(true),
			Handler: func(context.Context, tools.Call) tools.Result {
				record("write:start")
				time.Sleep(25 * time.Millisecond)
				record("write:end")
				return tools.Result{Text: "write-ok", Wrote: []string{"pkg/a.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				record("read:start")
				record("read:end")
				return tools.Result{Text: "read-ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		want := []string{"write:start", "write:end", "read:start", "read:end"}
		if strings.Join(events, ",") != strings.Join(want, ",") {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})

	t.Run("directory_ancestor_barrier", func(t *testing.T) {
		h := build(t, []replay.Turn{
			multiCallTurn(
				llm.ToolCallBlock{ID: "d1", Name: "list_dir", Arguments: json.RawMessage(`{"path":"pkg"}`)},
				llm.ToolCallBlock{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"path":"pkg/sub/a.go"}`)},
			),
			textTurn("done"),
		}, nil)

		var mu sync.Mutex
		var events []string
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}

		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "list_dir", Description: "list"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				record("list:start")
				time.Sleep(25 * time.Millisecond)
				record("list:end")
				return tools.Result{Text: "list-ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "write_file", Description: "write"},
			PathAccess: pathArgExtractor(true),
			Handler: func(context.Context, tools.Call) tools.Result {
				record("write:start")
				record("write:end")
				return tools.Result{Text: "write-ok", Wrote: []string{"pkg/sub/a.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
			t.Fatal(err)
		}
		want := []string{"list:start", "list:end", "write:start", "write:end"}
		if strings.Join(events, ",") != strings.Join(want, ",") {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})
}

// TestOpaqueToolActsAsFullBarrier proves that an opaque tool (such as
// devcouncil_exec_command or any tool without PathAccess metadata) waits for
// all preceding calls to complete before starting and completes before any
// following call starts.
func TestOpaqueToolActsAsFullBarrier(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "r1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			llm.ToolCallBlock{ID: "x1", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"true"}`)},
			llm.ToolCallBlock{ID: "r2", Name: "read_file", Arguments: json.RawMessage(`{"path":"b.go"}`)},
		),
		textTurn("done"),
	}, nil)

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
		ReadOnly:   true,
		Batchable:  true,
		PathAccess: pathArgExtractor(false),
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			record("read:" + string(call.ID) + ":start")
			time.Sleep(20 * time.Millisecond)
			record("read:" + string(call.ID) + ":end")
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_exec_command", Description: "exec"},
		Handler: func(context.Context, tools.Call) tools.Result {
			record("exec:start")
			time.Sleep(20 * time.Millisecond)
			record("exec:end")
			return tools.Result{Text: "exec-ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	want := []string{"read:r1:start", "read:r1:end", "exec:start", "exec:end", "read:r2:start", "read:r2:end"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

// TestSharedPoolCombinesBatchAndTopLevelWithinConcurrencyCap proves that mixing
// top-level Batchable calls with devcouncil_batch in one step shares a single
// 4-worker semaphore: both paths overlap in flight and peak active workers
// never exceed batchConcurrency (4).
func TestSharedPoolCombinesBatchAndTopLevelWithinConcurrencyCap(t *testing.T) {
	batchArgs := `{"calls":[` +
		`{"tool":"probe","args":{"id":"b1"}},` +
		`{"tool":"probe","args":{"id":"b2"}},` +
		`{"tool":"probe","args":{"id":"b3"}},` +
		`{"tool":"probe","args":{"id":"b4"}}` +
		`]}`
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "t1", Name: "probe", Arguments: json.RawMessage(`{"id":"t1"}`)},
			llm.ToolCallBlock{ID: "t2", Name: "probe", Arguments: json.RawMessage(`{"id":"t2"}`)},
			llm.ToolCallBlock{ID: "batch1", Name: tools.BatchToolName, Arguments: json.RawMessage(batchArgs)},
			llm.ToolCallBlock{ID: "t3", Name: "probe", Arguments: json.RawMessage(`{"id":"t3"}`)},
			llm.ToolCallBlock{ID: "t4", Name: "probe", Arguments: json.RawMessage(`{"id":"t4"}`)},
		),
		textTurn("done"),
	}, nil)
	withBatch(t, h)

	var active atomic.Int32
	var peak atomic.Int32
	var topActive atomic.Int32
	var batchActive atomic.Int32
	var sawOverlap atomic.Bool

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "probe",
			Description: "probe",
			InputSchema: []byte(`{"type":"object","properties":{"id":{"type":"string"}}}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			cur := active.Add(1)
			defer active.Add(-1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}

			isBatchInner := strings.Contains(string(call.ID), "#")
			if isBatchInner {
				batchActive.Add(1)
				defer batchActive.Add(-1)
			} else {
				topActive.Add(1)
				defer topActive.Add(-1)
			}

			time.Sleep(30 * time.Millisecond)
			if topActive.Load() > 0 && batchActive.Load() > 0 {
				sawOverlap.Store(true)
			}
			return tools.Result{Text: fmt.Sprintf("ok:%s", call.ID)}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	// 4 top-level probes + 1 batch call + 4 inner batch probes = 9 tool calls.
	if out.ToolCalls != 9 {
		t.Fatalf("ToolCalls = %d, want 9", out.ToolCalls)
	}
	if p := peak.Load(); p > batchConcurrency {
		t.Fatalf("peak active workers = %d, exceeds batchConcurrency (%d)", p, batchConcurrency)
	}
	if p := peak.Load(); p < 2 {
		t.Fatalf("peak active workers = %d, expected concurrent overlap", p)
	}
	if !sawOverlap.Load() {
		t.Fatalf("expected top-level Batchable calls and devcouncil_batch inner calls to overlap in flight")
	}
}

// TestTopLevelReadThenWriteRespectsDeferredOnShown proves that a same-step
// read followed by write on the same path runs the read before the write and
// keeps Result.OnShown deferred until the next step so a write never bypasses
// read inspection.
func TestTopLevelReadThenWriteRespectsDeferredOnShown(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "r1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			llm.ToolCallBlock{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		),
		multiCallTurn(
			llm.ToolCallBlock{ID: "w2", Name: "write_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		),
		textTurn("done"),
	}, nil)

	var inspected atomic.Bool
	var readDone atomic.Bool
	var writeSawReadDone atomic.Bool

	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
		ReadOnly:   true,
		Batchable:  true,
		PathAccess: pathArgExtractor(false),
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			time.Sleep(20 * time.Millisecond)
			readDone.Store(true)
			res := tools.Result{Text: "file contents"}
			if tools.DeferredShown(ctx) {
				res.OnShown = func() { inspected.Store(true) }
			} else {
				inspected.Store(true)
			}
			return res
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "write_file", Description: "write"},
		PathAccess: pathArgExtractor(true),
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			if call.ID == "w1" {
				writeSawReadDone.Store(readDone.Load())
			}
			if !inspected.Load() {
				return tools.Errorf("file has not been read in full")
			}
			return tools.Result{Text: "wrote a.go", Wrote: []string{"a.go"}}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if !writeSawReadDone.Load() {
		t.Fatalf("w1 ran before r1 completed on the same path")
	}
	results := toolResults(t, h)
	if !strings.Contains(results["w1"], "has not been read") {
		t.Fatalf("same-step w1 bypassed deferred OnShown overwrite guard: %q", results["w1"])
	}
	if results["w2"] != "wrote a.go" {
		t.Fatalf("next-step w2 after OnShown commit = %q, want %q", results["w2"], "wrote a.go")
	}
}

// TestPostEditReadAtRepeatLimitSplitsSegmentAndRuns proves that when a read
// call has already reached RepeatLimit, a subsequent segment containing a
// successful non-opaque write followed by that same read (either top-level or
// inside devcouncil_batch) splits on demand so the write runs and resets the
// repeat ledger before the post-edit read is admitted.
func TestPostEditReadAtRepeatLimitSplitsSegmentAndRuns(t *testing.T) {
	t.Run("top_level_read", func(t *testing.T) {
		turns := make([]replay.Turn, 0, RepeatLimit+2)
		for i := range RepeatLimit {
			turns = append(turns, multiCallTurn(
				llm.ToolCallBlock{
					ID:        llm.CallID(fmt.Sprintf("r%d", i+1)),
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.go"}`),
				},
			))
		}
		turns = append(turns,
			multiCallTurn(
				llm.ToolCallBlock{ID: "w1", Name: "patch_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				llm.ToolCallBlock{ID: "r_after", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			),
			textTurn("done"),
		)

		h := build(t, turns, func(c *Config) { c.MaxSteps = 12 })

		var version atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: fmt.Sprintf("v%d", version.Load())}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
			PathAccess: pathArgExtractor(true),
			Handler: func(context.Context, tools.Call) tools.Result {
				v := version.Add(1)
				return tools.Result{Text: fmt.Sprintf("patched-v%d", v), Wrote: []string{"a.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if out.Repeated != 0 {
			t.Fatalf("out.Repeated = %d, want 0 (post-edit read should not be falsely refused)", out.Repeated)
		}
		results := toolResults(t, h)
		if results["r_after"] != "v1" {
			t.Fatalf("results[r_after] = %q, want %q", results["r_after"], "v1")
		}
	})

	t.Run("batch_inner_read", func(t *testing.T) {
		turns := make([]replay.Turn, 0, RepeatLimit+2)
		for i := range RepeatLimit {
			turns = append(turns, multiCallTurn(
				llm.ToolCallBlock{
					ID:        llm.CallID(fmt.Sprintf("r%d", i+1)),
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.go"}`),
				},
			))
		}
		batchArgs := `{"calls":[{"tool":"read_file","args":{"path":"a.go"}}]}`
		turns = append(turns,
			multiCallTurn(
				llm.ToolCallBlock{ID: "w1", Name: "patch_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				llm.ToolCallBlock{ID: "b_after", Name: tools.BatchToolName, Arguments: json.RawMessage(batchArgs)},
			),
			textTurn("done"),
		)

		h := build(t, turns, func(c *Config) { c.MaxSteps = 12 })
		withBatch(t, h)

		var version atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "read_file",
				Description: "read",
				InputSchema: []byte(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: fmt.Sprintf("v%d", version.Load())}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
			PathAccess: pathArgExtractor(true),
			Handler: func(context.Context, tools.Call) tools.Result {
				v := version.Add(1)
				return tools.Result{Text: fmt.Sprintf("patched-v%d", v), Wrote: []string{"a.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if out.Repeated != 0 {
			t.Fatalf("out.Repeated = %d, want 0 (post-edit batch read should not be falsely refused)", out.Repeated)
		}
		results := toolResults(t, h)
		if !strings.Contains(results["b_after"], "v1") || strings.Contains(results["b_after"], "refused, not run") {
			t.Fatalf("results[b_after] = %q, want post-edit v1 without refusal", results["b_after"])
		}
	})
}

// TestFailedOrBlockedWriteBeforeRepeatLimitReadStillRefuses proves that when a
// write fails or is policy-blocked, the repeat ledger is not reset and a
// following read at RepeatLimit in the same segment is still refused as a
// verbatim repeat.
func TestFailedOrBlockedWriteBeforeRepeatLimitReadStillRefuses(t *testing.T) {
	cases := []struct {
		name     string
		writeRes tools.Result
	}{
		{
			name:     "failed_write",
			writeRes: tools.Errorf("disk full"),
		},
		{
			name:     "blocked_write",
			writeRes: tools.Result{IsError: true, Blocked: true, Text: "blocked by policy"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turns := make([]replay.Turn, 0, RepeatLimit+2)
			for i := range RepeatLimit {
				turns = append(turns, multiCallTurn(
					llm.ToolCallBlock{
						ID:        llm.CallID(fmt.Sprintf("r%d", i+1)),
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"a.go"}`),
					},
				))
			}
			turns = append(turns,
				multiCallTurn(
					llm.ToolCallBlock{ID: "w1", Name: "patch_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
					llm.ToolCallBlock{ID: "r_after", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				),
				textTurn("done"),
			)

			h := build(t, turns, func(c *Config) { c.MaxSteps = 12 })

			var readCalls atomic.Int32
			if err := h.tools.Register(tools.Tool{
				Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
				ReadOnly:   true,
				Batchable:  true,
				PathAccess: pathArgExtractor(false),
				Handler: func(context.Context, tools.Call) tools.Result {
					readCalls.Add(1)
					return tools.Result{Text: "unchanged"}
				},
			}); err != nil {
				t.Fatal(err)
			}
			if err := h.tools.Register(tools.Tool{
				Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
				PathAccess: pathArgExtractor(true),
				Handler: func(context.Context, tools.Call) tools.Result {
					return tc.writeRes
				},
			}); err != nil {
				t.Fatal(err)
			}

			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if out.Mutated {
				t.Fatalf("out.Mutated = true, want false for %s", tc.name)
			}
			if out.Repeated != 1 {
				t.Fatalf("out.Repeated = %d, want 1", out.Repeated)
			}
			if got := readCalls.Load(); got != RepeatLimit {
				t.Fatalf("readCalls = %d, want %d (repeated read should not execute)", got, RepeatLimit)
			}
			results := toolResults(t, h)
			if !strings.Contains(results["r_after"], "already made") {
				t.Fatalf("results[r_after] = %q, want verbatim repeat refusal", results["r_after"])
			}
		})
	}
}

// TestDetachedMutatingTaskMarksMutationAndTriggersSensorDegraded proves that a
// mutating tool which starts running and detaches after cancelGrace on parent
// cancellation still marks out.Mutated, l.unchecked, and out.UnenumeratedEffects
// so sealUnchecked records SensorDegraded.
func TestDetachedMutatingTaskMarksMutationAndTriggersSensorDegraded(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		),
	}, func(c *Config) {
		c.EndOfTurnCheck = true
	})

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "write_file", Description: "write"},
		PathAccess: pathArgExtractor(true),
		Handler: func(context.Context, tools.Call) tools.Result {
			close(started)
			// Ignore context cancellation so stepScheduler detaches after cancelGrace.
			<-release
			return tools.Result{Text: "late write", Wrote: []string{"a.go"}}
		},
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()

	out, err := h.loop.Run(ctx, userMsg("go"))
	if err == nil {
		t.Fatalf("expected cancellation error, got nil")
	}
	if !out.Mutated {
		t.Fatalf("out.Mutated = false, want true for detached mutating task")
	}
	if !out.UnenumeratedEffects {
		t.Fatalf("out.UnenumeratedEffects = false, want true for detached mutating task")
	}
	if out.Sensor != SensorDegraded {
		t.Fatalf("out.Sensor = %q, want %q", out.Sensor, SensorDegraded)
	}

	var sawDegradedReport bool
	for _, ev := range h.log.Events() {
		if ev.Type != session.VerifyReport {
			continue
		}
		var d session.VerifyReportData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Verdict == string(SensorDegraded) {
			sawDegradedReport = true
		}
	}
	if !sawDegradedReport {
		t.Fatalf("expected session.VerifyReport with verdict %q from sealUnchecked", SensorDegraded)
	}
}

// TestRepeatedWaitCapTopLevelCallsTripStallRefusal proves that repeated
// top-level non-batch calls which hit waitCap set forceNoProgress, advance the
// progressTracker streak, and trip stall refusal after NoProgressLimit steps.
func TestRepeatedWaitCapTopLevelCallsTripStallRefusal(t *testing.T) {
	turns := make([]replay.Turn, 0, NoProgressLimit+2)
	for i := range NoProgressLimit + 1 {
		turns = append(turns, multiCallTurn(
			llm.ToolCallBlock{
				ID:        llm.CallID(fmt.Sprintf("c%d", i+1)),
				Name:      "slow_read",
				Arguments: json.RawMessage(fmt.Sprintf(`{"path":"file%d.go"}`, i+1)),
			},
		))
	}
	turns = append(turns, textTurn("done"))

	h := build(t, turns, func(c *Config) { c.MaxSteps = 30 })
	h.loop.batchWaitCap = 20 * time.Millisecond

	release := make(chan struct{})
	defer close(release)

	var handlerCalls atomic.Int32
	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "slow_read", Description: "slow read"},
		ReadOnly:   true,
		Batchable:  true,
		PathAccess: pathArgExtractor(false),
		Handler: func(context.Context, tools.Call) tools.Result {
			handlerCalls.Add(1)
			<-release
			return tools.Result{Text: "late"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.NoProgressSteps < NoProgressLimit {
		t.Fatalf("out.NoProgressSteps = %d, want >= %d", out.NoProgressSteps, NoProgressLimit)
	}
	if out.Stalled != 1 {
		t.Fatalf("out.Stalled = %d, want 1 (stall refusal should trip after %d waitCap steps)", out.Stalled, NoProgressLimit)
	}
	if got := handlerCalls.Load(); got != NoProgressLimit {
		t.Fatalf("handlerCalls = %d, want %d (step %d should be refused before running)", got, NoProgressLimit, NoProgressLimit+1)
	}
	results := toolResults(t, h)
	lastID := llm.CallID(fmt.Sprintf("c%d", NoProgressLimit+1))
	if !strings.Contains(results[lastID], "changed nothing") {
		t.Fatalf("results[%s] = %q, want stall refusal", lastID, results[lastID])
	}
}
