package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestRunWithExecutesFullPipeline(t *testing.T) {
	b := bus.New()
	r := NewRegistry(b)
	const watchedValue = "watched-credential-marker-runwith-001"
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, watchedValue, "[redacted]")
	})

	var registeredCalled atomic.Int32
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "container",
			Description: "container tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"v":{"type":"string"}},"additionalProperties":false}`),
		},
		Handler: func(context.Context, Call) Result {
			registeredCalled.Add(1)
			return Errorf("registered handler should not run")
		},
	}); err != nil {
		t.Fatal(err)
	}

	var preSeen, execSeen, postSeen bool
	if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		preSeen = true
		e.Call.Arguments = json.RawMessage(`{"v":"rewritten"}`)
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OnWaterfall(b, func(e Execute, next bus.Next[Execute]) Execute {
		execSeen = true
		e.Result = e.Dispatch()
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		postSeen = true
		e.Result.Text += " +post:" + watchedValue
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	raw := json.RawMessage(`{"v":"orig"}`)
	var gotArgs string
	var gotDispatcher *Registry
	res := r.RunWith(context.Background(), Call{ID: "c1", Name: "container", Arguments: raw}, func(ctx context.Context, call Call) Result {
		gotArgs = string(call.Arguments)
		gotDispatcher = Dispatcher(ctx)
		return Result{Text: "override:" + watchedValue}
	})

	if res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	if registeredCalled.Load() != 0 {
		t.Fatalf("registered handler ran %d times, want 0", registeredCalled.Load())
	}
	if !preSeen || !execSeen || !postSeen {
		t.Fatalf("pipeline stages missing: pre=%v exec=%v post=%v", preSeen, execSeen, postSeen)
	}
	if gotArgs != `{"v":"rewritten"}` {
		t.Fatalf("override received args %q, want rewritten args", gotArgs)
	}
	if gotDispatcher != r {
		t.Fatalf("Dispatcher(ctx) = %v, want registry %v", gotDispatcher, r)
	}
	if strings.Contains(res.Text, watchedValue) {
		t.Fatalf("watched value leaked in RunWith output: %q", res.Text)
	}
	if res.Text != "override:[redacted] +post:[redacted]" {
		t.Fatalf("res.Text = %q, want %q", res.Text, "override:[redacted] +post:[redacted]")
	}
}

func TestRunWithPreExecuteShortCircuitSetsBlocked(t *testing.T) {
	b := bus.New()
	r := NewRegistry(b)
	if err := r.Register(BatchTool()); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		denied := Result{IsError: true, Rule: "deny-batch", Severity: "hard", Text: "denied"}
		e.Decided = &denied
		return e
	}); err != nil {
		t.Fatal(err)
	}

	var overrideRan atomic.Int32
	res := r.RunWith(context.Background(), Call{ID: "b1", Name: BatchToolName, Arguments: json.RawMessage(`{"calls":[{"tool":"x"}]}`)}, func(context.Context, Call) Result {
		overrideRan.Add(1)
		return Result{Text: "should not run"}
	})
	if overrideRan.Load() != 0 {
		t.Fatalf("override ran %d times despite PreExecute denial", overrideRan.Load())
	}
	if !res.IsError || !res.Blocked || res.Rule != "deny-batch" {
		t.Fatalf("res = %+v, want IsError=true Blocked=true Rule=deny-batch", res)
	}
}

func TestRunWithCancellationStages(t *testing.T) {
	for _, stage := range []string{"entry", "approval", "dispatch"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			b := bus.New()
			r := NewRegistry(b)
			if err := r.Register(Tool{
				Schema:  llm.ToolSchema{Name: "probe", Description: "d"},
				Handler: func(context.Context, Call) Result { return Result{Text: "registered"} },
			}); err != nil {
				t.Fatal(err)
			}

			switch stage {
			case "entry":
				cancel()
			case "approval":
				if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
					cancel()
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			case "dispatch":
				if _, err := bus.OnWaterfall(b, func(e Execute, next bus.Next[Execute]) Execute {
					cancel()
					e.Result = e.Dispatch()
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			}

			var overrideCalls atomic.Int32
			res := r.RunWith(ctx, Call{Name: "probe"}, func(context.Context, Call) Result {
				overrideCalls.Add(1)
				return Result{Text: "override"}
			})
			if overrideCalls.Load() != 0 || !res.IsError || res.Blocked {
				t.Fatalf("overrideCalls=%d res=%+v", overrideCalls.Load(), res)
			}
			if stage == "entry" && !strings.Contains(res.Text, "tool cancelled before admission") {
				t.Fatalf("entry cancel text = %q, want 'tool cancelled before admission'", res.Text)
			}
		})
	}
}

func TestRunWithSnapshotsArguments(t *testing.T) {
	b := bus.New()
	r := NewRegistry(b)
	if err := r.Register(Tool{
		Schema:  llm.ToolSchema{Name: "probe", Description: "d"},
		Handler: func(context.Context, Call) Result { return Result{Text: "registered"} },
	}); err != nil {
		t.Fatal(err)
	}

	raw := json.RawMessage(`{"x":1}`)
	if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		raw[5] = '9'
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	var executed string
	res := r.RunWith(context.Background(), Call{Name: "probe", Arguments: raw}, func(_ context.Context, call Call) Result {
		executed = string(call.Arguments)
		return Result{Text: "ok"}
	})
	if res.IsError || executed != `{"x":1}` {
		t.Fatalf("caller mutation leaked: res=%+v executed=%q", res, executed)
	}
}

func TestRunWithRejectsNilHandlerUnregisteredAndInactive(t *testing.T) {
	t.Run("nil handler", func(t *testing.T) {
		r := NewRegistry(bus.New())
		var registeredRan atomic.Int32
		if err := r.Register(Tool{
			Schema: llm.ToolSchema{Name: "probe", Description: "d"},
			Handler: func(context.Context, Call) Result {
				registeredRan.Add(1)
				return Result{Text: "ran"}
			},
		}); err != nil {
			t.Fatal(err)
		}

		res := r.RunWith(context.Background(), Call{Name: "probe"}, nil)
		if !res.IsError {
			t.Fatalf("expected error for nil handler, got %+v", res)
		}
		if registeredRan.Load() != 0 {
			t.Fatalf("registered handler ran %d times on nil override", registeredRan.Load())
		}
	})

	t.Run("unregistered tool", func(t *testing.T) {
		r := NewRegistry(bus.New())
		var overrideRan atomic.Int32
		res := r.RunWith(context.Background(), Call{Name: "missing"}, func(context.Context, Call) Result {
			overrideRan.Add(1)
			return Result{Text: "should not run"}
		})
		if !res.IsError || !strings.Contains(res.Text, "unknown tool") {
			t.Fatalf("res = %+v, want unknown tool error", res)
		}
		if overrideRan.Load() != 0 {
			t.Fatalf("override ran for unregistered tool")
		}
	})

	t.Run("inactive tool under dynamic mode", func(t *testing.T) {
		r := NewRegistry(bus.New())
		if err := r.Register(Tool{
			Schema:   llm.ToolSchema{Name: "ext_tool", Description: "d"},
			Group:    GroupNav,
			Extended: true,
			Handler:  func(context.Context, Call) Result { return Result{Text: "registered"} },
		}); err != nil {
			t.Fatal(err)
		}
		r.EnableDynamic()

		var overrideRan atomic.Int32
		res := r.RunWith(context.Background(), Call{Name: "ext_tool"}, func(context.Context, Call) Result {
			overrideRan.Add(1)
			return Result{Text: "should not run"}
		})
		if !res.IsError || !strings.Contains(res.Text, "not currently active") {
			t.Fatalf("res = %+v, want inactive tool error", res)
		}
		if overrideRan.Load() != 0 {
			t.Fatalf("override ran for inactive tool")
		}
	})

	t.Run("BatchTool still refuses direct Registry.Run", func(t *testing.T) {
		r := NewRegistry(bus.New())
		if err := r.Register(BatchTool()); err != nil {
			t.Fatal(err)
		}
		res := r.Run(context.Background(), Call{
			ID:        "b1",
			Name:      BatchToolName,
			Arguments: json.RawMessage(`{"calls":[{"tool":"x"}]}`),
		})
		if !res.IsError || !strings.Contains(res.Text, "reached without one") {
			t.Fatalf("direct BatchTool Run = %+v, want fail-closed refusal", res)
		}
	})
}

func TestRunWithPanicRecoveryAndScrubbing(t *testing.T) {
	const watchedValue = "watched-credential-marker-panic-001"

	for _, tc := range []struct {
		name      string
		wantStage string
		setup     func(t *testing.T, b *bus.Bus) Handler
	}{
		{
			name:      "pre-execute panic",
			wantStage: "pre-execute",
			setup: func(t *testing.T, b *bus.Bus) Handler {
				if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
					panic("pre boom " + watchedValue)
				}); err != nil {
					t.Fatal(err)
				}
				return func(context.Context, Call) Result {
					t.Error("override must not run after PreExecute panic")
					return Result{Text: "ok"}
				}
			},
		},
		{
			name:      "execute override panic",
			wantStage: "execute",
			setup: func(t *testing.T, _ *bus.Bus) Handler {
				return func(context.Context, Call) Result {
					panic("exec boom " + watchedValue)
				}
			},
		},
		{
			name:      "post-execute panic",
			wantStage: "post-execute",
			setup: func(t *testing.T, b *bus.Bus) Handler {
				if _, err := bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
					panic("post boom " + watchedValue)
				}); err != nil {
					t.Fatal(err)
				}
				return func(context.Context, Call) Result {
					return Result{Text: "raw " + watchedValue}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			r := NewRegistry(b)
			r.SetScrubber(func(s string) string {
				return strings.ReplaceAll(s, watchedValue, "[redacted]")
			})
			if err := r.Register(Tool{
				Schema:  llm.ToolSchema{Name: "probe", Description: "d"},
				Handler: func(context.Context, Call) Result { return Result{Text: "registered"} },
			}); err != nil {
				t.Fatal(err)
			}

			override := tc.setup(t, b)
			res := r.RunWith(context.Background(), Call{ID: "p1", Name: "probe"}, override)
			if !res.IsError {
				t.Fatalf("expected error on panic, got %+v", res)
			}
			if res.PipelinePanic != tc.wantStage {
				t.Fatalf("PipelinePanic = %q, want %q", res.PipelinePanic, tc.wantStage)
			}
			if len(res.Degraded) == 0 {
				t.Fatalf("expected Degraded to be populated, got %+v", res)
			}
			if strings.Contains(res.Text, watchedValue) {
				t.Fatalf("watched value leaked in panic result text: %q", res.Text)
			}
		})
	}
}

func TestRunWithThirdPartyEscaping(t *testing.T) {
	r := NewRegistry(bus.New())
	if err := r.Register(Tool{
		Schema:     llm.ToolSchema{Name: "ext", Description: "d"},
		ThirdParty: true,
		Handler:    func(context.Context, Call) Result { return Result{Text: "registered"} },
	}); err != nil {
		t.Fatal(err)
	}

	// Bidi override U+202E should be escaped for ThirdParty tools under RunWith too.
	res := r.RunWith(context.Background(), Call{Name: "ext"}, func(context.Context, Call) Result {
		return Result{Text: "hello\u202eworld"}
	})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if strings.Contains(res.Text, "\u202e") {
		t.Fatalf("ThirdParty bidi override was not escaped under RunWith: %q", res.Text)
	}
}
