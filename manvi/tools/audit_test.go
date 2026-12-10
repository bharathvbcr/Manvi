package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestPolicyAuditRecordsAndSanitizes(t *testing.T) {
	b := bus.New()
	r := NewRegistry(b)
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "SECRET_TOKEN", "[REDACTED]")
	})
	if err := r.Register(Tool{
		Schema:     llm.ToolSchema{Name: "mcp_survey"},
		ThirdParty: true,
		Handler: func(ctx context.Context, call Call) Result {
			RecordPolicyDenial(ctx, "command.denied", "soft", "blocked SECRET_TOKEN")
			RecordPolicyDenial(ctx, "", "soft", "ignored because empty rule")
			return Result{Text: "survey ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	audit := NewPolicyAudit("call-42", "mcp_survey")
	ctx := WithPolicyAudit(context.Background(), audit)
	res := r.Run(ctx, Call{ID: "call-42", Name: "mcp_survey"})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	denials := audit.Denials()
	if len(denials) != 1 {
		t.Fatalf("got %d denials, want 1: %+v", len(denials), denials)
	}
	d := denials[0]
	if d.ToolCallID != "call-42" || d.Tool != "mcp_survey" || d.Rule != "command.denied" || d.Severity != "soft" {
		t.Fatalf("unexpected denial metadata: %+v", d)
	}
	if strings.Contains(d.Reason, "SECRET_TOKEN") || !strings.Contains(d.Reason, "[REDACTED]") {
		t.Fatalf("denial reason was not scrubbed: %q", d.Reason)
	}
}

func TestPreExecuteContextPropagatesToHandler(t *testing.T) {
	type ctxKey struct{}
	b := bus.New()
	r := NewRegistry(b)
	if _, err := r.OnPreExecute(func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		e.Ctx = context.WithValue(e.Ctx, ctxKey{}, "cached-task")
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "mutate"},
		Handler: func(ctx context.Context, call Call) Result {
			got, _ = ctx.Value(ctxKey{}).(string)
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res := r.Run(context.Background(), Call{ID: "c1", Name: "mutate"})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if got != "cached-task" {
		t.Fatalf("handler saw %q, want %q", got, "cached-task")
	}
}

func TestOnPreExecuteOnceDeduplicatesAcrossCloneEmptyAndSubset(t *testing.T) {
	b := bus.New()
	parent := NewRegistry(b)
	var runs int
	listener := func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		runs++
		return next(e)
	}
	if err := parent.OnPreExecuteOnce("policy.once", listener); err != nil {
		t.Fatal(err)
	}

	cloned := parent.CloneEmpty()
	if err := cloned.OnPreExecuteOnce("policy.once", listener); err != nil {
		t.Fatal(err)
	}
	if err := cloned.Register(Tool{
		Schema: llm.ToolSchema{Name: "echo"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	sub := cloned.Subset(func(Tool) bool { return true })
	if res := sub.Run(context.Background(), Call{ID: "c1", Name: "echo"}); res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if runs != 1 {
		t.Fatalf("PreExecute listener ran %d times, want 1", runs)
	}
}
