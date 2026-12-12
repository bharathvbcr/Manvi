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

func TestBatchOuterPreExecuteCanInspectRewriteAndDeny(t *testing.T) {
	t.Run("rewrite outer arguments", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe","args":{"n":"original"}}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)

		var sawOuterPre atomic.Int32
		if _, err := bus.OnWaterfall(h.bus, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
			if e.Call.Name == tools.BatchToolName {
				sawOuterPre.Add(1)
				e.Call.Arguments = json.RawMessage(`{"calls":[{"tool":"probe","args":{"n":"rewritten"}}]}`)
			}
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}

		var gotArgs string
		registerBatchable(t, h, "probe", func(_ context.Context, call tools.Call) tools.Result {
			gotArgs = string(call.Arguments)
			return tools.Result{Text: "ok:" + gotArgs}
		})

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if sawOuterPre.Load() != 1 {
			t.Fatalf("outer PreExecute count = %d, want 1", sawOuterPre.Load())
		}
		if !strings.Contains(gotArgs, "rewritten") {
			t.Fatalf("inner tool saw %q, want rewritten arguments", gotArgs)
		}
		if out.ToolCalls != 2 {
			t.Errorf("out.ToolCalls = %d, want 2 (1 outer batch + 1 inner probe)", out.ToolCalls)
		}
	})

	t.Run("deny outer batch call", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe"}]}`),
			textTurn("done"),
		}, nil)
		withBatch(t, h)

		if _, err := bus.OnWaterfall(h.bus, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
			if e.Call.Name == tools.BatchToolName {
				denied := tools.Result{
					IsError: true,
					Rule:    "deny-batch-policy",
					Text:    "batch calls are disallowed by policy",
				}
				e.Decided = &denied
				return e
			}
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}

		var innerRan atomic.Int32
		registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
			innerRan.Add(1)
			return tools.Result{Text: "should not run"}
		})

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if innerRan.Load() != 0 {
			t.Fatalf("inner tool ran %d times after outer batch was denied", innerRan.Load())
		}
		if out.Denied != 1 {
			t.Errorf("out.Denied = %d, want 1", out.Denied)
		}
		if out.ToolCalls != 1 {
			t.Errorf("out.ToolCalls = %d, want 1", out.ToolCalls)
		}
		deniedEvents := 0
		for _, ev := range h.log.Events() {
			if ev.Type == session.PolicyDenied {
				var d session.DenialData
				if err := json.Unmarshal(ev.Data, &d); err != nil {
					t.Fatal(err)
				}
				if d.Tool == tools.BatchToolName && d.Rule == "deny-batch-policy" {
					deniedEvents++
				}
			}
		}
		if deniedEvents != 1 {
			t.Errorf("session.PolicyDenied events for %s = %d, want 1", tools.BatchToolName, deniedEvents)
		}
	})
}

func TestBatchOuterPostExecuteAndScrubberTransformResult(t *testing.T) {
	const leaked = "BATCH_SECRET_TOKEN_987654321"
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)
	h.tools.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, leaked, "[scrubbed]")
	})

	if _, err := bus.OnWaterfall(h.bus, func(e tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
		if e.Call.Name == tools.BatchToolName {
			// Inject a token in PostExecute to verify outer SetScrubber runs after PostExecute.
			e.Result.Text += "\npost-execute-note: " + leaked
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "inner-value"}
	})

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	got := toolResults(t, h)["b1"]
	if strings.Contains(got, leaked) {
		t.Fatalf("leaked token survived outer batch scrubber: %q", got)
	}
	if !strings.Contains(got, "post-execute-note: [scrubbed]") {
		t.Errorf("expected outer PostExecute + SetScrubber transformation, got: %q", got)
	}
}

func TestBatchPreCancelledContextReturnsRegistryAdmissionErrorWithoutMutatingRepeats(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("done")}, nil)
	withBatch(t, h)
	var innerRan atomic.Int32
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		innerRan.Add(1)
		return tools.Result{Text: "ok"}
	})
	h.loop.offered = schemaNames(h.loop.schemas())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var out Outcome
	var tally stepTally
	call := llm.ToolCallBlock{
		ID:        "b1",
		Name:      tools.BatchToolName,
		Arguments: json.RawMessage(`{"calls":[{"tool":"probe"}]}`),
	}
	res := h.loop.runCall(ctx, &out, &tally, call)
	if !res.IsError || !strings.Contains(res.Text, "tool cancelled before admission") {
		t.Fatalf("res = %+v, want tool cancelled before admission", res)
	}
	if innerRan.Load() != 0 {
		t.Fatalf("inner tool ran %d times on pre-cancelled context", innerRan.Load())
	}
	if tally.ran != 0 {
		t.Errorf("tally.ran = %d, want 0", tally.ran)
	}
	if len(h.loop.repeats.counts) != 0 {
		t.Errorf("l.repeats mutated on pre-cancelled context: %+v", h.loop.repeats.counts)
	}
}

func TestBatchOuterPanicsAreRecoveredAndScrubbed(t *testing.T) {
	const panicToken = "PANIC_SECRET_TOKEN_444555"
	stages := []struct {
		name      string
		wantStage string
		install   func(t *testing.T, h *harness)
	}{
		{
			name:      "PreExecute",
			wantStage: "pre-execute",
			install: func(t *testing.T, h *harness) {
				t.Helper()
				if _, err := bus.OnWaterfall(h.bus, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
					if e.Call.Name == tools.BatchToolName {
						panic("boom pre " + panicToken)
					}
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "PostExecute",
			wantStage: "post-execute",
			install: func(t *testing.T, h *harness) {
				t.Helper()
				if _, err := bus.OnWaterfall(h.bus, func(e tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
					if e.Call.Name == tools.BatchToolName {
						panic("boom post " + panicToken)
					}
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "Execute",
			wantStage: "execute",
			install: func(t *testing.T, h *harness) {
				t.Helper()
				if _, err := bus.OnWaterfall(h.bus, func(e tools.Execute, next bus.Next[tools.Execute]) tools.Execute {
					if e.Call.Name == tools.BatchToolName {
						panic("boom exec " + panicToken)
					}
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range stages {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{
				toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe"}]}`),
				textTurn("done"),
			}, nil)
			withBatch(t, h)
			h.tools.SetScrubber(func(s string) string {
				return strings.ReplaceAll(s, panicToken, "[scrubbed]")
			})
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: "ok"}
			})
			tc.install(t, h)

			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if out.Panicked != 1 {
				t.Errorf("out.Panicked = %d, want 1", out.Panicked)
			}
			got := toolResults(t, h)["b1"]
			if strings.Contains(got, panicToken) {
				t.Fatalf("panic secret leaked into result: %q", got)
			}
			if !strings.Contains(got, tc.wantStage+" stage of the tool pipeline failed") {
				t.Errorf("result %q missing expected stagePanic text for %s", got, tc.wantStage)
			}
			qualified := 0
			for _, ev := range h.log.Events() {
				if ev.Type == session.PolicyQualified {
					var q session.QualificationData
					if err := json.Unmarshal(ev.Data, &q); err != nil {
						t.Fatal(err)
					}
					if q.Tool == tools.BatchToolName && len(q.Degraded) > 0 {
						qualified++
					}
				}
			}
			if qualified != 1 {
				t.Errorf("PolicyQualified events for %s = %d, want 1", tools.BatchToolName, qualified)
			}
		})
	}
}

func TestBatchInnerCallsHaveContainerRunnerStripped(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe"}]}`),
		textTurn("done"),
	}, nil)
	withBatch(t, h)

	var nestedRes tools.Result
	registerBatchable(t, h, "probe", func(ctx context.Context, _ tools.Call) tools.Result {
		nestedRes = tools.BatchTool().Handler(ctx, tools.Call{
			ID:        "nested",
			Name:      tools.BatchToolName,
			Arguments: json.RawMessage(`{"calls":[{"tool":"probe"}]}`),
		})
		return tools.Result{Text: "done"}
	})

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if !nestedRes.IsError || !strings.Contains(nestedRes.Text, "reached without one") {
		t.Fatalf("inner lookup retained ContainerRunner: %+v", nestedRes)
	}
}
