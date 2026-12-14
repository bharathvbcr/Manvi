package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// A batch slot whose handler ran is counted even when a retrying Execute
// listener ends the call on the registry's cancel refusal: the handler ran on
// the first attempt, so the slot is not "not run".
func TestBatchCountsASlotWhoseHandlerRanBeforeARetryWasCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"retrier"}]}`),
		textTurn("never reached"),
	}, nil)
	withBatch(t, h)

	var ran atomic.Int32
	registerBatchable(t, h, "retrier", func(context.Context, tools.Call) tools.Result {
		ran.Add(1)
		cancel()
		return tools.Errorf("interrupted")
	})
	if _, err := bus.OnWaterfall(h.bus, func(e tools.Execute, next bus.Next[tools.Execute]) tools.Execute {
		e.Result = e.Dispatch()
		if e.Call.Name == "retrier" && e.Result.IsError && e.Ctx.Err() != nil {
			e.Result = e.Dispatch()
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if ran.Load() != 1 {
		t.Fatalf("retrier handler ran %d times, want 1", ran.Load())
	}
	if out.ToolCalls != 2 {
		t.Fatalf("out.ToolCalls = %d, want 2 (the batch and the slot whose handler ran)", out.ToolCalls)
	}
	requireBalanced(t, h.log)
}
