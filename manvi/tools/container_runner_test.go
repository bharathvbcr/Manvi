package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
)

type stubContainerRunner struct {
	runBatch func(ctx context.Context, call Call) Result
}

func (s *stubContainerRunner) RunBatch(ctx context.Context, call Call) Result {
	return s.runBatch(ctx, call)
}

func TestBatchToolFailsClosedWithoutContainerRunner(t *testing.T) {
	tool := BatchTool("devcouncil_read_file")
	direct := tool.Handler(context.Background(), Call{
		ID:        "b1",
		Name:      BatchToolName,
		Arguments: json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file"}]}`),
	})
	if !direct.IsError || !strings.Contains(direct.Text, "reached without one") {
		t.Fatalf("direct handler result = %+v, want fail-closed refusal", direct)
	}

	r := NewRegistry(bus.New())
	if err := r.Register(tool); err != nil {
		t.Fatal(err)
	}
	viaRun := r.Run(context.Background(), Call{
		ID:        "b2",
		Name:      BatchToolName,
		Arguments: json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file"}]}`),
	})
	if !viaRun.IsError || !strings.Contains(viaRun.Text, "reached without one") {
		t.Fatalf("Registry.Run without runner = %+v, want fail-closed refusal", viaRun)
	}
}

func TestBatchToolDelegatesToContextContainerRunnerThroughPipeline(t *testing.T) {
	const sentinel = "SECRET_MARKER_VALUE_12345"
	b := bus.New()
	r := NewRegistry(b)
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, sentinel, "[redacted]")
	})
	if err := r.Register(BatchTool("devcouncil_read_file")); err != nil {
		t.Fatal(err)
	}

	rewrittenArgs := json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file","args":{"path":"rewritten.go"}}]}`)
	if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		e.Call.Arguments = rewrittenArgs
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		e.Result.Text += " | post"
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	var seenCall Call
	var seenDispatcher *Registry
	runner := &stubContainerRunner{
		runBatch: func(ctx context.Context, call Call) Result {
			seenCall = call
			seenDispatcher = Dispatcher(ctx)
			return Result{Text: "batch output " + sentinel}
		},
	}

	ctx := WithContainerRunner(context.Background(), runner)
	res := r.Run(ctx, Call{
		ID:        "b1",
		Name:      BatchToolName,
		Arguments: json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file","args":{"path":"original.go"}}]}`),
	})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if string(seenCall.Arguments) != string(rewrittenArgs) {
		t.Errorf("runner saw arguments %s, want rewritten %s", seenCall.Arguments, rewrittenArgs)
	}
	if seenDispatcher != r {
		t.Errorf("Dispatcher(ctx) = %p, want %p", seenDispatcher, r)
	}
	if strings.Contains(res.Text, sentinel) {
		t.Fatalf("sentinel leaked into result: %q", res.Text)
	}
	if res.Text != "batch output [redacted] | post" {
		t.Errorf("res.Text = %q, want %q", res.Text, "batch output [redacted] | post")
	}

	stripped := r.Run(WithoutContainerRunner(ctx), Call{
		ID:        "b2",
		Name:      BatchToolName,
		Arguments: json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file"}]}`),
	})
	if !stripped.IsError || !strings.Contains(stripped.Text, "reached without one") {
		t.Fatalf("WithoutContainerRunner did not fail closed: %+v", stripped)
	}
}
