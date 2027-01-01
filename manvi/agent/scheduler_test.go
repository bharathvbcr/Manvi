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

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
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
//
// The overlap is a meeting, not a coincidence of sleeps: which calls win the
// four slots first is the scheduler's choice, so four top-level calls can finish
// before any inner one starts. The top-level t1 and the inner b1 each hold their
// slot until the other is in flight; the rest finish on their own, so both get a
// slot unless one path waits for the other, which is what fails.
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
	// missed is set by a side that gave up waiting. The late side then finds the
	// other's token, so only neither side missing means they overlapped.
	var met, missed atomic.Bool
	// Buffered, so arriving never waits on the other side being there to see it.
	topHere, batchHere := make(chan struct{}, 1), make(chan struct{}, 1)
	const meetWithin = 20 * time.Second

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
			meet := func(arrived chan<- struct{}, other <-chan struct{}) {
				arrived <- struct{}{}
				select {
				case <-other:
					met.Store(true)
				case <-time.After(meetWithin):
					missed.Store(true)
				}
			}
			switch {
			case call.ID == "t1":
				meet(topHere, batchHere)
			case isBatchInner && strings.Contains(string(call.Arguments), `"b1"`):
				meet(batchHere, topHere)
			default:
				time.Sleep(30 * time.Millisecond)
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
	if !met.Load() || missed.Load() {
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

// TestSameSegmentPatchResetsRepeatLimitForFollowingRead proves that a read call
// already at RepeatLimit succeeds when preceded by a successful non-opaque
// patch in the same assistant response (both on the same path and on a disjoint
// path).
func TestSameSegmentPatchResetsRepeatLimitForFollowingRead(t *testing.T) {
	cases := []struct {
		name      string
		patchPath string
	}{
		{name: "same_path", patchPath: "a.go"},
		{name: "disjoint_path", patchPath: "b.go"},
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
					llm.ToolCallBlock{
						ID:        "p1",
						Name:      "patch_file",
						Arguments: json.RawMessage(fmt.Sprintf(`{"path":%q}`, tc.patchPath)),
					},
					llm.ToolCallBlock{
						ID:        "r_after",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"a.go"}`),
					},
				),
				textTurn("done"),
			)

			h := build(t, turns, nil)

			var readCalls atomic.Int32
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
					n := readCalls.Add(1)
					if call.ID == "r_after" {
						record("read_after:start")
					}
					return tools.Result{Text: fmt.Sprintf("read-%d", n)}
				},
			}); err != nil {
				t.Fatal(err)
			}
			if err := h.tools.Register(tools.Tool{
				Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
				PathAccess: pathArgExtractor(true),
				Handler: func(context.Context, tools.Call) tools.Result {
					record("patch:start")
					time.Sleep(15 * time.Millisecond)
					record("patch:end")
					return tools.Result{Text: "patched", Wrote: []string{tc.patchPath}}
				},
			}); err != nil {
				t.Fatal(err)
			}

			out, err := h.loop.Run(context.Background(), userMsg("edit and re-read"))
			if err != nil {
				t.Fatal(err)
			}
			if out.Repeated != 0 {
				t.Fatalf("Repeated = %d, want 0", out.Repeated)
			}
			if got := readCalls.Load(); got != RepeatLimit+1 {
				t.Fatalf("read_file ran %d times, want %d", got, RepeatLimit+1)
			}
			results := toolResults(t, h)
			if results["r_after"] != fmt.Sprintf("read-%d", RepeatLimit+1) {
				t.Fatalf("r_after = %q, want fresh read after patch", results["r_after"])
			}
			wantEvents := []string{"patch:start", "patch:end", "read_after:start"}
			if strings.Join(events, ",") != strings.Join(wantEvents, ",") {
				t.Fatalf("events = %v, want %v", events, wantEvents)
			}
		})
	}
}

// TestPostEditBatchInnerReadAtRepeatLimitSplitsSegmentAndRuns proves that when
// a read call has already reached RepeatLimit, a subsequent segment containing
// a successful non-opaque write followed by a devcouncil_batch carrying that
// same read splits into a new wave so the write resets the repeat ledger before
// the batch inner read is admitted.
func TestPostEditBatchInnerReadAtRepeatLimitSplitsSegmentAndRuns(t *testing.T) {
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
}

// TestFailedOrBlockedSameSegmentPatchDoesNotResetRepeatLimit proves that a read
// call at RepeatLimit is still refused when the preceding patch in the same
// response fails or is blocked by policy.
func TestFailedOrBlockedSameSegmentPatchDoesNotResetRepeatLimit(t *testing.T) {
	cases := []struct {
		name        string
		patchResult tools.Result
	}{
		{
			name:        "failed_patch",
			patchResult: tools.Errorf("patch target not found"),
		},
		{
			name: "policy_blocked_patch",
			patchResult: tools.Result{
				Text:     "blocked by policy",
				IsError:  true,
				Blocked:  true,
				Rule:     "file.secret",
				Severity: "hard",
			},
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
					llm.ToolCallBlock{
						ID:        "p1",
						Name:      "patch_file",
						Arguments: json.RawMessage(`{"path":"a.go"}`),
					},
					llm.ToolCallBlock{
						ID:        "r_after",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"a.go"}`),
					},
				),
				textTurn("done"),
			)

			h := build(t, turns, nil)

			var readCalls atomic.Int32
			if err := h.tools.Register(tools.Tool{
				Schema:     llm.ToolSchema{Name: "read_file", Description: "read"},
				ReadOnly:   true,
				Batchable:  true,
				PathAccess: pathArgExtractor(false),
				Handler: func(context.Context, tools.Call) tools.Result {
					n := readCalls.Add(1)
					return tools.Result{Text: fmt.Sprintf("read-%d", n)}
				},
			}); err != nil {
				t.Fatal(err)
			}
			patchRes := tc.patchResult
			if err := h.tools.Register(tools.Tool{
				Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
				PathAccess: pathArgExtractor(true),
				Handler: func(context.Context, tools.Call) tools.Result {
					return patchRes
				},
			}); err != nil {
				t.Fatal(err)
			}

			out, err := h.loop.Run(context.Background(), userMsg("edit and re-read"))
			if err != nil {
				t.Fatal(err)
			}
			if out.Mutated {
				t.Fatalf("out.Mutated = true, want false for %s", tc.name)
			}
			if out.Repeated != 1 {
				t.Fatalf("Repeated = %d, want 1", out.Repeated)
			}
			if got := readCalls.Load(); got != RepeatLimit {
				t.Fatalf("read_file ran %d times, want %d (4th read must be refused)", got, RepeatLimit)
			}
			results := toolResults(t, h)
			if !strings.Contains(results["r_after"], "already made") {
				t.Fatalf("r_after = %q, want repeat refusal", results["r_after"])
			}
		})
	}
}

// TestDisjointMutatingCallsOverlapInFlight proves that two disjoint non-opaque
// mutating calls in the same assistant response stay in one wave and overlap
// concurrently in flight while committing in original call order.
func TestDisjointMutatingCallsOverlapInFlight(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "w1", Name: "patch_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			llm.ToolCallBlock{ID: "w2", Name: "patch_file", Arguments: json.RawMessage(`{"path":"b.go"}`)},
		),
		textTurn("done"),
	}, nil)

	var started sync.WaitGroup
	started.Add(2)
	bothInFlight := make(chan struct{})
	go func() {
		started.Wait()
		close(bothInFlight)
	}()

	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "patch_file", Description: "patch"},
		PathAccess: pathArgExtractor(true),
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var args struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(call.Arguments, &args)
			started.Done()
			select {
			case <-bothInFlight:
				return tools.Result{Text: "patched:" + args.Path, Wrote: []string{args.Path}}
			case <-time.After(2 * time.Second):
				return tools.Errorf("disjoint mutating call did not overlap in flight")
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("patch both"))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Mutated {
		t.Fatal("Mutated = false, want true")
	}
	results := toolResults(t, h)
	for _, id := range []llm.CallID{"w1", "w2"} {
		if strings.Contains(results[id], "did not overlap") {
			t.Fatalf("call %s did not overlap: %s", id, results[id])
		}
	}
	order := recordedResultOrder(t, h.log)
	wantOrder := []llm.CallID{"w1", "w2"}
	if len(order) != len(wantOrder) || order[0] != wantOrder[0] || order[1] != wantOrder[1] {
		t.Fatalf("result order = %v, want %v", order, wantOrder)
	}
}

// TestRepeatedBatchWaitCapTimeoutsTripNoProgressLimit proves that repeated
// errBatchWaitCap timeouts in a non-opaque segment with a live parent context
// increment Outcome.NoProgressSteps and trigger stall refusal at
// NoProgressLimit, while a step where another call made progress is not charged
// as no-progress.
func TestRepeatedBatchWaitCapTimeoutsTripNoProgressLimit(t *testing.T) {
	t.Run("trips_stall_refusal", func(t *testing.T) {
		turns := make([]replay.Turn, 0, NoProgressLimit+2)
		for i := range NoProgressLimit + 1 {
			turns = append(turns, multiCallTurn(
				llm.ToolCallBlock{
					ID:        llm.CallID(fmt.Sprintf("c%d", i+1)),
					Name:      "slow_read",
					Arguments: json.RawMessage(fmt.Sprintf(`{"path":"f%d.go"}`, i+1)),
				},
			))
		}
		turns = append(turns, textTurn("done"))

		h := build(t, turns, func(c *Config) { c.MaxSteps = 20 })
		h.loop.batchWaitCap = 25 * time.Millisecond

		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		var invocations atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "slow_read", Description: "slow read"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				invocations.Add(1)
				<-release
				return tools.Result{Text: "late"}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("read repeatedly"))
		if err != nil {
			t.Fatal(err)
		}
		if out.NoProgressSteps != NoProgressLimit {
			t.Fatalf("NoProgressSteps = %d, want %d", out.NoProgressSteps, NoProgressLimit)
		}
		if out.Stalled != 1 {
			t.Fatalf("Stalled = %d, want 1", out.Stalled)
		}
		if got := invocations.Load(); got != NoProgressLimit {
			t.Fatalf("slow_read invoked %d times, want %d (call after NoProgressLimit must be refused)", got, NoProgressLimit)
		}
		results := toolResults(t, h)
		lastID := llm.CallID(fmt.Sprintf("c%d", NoProgressLimit+1))
		if !strings.Contains(results[lastID], "changed nothing") {
			t.Fatalf("call %s = %q, want stall refusal", lastID, results[lastID])
		}
	})

	t.Run("sibling_progress_clears_force_no_progress", func(t *testing.T) {
		h := build(t, []replay.Turn{
			multiCallTurn(
				llm.ToolCallBlock{ID: "q1", Name: "quick_read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				llm.ToolCallBlock{ID: "s1", Name: "slow_read", Arguments: json.RawMessage(`{"path":"b.go"}`)},
			),
			textTurn("done"),
		}, nil)
		h.loop.batchWaitCap = 25 * time.Millisecond

		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "quick_read", Description: "quick read"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: "quick-ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema:     llm.ToolSchema{Name: "slow_read", Description: "slow read"},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				<-release
				return tools.Result{Text: "late"}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("read both"))
		if err != nil {
			t.Fatal(err)
		}
		if out.NoProgressSteps != 0 {
			t.Fatalf("NoProgressSteps = %d, want 0 when sibling call made progress", out.NoProgressSteps)
		}
	})
}

// TestAbandonedMutatingTaskMarksMutatedAndUnenumeratedEffects proves that
// abandoning a mutating task after cancelGrace marks Outcome.Mutated and
// Outcome.UnenumeratedEffects and propagates both to TurnStopping verification.
func TestAbandonedMutatingTaskMarksMutatedAndUnenumeratedEffects(t *testing.T) {
	h := build(t, []replay.Turn{
		multiCallTurn(
			llm.ToolCallBlock{ID: "w1", Name: "slow_write", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		),
		textTurn("done"),
	}, nil)
	h.loop.batchWaitCap = 25 * time.Millisecond

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	if err := h.tools.Register(tools.Tool{
		Schema:     llm.ToolSchema{Name: "slow_write", Description: "slow write"},
		PathAccess: pathArgExtractor(true),
		Handler: func(context.Context, tools.Call) tools.Result {
			<-release
			return tools.Result{Text: "wrote late", Wrote: []string{"a.go"}}
		},
	}); err != nil {
		t.Fatal(err)
	}

	var stopping *TurnStopping
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		stopping = e
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("write a.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Mutated {
		t.Fatal("Outcome.Mutated = false, want true for abandoned mutating task")
	}
	if !out.UnenumeratedEffects {
		t.Fatal("Outcome.UnenumeratedEffects = false, want true for abandoned mutating task")
	}
	if stopping == nil {
		t.Fatal("TurnStopping never fired")
	}
	if !stopping.Mutated || !stopping.UnenumeratedEffects {
		t.Fatalf("TurnStopping Mutated=%v UnenumeratedEffects=%v, want true/true",
			stopping.Mutated, stopping.UnenumeratedEffects)
	}
	results := toolResults(t, h)
	if !strings.Contains(results["w1"], "abandoned while running: "+errBatchWaitCap.Error()) {
		t.Fatalf("w1 result = %q, want abandoned error", results["w1"])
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
