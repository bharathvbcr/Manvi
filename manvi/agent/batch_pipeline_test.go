package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBatchPreExecuteCanRewriteOuterArguments(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"echo","args":{"msg":"before"}}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)

	var seen string
	registerBatchable(t, h, "echo", func(_ context.Context, call tools.Call) tools.Result {
		seen = string(call.Arguments)
		return tools.Result{Text: "got:" + seen}
	})

	if _, err := bus.OnWaterfall(h.bus, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
		if e.Call.Name == tools.BatchToolName {
			e.Call.Arguments = json.RawMessage(`{"calls":[{"tool":"echo","args":{"msg":"after"}}]}`)
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if seen != `{"msg":"after"}` {
		t.Fatalf("inner tool received %q, want rewritten args %q", seen, `{"msg":"after"}`)
	}
	if got := toolResults(t, h)["b1"]; !strings.Contains(got, `got:{"msg":"after"}`) {
		t.Fatalf("batch result = %q, want rewritten output", got)
	}
}

func TestBatchPreExecuteDenialBlocksContainerAndLogsPolicyDenied(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"look"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)

	var innerRan atomic.Int32
	registerBatchable(t, h, "look", func(context.Context, tools.Call) tools.Result {
		innerRan.Add(1)
		return tools.Result{Text: "ok"}
	})

	if _, err := bus.OnWaterfall(h.bus, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
		if e.Call.Name == tools.BatchToolName {
			denied := tools.Result{
				IsError:  true,
				Rule:     "batch-policy",
				Severity: "hard",
				Text:     "batch denied by policy",
			}
			e.Decided = &denied
			return e
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if innerRan.Load() != 0 {
		t.Fatalf("inner tool ran %d times despite outer PreExecute denial", innerRan.Load())
	}
	if out.Denied != 1 {
		t.Fatalf("out.Denied = %d, want 1", out.Denied)
	}
	var denials []session.DenialData
	for _, ev := range h.log.Events() {
		if ev.Type == session.PolicyDenied {
			var d session.DenialData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			denials = append(denials, d)
		}
	}
	if len(denials) != 1 || denials[0].Tool != tools.BatchToolName || denials[0].Rule != "batch-policy" {
		t.Fatalf("PolicyDenied events = %+v, want 1 denial for %s rule batch-policy", denials, tools.BatchToolName)
	}
	res := toolResultBlock(t, h, "b1")
	if !res.IsError {
		t.Fatalf("expected IsError=true on denied batch ToolResult")
	}
}

func TestBatchPostExecuteAndScrubberTransformAssembledOutput(t *testing.T) {
	const watchedValue = "watched-credential-marker-batch-001"
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"look"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	h.tools.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, watchedValue, "[redacted]")
	})

	registerBatchable(t, h, "look", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "plain-ok"}
	})

	if _, err := bus.OnWaterfall(h.bus, func(e tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
		if e.Call.Name == tools.BatchToolName {
			e.Result.Text += "\n[post-batch:" + watchedValue + "]"
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	got := toolResults(t, h)["b1"]
	if strings.Contains(got, watchedValue) {
		t.Fatalf("watched value survived into session.ToolResult: %q", got)
	}
	if !strings.Contains(got, "[post-batch:[redacted]]") {
		t.Fatalf("batch result = %q, want PostExecute tag with scrubbed value", got)
	}
}

func TestBatchPreCancelledContextSkipsRunBatchAndInnerRepeats(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("done")}, nil)
	withBatch(t, h)
	var innerRan atomic.Int32
	registerBatchable(t, h, "look", func(context.Context, tools.Call) tools.Result {
		innerRan.Add(1)
		return tools.Result{Text: "ok"}
	})
	h.loop.offered = map[string]struct{}{
		tools.BatchToolName: {},
		"look":              {},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var out Outcome
	var tally stepTally
	res, err := h.loop.runCall(ctx, &out, &tally, llm.ToolCallBlock{
		ID:        "b1",
		Name:      tools.BatchToolName,
		Arguments: []byte(`{"calls":[{"tool":"look","args":{"k":1}}]}`),
	})
	if err != nil {
		t.Fatalf("runCall err = %v, want nil", err)
	}

	if !res.IsError || !strings.Contains(res.Text, "tool cancelled before admission") {
		t.Fatalf("res = %+v, want 'tool cancelled before admission'", res)
	}
	if innerRan.Load() != 0 {
		t.Fatalf("inner tool ran %d times on pre-cancelled context", innerRan.Load())
	}
	// Verify inner repeat ledger was not mutated by admitBatchItem/admitInner.
	if got := h.loop.repeats.seen("look", []byte(`{"k":1}`)); got != 1 {
		t.Fatalf("inner repeat count = %d, want 1 (unmutated by cancelled batch)", got)
	}
}

func TestBatchOuterPipelinePanicRecovery(t *testing.T) {
	const watchedValue = "watched-credential-marker-batch-panic-001"

	for _, stage := range []string{"pre-execute", "post-execute"} {
		t.Run(stage, func(t *testing.T) {
			h := build(t, []replay.Turn{
				toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"look"}]}`),
				textTurn("done"),
			}, nil)
			withBatch(t, h)
			h.tools.SetScrubber(func(s string) string {
				return strings.ReplaceAll(s, watchedValue, "[redacted]")
			})

			var innerRan atomic.Int32
			registerBatchable(t, h, "look", func(context.Context, tools.Call) tools.Result {
				innerRan.Add(1)
				return tools.Result{Text: "ok"}
			})

			switch stage {
			case "pre-execute":
				if _, err := bus.OnWaterfall(h.bus, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
					if e.Call.Name == tools.BatchToolName {
						panic("batch pre boom " + watchedValue)
					}
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			case "post-execute":
				if _, err := bus.OnWaterfall(h.bus, func(e tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
					if e.Call.Name == tools.BatchToolName {
						panic("batch post boom " + watchedValue)
					}
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			}

			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if stage == "pre-execute" && innerRan.Load() != 0 {
				t.Fatalf("inner tool ran %d times after outer PreExecute panic", innerRan.Load())
			}
			if out.Panicked != 1 {
				t.Fatalf("out.Panicked = %d, want 1", out.Panicked)
			}
			got := toolResults(t, h)["b1"]
			if strings.Contains(got, watchedValue) {
				t.Fatalf("watched value leaked in panic result: %q", got)
			}
			if !strings.Contains(got, stage) {
				t.Fatalf("panic result %q does not mention stage %q", got, stage)
			}
			var qualified int
			for _, ev := range h.log.Events() {
				if ev.Type == session.PolicyQualified {
					qualified++
				}
			}
			if qualified == 0 {
				t.Fatalf("expected session.PolicyQualified event for panicked batch stage")
			}
		})
	}
}
