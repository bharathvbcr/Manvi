package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
)

func TestCancellationBeforeAndAfterApprovalNeverDispatches(t *testing.T) {
	for _, stage := range []string{"entry", "approval", "dispatch"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			r, b := registryWith(t, func(context.Context, Call) Result { calls++; return Result{Text: "changed"} })
			switch stage {
			case "entry":
				cancel()
			case "approval":
				_, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute { cancel(); return next(e) })
				if err != nil {
					t.Fatal(err)
				}
			case "dispatch":
				_, err := bus.OnWaterfall(b, func(e Execute, next bus.Next[Execute]) Execute { cancel(); e.Result = e.Dispatch(); return next(e) })
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := r.Run(ctx, Call{Name: "probe"})
			if calls != 0 || !errors.Is(err, context.Canceled) || result.Blocked {
				t.Fatalf("calls=%d err=%v result=%+v", calls, err, result)
			}
		})
	}
}

func TestCancellationDuringExecutionReturnsScrubbedPartialResultAndError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r := scrubbingRegistry(t)
	if err := r.Register(Tool{
		Schema: leakySchema("writes and cancels"),
		Handler: func(context.Context, Call) Result {
			cancel()
			return Result{
				Text:  "partial output with " + fakeKey,
				Wrote: []string{"a.go"},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := r.Run(ctx, Call{ID: "1", Name: "leaky", Arguments: []byte(`{}`)})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !slices.Equal(got.Wrote, []string{"a.go"}) {
		t.Fatalf("Wrote = %v, want [a.go]", got.Wrote)
	}
	if strings.Contains(got.Text, fakeKey) {
		t.Fatalf("credential survived into cancelled partial result: %q", got.Text)
	}
	if !strings.Contains(got.Text, "[redacted]") {
		t.Fatalf("expected redaction marker in partial result: %q", got.Text)
	}
}

func TestApprovalUsesOwnedCallArguments(t *testing.T) {
	raw := json.RawMessage(`{"x":1}`)
	var executed string
	r, b := registryWith(t, func(_ context.Context, call Call) Result {
		executed = string(call.Arguments)
		return Result{Text: "ok"}
	})
	_, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute { raw[5] = '9'; return next(e) })
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Run(context.Background(), Call{Name: "probe", Arguments: raw})
	if err != nil || got.IsError || executed != `{"x":1}` {
		t.Fatalf("caller changed approved arguments: err=%v executed=%s", err, executed)
	}
}
