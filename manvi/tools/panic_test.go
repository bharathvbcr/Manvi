package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A panicking tool body must not report success, and must not take the process
// with it.
func TestAPanickingToolBodyIsAnErrorNotACrash(t *testing.T) {
	r := NewRegistry(bus.New())
	if err := r.Register(Tool{
		Schema:  llm.ToolSchema{Name: "boom", Description: "d"},
		Handler: func(context.Context, Call) Result { panic("handler exploded") },
	}); err != nil {
		t.Fatal(err)
	}

	result := r.Run(context.Background(), Call{ID: "1", Name: "boom"})
	if !result.IsError {
		t.Fatalf("a panicking tool body reported success: %+v", result)
	}
	if !result.Qualified() {
		t.Error("a panicking body produced an unqualified result")
	}
	if result.PipelinePanic != "execute" {
		t.Errorf("PipelinePanic = %q, want %q", result.PipelinePanic, "execute")
	}

	// And the registry still works afterwards.
	if err := r.Register(Tool{
		Schema:  llm.ToolSchema{Name: "fine", Description: "d"},
		Handler: func(context.Context, Call) Result { return Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	if out := r.Run(context.Background(), Call{ID: "2", Name: "fine"}); out.IsError {
		t.Fatalf("the registry stopped working after a panic: %+v", out)
	}
}

// A panicking scrubber must not hand back the raw result.
func TestAPanickingScrubberDoesNotLeakTheRawResult(t *testing.T) {
	r := NewRegistry(bus.New())
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "read_secret", Description: "d"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: "AKIA_SUPER_SECRET_TOKEN"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	r.SetScrubber(func(string) string {
		panic("the scrubber blew up")
	})

	result := r.Run(context.Background(), Call{ID: "1", Name: "read_secret"})
	if strings.Contains(result.Text, "AKIA_SUPER_SECRET_TOKEN") {
		t.Fatal("unredacted output was returned after the scrubber panicked")
	}
	if !result.IsError {
		t.Fatalf("a panicking scrubber produced a success: %+v", result)
	}
	if !result.Qualified() {
		t.Error("the result is not qualified, so nothing records that scrubbing did not run")
	}
	if result.PipelinePanic == "" {
		t.Error("PipelinePanic was empty after scrubber panic")
	}
}
