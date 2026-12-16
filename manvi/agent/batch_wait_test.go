package agent

import (
	"context"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

var emptyObjectSchema = []byte(`{"type":"object","properties":{}}`)

// batchWaitHarness registers "stuck" (returns only when its context ends),
// "hung" (ignores its context until release is closed) and "quick", offers
// them, and counts the handlers still running.
type batchWaitHarness struct {
	h       *harness
	active  atomic.Int32
	entered chan string
	release chan struct{}
}

func newBatchWaitHarness(t *testing.T) *batchWaitHarness {
	t.Helper()
	w := &batchWaitHarness{
		h:       build(t, []replay.Turn{textTurn("done")}, nil),
		entered: make(chan string, 8),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(w.release) })
	register := func(name string, handler tools.Handler) {
		t.Helper()
		if err := w.h.tools.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: name, Description: name, InputSchema: emptyObjectSchema},
			ReadOnly: true, Batchable: true,
			Handler: handler,
		}); err != nil {
			t.Fatal(err)
		}
	}
	register("stuck", func(ctx context.Context, _ tools.Call) tools.Result {
		w.active.Add(1)
		defer w.active.Add(-1)
		w.entered <- "stuck"
		<-ctx.Done()
		return tools.Errorf("stopped: %v", context.Cause(ctx))
	})
	register("hung", func(context.Context, tools.Call) tools.Result {
		w.active.Add(1)
		defer w.active.Add(-1)
		w.entered <- "hung"
		<-w.release
		return tools.Result{Text: "late"}
	})
	register("quick", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "quick ok"}
	})
	w.h.loop.offered = map[string]struct{}{"stuck": {}, "hung": {}, "quick": {}}
	w.h.loop.candidates = w.h.loop.offered
	return w
}

// run calls runBatch on its own goroutine and fails the test, rather than
// hanging it, when runBatch does not come back within limit.
func (w *batchWaitHarness) run(t *testing.T, ctx context.Context, calls string, limit time.Duration) (tools.Result, time.Duration) {
	t.Helper()
	type answer struct {
		res tools.Result
		err error
	}
	done := make(chan answer, 1)
	start := time.Now()
	go func() {
		res, _, err := w.h.loop.runBatch(ctx, &Outcome{}, &stepTally{}, tools.Call{
			ID: "b1", Name: tools.BatchToolName, Arguments: []byte(`{"calls":` + calls + `}`),
		})
		done <- answer{res, err}
	}()
	select {
	case a := <-done:
		if a.err != nil {
			t.Fatalf("runBatch err = %v", a.err)
		}
		return a.res, time.Since(start)
	case <-time.After(limit):
		t.Fatalf("runBatch did not return within %s", limit)
		return tools.Result{}, 0
	}
}

func (w *batchWaitHarness) waitIdle(t *testing.T, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for w.active.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("%d handler(s) still running after runBatch returned, want %d", w.active.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRunBatchWaitIsCappedAndReleasesHandlers: with the turn still live, a
// batch whose handler never finishes on its own must end at the wait cap, hand
// that handler a cancelled context so it stops, and keep its siblings' answers.
// A handler that ignores its context is reported as abandoned, not as not run.
func TestRunBatchWaitIsCappedAndReleasesHandlers(t *testing.T) {
	w := newBatchWaitHarness(t)
	w.h.loop.batchWaitCap = 100 * time.Millisecond

	res, elapsed := w.run(t, context.Background(), `[{"tool":"stuck"},{"tool":"hung"},{"tool":"quick"}]`, 5*time.Second)
	if elapsed > 2*time.Second {
		t.Fatalf("capped batch took %s, want about the 100ms cap", elapsed)
	}
	for _, want := range []string{
		"stopped: " + errBatchWaitCap.Error(),
		"abandoned while running: " + errBatchWaitCap.Error(),
		"quick ok",
	} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("batch result missing %q:\n%s", want, res.Text)
		}
	}
	if res.IsError {
		t.Fatalf("batch with a successful sibling reported IsError:\n%s", res.Text)
	}
	// "stuck" honours its context, so it is gone; only "hung" remains.
	w.waitIdle(t, 1)
}

// TestRunBatchTurnCancelMidBatchReturnsPromptlyWithoutLeak: cancelling the
// turn while inner calls are running ends the batch at once, and every handler
// that honours its context, and every goroutine runBatch started, is gone.
func TestRunBatchTurnCancelMidBatchReturnsPromptlyWithoutLeak(t *testing.T) {
	w := newBatchWaitHarness(t)
	baseline := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-w.entered
		<-w.entered
		cancel()
	}()
	res, elapsed := w.run(t, ctx, `[{"tool":"stuck"},{"tool":"stuck"},{"tool":"quick"}]`, 5*time.Second)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("cancelled batch took %s, want well under 500ms", elapsed)
	}
	if strings.Count(res.Text, "stopped: "+context.Canceled.Error()) != 2 {
		t.Fatalf("want both stuck calls stopped by the turn's cancel:\n%s", res.Text)
	}
	w.waitIdle(t, 0)

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d after the batch, baseline %d: runBatch leaked", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
