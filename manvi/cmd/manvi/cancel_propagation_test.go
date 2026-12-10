package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestCheckoutForPreservesContextErrors(t *testing.T) {
	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_checkout_task"},
		Handler: func(context.Context, tools.Call) tools.Result {
			t.Error("handler dispatched despite cancelled context")
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := checkoutFor(ctx, pipeline, "TASK-1")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("checkoutFor err = %v, want context.Canceled", err)
		}
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		err := checkoutFor(ctx, pipeline, "TASK-1")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("checkoutFor err = %v, want context.DeadlineExceeded", err)
		}
	})
}
