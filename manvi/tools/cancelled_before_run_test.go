package tools

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
)

// CancelledBeforeRun claims the handler was never invoked. A listener that
// dispatches, sees the call's context cancelled and dispatches again (a
// retry) gets the registry's cancel refusal from the second attempt, but the
// first attempt already ran the handler, so the result must not carry the
// claim. A listener that cancels before its only dispatch still gets it.
func TestCancelledBeforeRunIsNotClaimedAfterTheHandlerRan(t *testing.T) {
	t.Run("retry after the handler ran", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		r, b := registryWith(t, func(context.Context, Call) Result {
			calls.Add(1)
			cancel() // the turn is cancelled while the handler runs
			return Errorf("interrupted")
		})
		if _, err := bus.OnWaterfall(b, func(e Execute, next bus.Next[Execute]) Execute {
			e.Result = e.Dispatch()
			if e.Result.IsError && e.Ctx.Err() != nil {
				e.Result = e.Dispatch() // retry; the registry refuses it
			}
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}
		res := r.Run(ctx, Call{ID: "1", Name: "probe"})
		if got := calls.Load(); got != 1 {
			t.Fatalf("handler ran %d times, want 1", got)
		}
		if !res.IsError {
			t.Fatalf("result = %+v, want the registry's cancel refusal", res)
		}
		if res.CancelledBeforeRun {
			t.Fatalf("result claims the handler never ran, but it ran once: %+v", res)
		}
	})
	t.Run("cancelled before the only dispatch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		r, b := registryWith(t, func(context.Context, Call) Result { calls.Add(1); return Result{Text: "ran"} })
		if _, err := bus.OnWaterfall(b, func(e Execute, next bus.Next[Execute]) Execute {
			cancel()
			e.Result = e.Dispatch()
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}
		res := r.Run(ctx, Call{ID: "1", Name: "probe"})
		if calls.Load() != 0 || !res.CancelledBeforeRun {
			t.Fatalf("calls=%d result=%+v, want no call and CancelledBeforeRun", calls.Load(), res)
		}
	})
}
