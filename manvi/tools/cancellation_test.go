package tools

import (
	"context"
	"encoding/json"
	"testing"
)

func TestCancellationBeforeDispatchNeverDispatches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	r, _ := registryWith(t, func(context.Context, Call) Result { calls++; return Result{Text: "changed"} })
	result := r.Run(ctx, Call{Name: "probe"})
	if calls != 0 || !result.IsError || result.Blocked {
		t.Fatalf("calls=%d result=%+v", calls, result)
	}
}

func TestDispatchUsesOwnedCallArguments(t *testing.T) {
	raw := json.RawMessage(`{"x":1}`)
	var executed string
	r, _ := registryWith(t, func(_ context.Context, call Call) Result {
		// Mutating the caller's original slice must not affect call.Arguments.
		raw[5] = '9'
		executed = string(call.Arguments)
		return Result{Text: "ok"}
	})
	got := r.Run(context.Background(), Call{Name: "probe", Arguments: raw})
	if got.IsError || executed != `{"x":1}` {
		t.Fatalf("caller changed dispatched arguments: executed=%s", executed)
	}
}
