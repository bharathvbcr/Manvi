package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Five repeated inner calls inside devcouncil_batch refuse two calls, report
// Outcome.Repeated == 2, escalate reasoning effort when a step makes no
// progress, and report TurnStopping.Circling >= 2.
func TestUnifiedGateInnerRepeatsCountEscalateAndReportCircling(t *testing.T) {
	// Step 1 runs 3 identical inner calls (1st is new progress, 2nd & 3rd
	// exhaust RepeatLimit). Steps 2 and 3 vary outer max_lines so the outer
	// batch call is not a verbatim repeat, forcing the inner gate to refuse
	// calls 4 and 5 on no-progress steps.
	turns := []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"probe"},{"tool":"probe"},{"tool":"probe"}]}`),
		toolTurn("b2", tools.BatchToolName, `{"calls":[{"tool":"probe","max_lines":100}]}`),
		toolTurn("b3", tools.BatchToolName, `{"calls":[{"tool":"probe","max_lines":101}]}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 100
	})
	withBatch(t, h)
	var ran atomic.Int32
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		ran.Add(1)
		return tools.Result{Text: "same"}
	})

	var gotCircling int
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		gotCircling = e.Circling
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ran.Load(); got != RepeatLimit {
		t.Fatalf("inner probe ran %d times, want %d", got, RepeatLimit)
	}
	if out.Repeated != 2 {
		t.Fatalf("Outcome.Repeated = %d, want 2", out.Repeated)
	}
	if out.EffortRaised < 1 || out.EffortTo == "low" {
		t.Fatalf("effort did not escalate: from=%q to=%q raised=%d", out.EffortFrom, out.EffortTo, out.EffortRaised)
	}
	if gotCircling < 2 {
		t.Fatalf("TurnStopping.Circling = %d, want >= 2", gotCircling)
	}
	// Verify inner calls never emitted top-level session.ToolCall or session.ToolResult.
	for _, ev := range h.log.Events() {
		switch ev.Type {
		case session.ToolCall:
			var d session.ToolCallData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(d.ID), "#") {
				t.Fatalf("inner derived call ID %q leaked into top-level %s event", d.ID, ev.Type)
			}
		case session.ToolResult:
			var d session.ToolResultData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(d.ToolCallID), "#") {
				t.Fatalf("inner derived call ID %q leaked into top-level %s event", d.ToolCallID, ev.Type)
			}
		}
	}
}

// Repeated unoffered tool calls inside devcouncil_batch set circling and raise
// reasoning effort identically to top-level unoffered calls.
func TestUnifiedGateInnerUnofferedToolSetsCirclingAndEscalates(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"withheld"},{"tool":"ok"}]}`),
		toolTurn("b2", tools.BatchToolName, `{"calls":[{"tool":"withheld"},{"tool":"ok","args":{"n":1}}]}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 100
	})
	withBatch(t, h)
	registerBatchable(t, h, "withheld", func(context.Context, tools.Call) tools.Result {
		t.Error("withheld tool must never run")
		return tools.Result{Text: "secret"}
	})
	registerBatchable(t, h, "ok", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: "same"}
	})
	// Withhold "withheld" from every request so l.allows("withheld") is false.
	if _, err := bus.OnWaterfall(h.bus, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
		var kept []llm.ToolSchema
		for _, s := range e.Request.Tools {
			if s.Name != "withheld" {
				kept = append(kept, s)
			}
		}
		e.Request.Tools = kept
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	// Step 1: withheld refused (1st time), ok returns new "same" -> progressed=true, no escalation.
	// Step 2: withheld refused (2nd time -> tally.circling=true), ok returns duplicate "same" -> progressed=false -> escalates!
	if out.EffortRaised != 1 || out.EffortTo != "medium" {
		t.Fatalf("effort = %q -> %q raised %d, want low -> medium raised 1", out.EffortFrom, out.EffortTo, out.EffortRaised)
	}
}

// Consecutive invalid devcouncil_batch calls (zero-run container failures)
// increment Outcome.NoProgressSteps, charge StallCost, trip the container
// failure breaker after NoProgressLimit failures, increment Outcome.Stalled,
// raise reasoning effort, and allow a subsequent direct lookup to run.
func TestContainerBreakerTripsOnConsecutiveZeroRunInvalidBatches(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"items":[{"tool":"probe"}]}`),
		toolTurn("b2", tools.BatchToolName, `{"calls":[]}`),
		toolTurn("b3", tools.BatchToolName, `{"calls":[{"tool":"probe","unknown_key":1}]}`),
		// 4th batch call must be refused by the container breaker before running.
		toolTurn("b4", tools.BatchToolName, `{"calls":[{"tool":"probe"}]}`),
		// 5th step heeds the breaker and calls probe directly — must run cleanly!
		toolTurn("d1", "probe", `{}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 100
	})
	withBatch(t, h)
	var probeRan atomic.Int32
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		probeRan.Add(1)
		return tools.Result{Text: "direct lookup succeeded"}
	})

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.NoProgressSteps < NoProgressLimit+1 {
		t.Fatalf("NoProgressSteps = %d, want >= %d", out.NoProgressSteps, NoProgressLimit+1)
	}
	if out.Stalled != 1 {
		t.Fatalf("Stalled = %d, want 1 (breaker refusal on b4)", out.Stalled)
	}
	if out.EffortRaised < 1 || out.EffortTo != "high" {
		t.Fatalf("effort = %q -> %q raised %d, want escalated to high", out.EffortFrom, out.EffortTo, out.EffortRaised)
	}
	if got := probeRan.Load(); got != 1 {
		t.Fatalf("probe ran %d times, want 1 (only direct call d1; b4 must be blocked by breaker)", got)
	}
	b4Text := toolResults(t, h)["b4"]
	if !strings.Contains(b4Text, "consecutive times") || !strings.Contains(b4Text, "directly") {
		t.Fatalf("breaker refusal on b4 = %q, want guidance to call tools directly", b4Text)
	}
	if d1Text := toolResults(t, h)["d1"]; !strings.Contains(d1Text, "direct lookup succeeded") {
		t.Fatalf("direct lookup d1 failed after breaker refusal: %q", d1Text)
	}
	// Each of b1..b4 charged StallCost; d1 charged 1; final textTurn charged 1.
	wantBudget := (NoProgressLimit+1)*StallCost + 2
	if out.BudgetSpent != wantBudget {
		t.Fatalf("BudgetSpent = %d, want %d", out.BudgetSpent, wantBudget)
	}
}

// Consecutive devcouncil_batch calls that each run an inner lookup returning a
// distinct error (which resets progressTracker) still trip the container
// failure breaker after NoProgressLimit failures, increment Outcome.Stalled
// and Outcome.NoProgressSteps, and raise reasoning effort.
func TestContainerBreakerTripsEvenWhenInnerLookupReturnsNewOutput(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"flaky","args":{"step":1}}]}`),
		toolTurn("b2", tools.BatchToolName, `{"calls":[{"tool":"flaky","args":{"step":2}}]}`),
		toolTurn("b3", tools.BatchToolName, `{"calls":[{"tool":"flaky","args":{"step":3}}]}`),
		toolTurn("b4", tools.BatchToolName, `{"calls":[{"tool":"flaky","args":{"step":4}}]}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 100
	})
	withBatch(t, h)
	var ran atomic.Int32
	registerBatchable(t, h, "flaky", func(context.Context, tools.Call) tools.Result {
		n := ran.Add(1)
		return tools.Errorf("distinct inner failure #%d", n)
	})

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ran.Load(); got != NoProgressLimit {
		t.Fatalf("flaky ran %d times, want %d (b4 must be blocked by container breaker)", got, NoProgressLimit)
	}
	if out.Stalled != 1 {
		t.Fatalf("Stalled = %d, want 1", out.Stalled)
	}
	if out.NoProgressSteps != 1 {
		t.Fatalf("NoProgressSteps = %d, want 1 (from breaker refusal on b4)", out.NoProgressSteps)
	}
	if out.EffortRaised != 1 || out.EffortTo != "medium" {
		t.Fatalf("effort = %q -> %q raised %d, want low -> medium raised 1", out.EffortFrom, out.EffortTo, out.EffortRaised)
	}
	if got := toolResults(t, h)["b4"]; !strings.Contains(got, "consecutive times") {
		t.Fatalf("b4 result = %q, want container breaker refusal", got)
	}
}

// The container breaker resets when a container succeeds with observable
// progress, does not reset when a container succeeds without observable
// progress, and resets after issuing one refusal.
func TestContainerBreakerResetRules(t *testing.T) {
	t.Run("resets on container success with observable progress", func(t *testing.T) {
		turns := []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[]}`),
			toolTurn("b2", tools.BatchToolName, `{"calls":[]}`),
			toolTurn("b3", tools.BatchToolName, `{"calls":[{"tool":"ok"}]}`),
			toolTurn("b4", tools.BatchToolName, `{"calls":[]}`),
			toolTurn("b5", tools.BatchToolName, `{"calls":[]}`),
			toolTurn("b6", tools.BatchToolName, `{"calls":[{"tool":"ok","args":{"n":2}}]}`),
			textTurn("done"),
		}
		h := build(t, turns, func(c *Config) { c.MaxSteps = 100 })
		withBatch(t, h)
		var n atomic.Int32
		registerBatchable(t, h, "ok", func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: fmt.Sprintf("fresh-%d", n.Add(1))}
		})
		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if out.Stalled != 0 {
			t.Fatalf("Stalled = %d, want 0 (success with progress on b3 must reset breaker)", out.Stalled)
		}
		if n.Load() != 2 {
			t.Fatalf("ok ran %d times, want 2", n.Load())
		}
	})

	t.Run("does not reset on container success without observable progress", func(t *testing.T) {
		turns := []replay.Turn{
			// Seed "same" in progressTracker.
			toolTurn("seed", "ok", `{"seed":true}`),
			// First container failure (cb.streak=1).
			toolTurn("b1", tools.BatchToolName, `{"calls":[]}`),
			// Container succeeds but returns duplicate "same" (no progress) -> must NOT reset cb.streak.
			toolTurn("b2", tools.BatchToolName, `{"calls":[{"tool":"ok","args":{"dup":1}}]}`),
			// A direct lookup resets progressTracker so b4 is not intercepted by progress.stalled().
			toolTurn("fresh", "other", `{}`),
			// Two more container failures bring cb.streak to NoProgressLimit (3).
			toolTurn("b3", tools.BatchToolName, `{"calls":[]}`),
			toolTurn("b4", tools.BatchToolName, `{"calls":[]}`),
			// Breaker must trip on b5!
			toolTurn("b5", tools.BatchToolName, `{"calls":[{"tool":"ok","args":{"after":1}}]}`),
			textTurn("done"),
		}
		h := build(t, turns, func(c *Config) { c.MaxSteps = 100 })
		withBatch(t, h)
		var ran atomic.Int32
		registerBatchable(t, h, "ok", func(context.Context, tools.Call) tools.Result {
			ran.Add(1)
			return tools.Result{Text: "same"}
		})
		registerBatchable(t, h, "other", func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "fresh progress"}
		})
		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if out.Stalled != 1 {
			t.Fatalf("Stalled = %d, want 1 (duplicate-output success must not reset breaker)", out.Stalled)
		}
		if ran.Load() != 2 {
			t.Fatalf("ok ran %d times, want 2 (seed + b2; b5 must be blocked by breaker)", ran.Load())
		}
		if got := toolResults(t, h)["b5"]; !strings.Contains(got, "consecutive times") {
			t.Fatalf("b5 result = %q, want container breaker refusal", got)
		}
	})
}

// Session log append errors during recordPolicy inside runBatch or top-level
// runCall abort Loop.Run with a non-nil error rather than being swallowed.
func TestRecordPolicyLogErrorAbortsLoopRun(t *testing.T) {
	diskErr := errors.New("durable log write failed")

	t.Run("inner batch call recordPolicy failure", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"denied_lookup"}]}`),
			textTurn("never reached"),
		}, nil)
		withBatch(t, h)
		registerBatchable(t, h, "denied_lookup", func(context.Context, tools.Call) tools.Result {
			return tools.Result{IsError: true, Blocked: true, Rule: "deny-rule", Severity: "hard", Text: "blocked"}
		})
		h.loop.appendLog = func(typ session.Type, payload any) (session.Event, error) {
			if typ == session.PolicyDenied {
				return session.Event{}, diskErr
			}
			return h.log.Append(typ, payload)
		}

		_, err := h.loop.Run(context.Background(), userMsg("go"))
		if !errors.Is(err, diskErr) {
			t.Fatalf("Loop.Run err = %v, want %v", err, diskErr)
		}
	})

	t.Run("top-level call recordPolicy failure", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("c1", "denied_top", `{}`),
			textTurn("never reached"),
		}, nil)
		registerBatchable(t, h, "denied_top", func(context.Context, tools.Call) tools.Result {
			return tools.Result{IsError: true, Blocked: true, Rule: "deny-rule", Severity: "hard", Text: "blocked"}
		})
		h.loop.appendLog = func(typ session.Type, payload any) (session.Event, error) {
			if typ == session.PolicyDenied {
				return session.Event{}, diskErr
			}
			return h.log.Append(typ, payload)
		}

		_, err := h.loop.Run(context.Background(), userMsg("go"))
		if !errors.Is(err, diskErr) {
			t.Fatalf("Loop.Run err = %v, want %v", err, diskErr)
		}
	})
}

func TestRepeatTrackerCanonicalizesJSONFormatting(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("c1", "probe", `{"a":1,"b":"x"}`),
		toolTurn("c2", "probe", `{"b":"x","a":1}`),
		toolTurn("c3", "probe", `{ "b" : "x" , "a" : 1 }`),
		toolTurn("c4", "probe", "{\n\t\"a\": 1,\n\t\"b\": \"x\"\n}"),
		textTurn("done"),
	}
	h := build(t, turns, nil)
	var ran atomic.Int32
	registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
		ran.Add(1)
		return tools.Result{Text: "same"}
	})

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ran.Load(); got != RepeatLimit {
		t.Fatalf("reformatted calls ran %d times, want %d", got, RepeatLimit)
	}
	if out.Repeated != 1 {
		t.Fatalf("Outcome.Repeated = %d, want 1", out.Repeated)
	}
	if !strings.Contains(toolResults(t, h)["c4"], "already made") {
		t.Fatalf("expected repeat refusal on c4, got %q", toolResults(t, h)["c4"])
	}
}

func TestTopLevelAndBatchShareNormalizedRepeatLedger(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("c1", "read_chunk", `{"path":"main.go","offset":"10","filter":null}`),
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"read_chunk","args":{"offset":10,"path":"main.go"}},{"tool":"read_chunk","args":{"path":"main.go","offset":"10","filter":null}}]}`),
		toolTurn("c2", "read_chunk", `{"offset":10,"path":"main.go"}`),
		textTurn("done"),
	}
	h := build(t, turns, nil)
	withBatch(t, h)
	var ran atomic.Int32
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "read_chunk",
			Description: "read a chunk",
			InputSchema: []byte(`{"type":"object","required":["path"],"additionalProperties":false,"properties":{"path":{"type":"string"},"offset":{"type":"integer"},"filter":{"type":"string"}}}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			ran.Add(1)
			return tools.Result{Text: "chunk-ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ran.Load(); got != RepeatLimit {
		t.Fatalf("top-level + batch normalized calls ran %d times, want %d", got, RepeatLimit)
	}
	if out.Repeated != 1 {
		t.Fatalf("Outcome.Repeated = %d, want 1", out.Repeated)
	}
	if !strings.Contains(toolResults(t, h)["c2"], "already made") {
		t.Fatalf("expected repeat refusal on c2, got %q", toolResults(t, h)["c2"])
	}
}

func TestRepeatKeyPrecisionFallbackAndImmutability(t *testing.T) {
	// 64-bit integers above 2^53 must remain distinct (CanonicalizeRawInts(false)).
	k1 := repeatKey("lookup", []byte(`{"id":9007199254740992,"k":"v"}`))
	k2 := repeatKey("lookup", []byte(`{"k":"v","id":9007199254740993}`))
	if k1 == k2 {
		t.Fatalf("64-bit integers above 2^53 collided: %q == %q", k1, k2)
	}
	k1Reformatted := repeatKey("lookup", []byte("{\n  \"k\": \"v\",\n  \"id\": 9007199254740992\n}"))
	if k1 != k1Reformatted {
		t.Fatalf("equivalent 64-bit integer objects differed: %q vs %q", k1, k1Reformatted)
	}

	// Caller slice must never be mutated.
	orig := []byte(` { "b" : 2 , "a" : 1 } `)
	snap := string(orig)
	_ = repeatKey("probe", orig)
	if string(orig) != snap {
		t.Fatalf("repeatKey mutated caller args slice: got %q, want %q", string(orig), snap)
	}

	// Empty and invalid JSON fall back deterministically to trimmed bytes.
	if got, want := repeatKey("probe", nil), "probe:"; got != want {
		t.Fatalf("repeatKey(nil) = %q, want %q", got, want)
	}
	if got, want := repeatKey("probe", []byte("   \t\n ")), "probe:"; got != want {
		t.Fatalf("repeatKey(whitespace) = %q, want %q", got, want)
	}
	if got, want := repeatKey("probe", []byte("  not-json {  ")), "probe:not-json {"; got != want {
		t.Fatalf("repeatKey(invalid) = %q, want %q", got, want)
	}
}

func TestWaveSplitAndResetExceptUseCanonicalNormalizedKeys(t *testing.T) {
	t.Run("callNeedsNewWave splits before formatted and schema-normalized repeat at limit", func(t *testing.T) {
		turns := []replay.Turn{
			// Exhaust RepeatLimit for read_chunk(path="main.go", offset=10).
			toolTurn("r1", "read_chunk", `{"path":"main.go","offset":10}`),
			toolTurn("r2", "read_chunk", `{"offset":10,"path":"main.go"}`),
			toolTurn("r3", "read_chunk", `{"path":"main.go","offset":"10","filter":null}`),
			// Same-step disjoint mutation + reformatted/normalized read_chunk:
			// callNeedsNewWave must split before r4 so write_file folds and resets
			// repeats before r4 is admitted.
			multiCallTurn(
				llm.ToolCallBlock{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"path":"other.go","body":"hi"}`)},
				llm.ToolCallBlock{ID: "r4", Name: "read_chunk", Arguments: json.RawMessage(`{ "filter": null, "offset": "10", "path": "main.go" }`)},
			),
			textTurn("done"),
		}
		h := build(t, turns, nil)
		var reads atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "read_chunk",
				Description: "read a chunk",
				InputSchema: []byte(`{"type":"object","required":["path"],"additionalProperties":false,"properties":{"path":{"type":"string"},"offset":{"type":"integer"},"filter":{"type":"string"}}}`),
			},
			ReadOnly:   true,
			Batchable:  true,
			PathAccess: pathArgExtractor(false),
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: fmt.Sprintf("read-%d", reads.Add(1))}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tools.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "write_file",
				Description: "write a file",
				InputSchema: []byte(`{"type":"object","required":["path","body"],"additionalProperties":false,"properties":{"path":{"type":"string"},"body":{"type":"string"}}}`),
			},
			PathAccess: pathArgExtractor(true),
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: "wrote", Wrote: []string{"other.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if out.Repeated != 0 {
			t.Fatalf("Outcome.Repeated = %d, want 0 (mutation wave split must reset repeats before r4)", out.Repeated)
		}
		if got := reads.Load(); got != 4 {
			t.Fatalf("reads ran %d times, want 4", got)
		}
	})

	t.Run("resetExcept preserves mutating call count across reformatted and normalized retries", func(t *testing.T) {
		turns := []replay.Turn{
			toolTurn("m1", "mutate", `{"path":"a.go","count":"1","note":null}`),
			toolTurn("m2", "mutate", `{"count":1,"path":"a.go"}`),
			toolTurn("m3", "mutate", `{ "path" : "a.go" , "count" : 1 }`),
			toolTurn("m4", "mutate", `{"note":null,"count":"1","path":"a.go"}`),
			textTurn("done"),
		}
		h := build(t, turns, nil)
		var ran atomic.Int32
		if err := h.tools.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "mutate",
				Description: "mutate a file",
				InputSchema: []byte(`{"type":"object","required":["path"],"additionalProperties":false,"properties":{"path":{"type":"string"},"count":{"type":"integer"},"note":{"type":"string"}}}`),
			},
			Handler: func(context.Context, tools.Call) tools.Result {
				ran.Add(1)
				return tools.Result{Text: "mutated", Wrote: []string{"a.go"}}
			},
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if err != nil {
			t.Fatal(err)
		}
		if got := ran.Load(); got != RepeatLimit {
			t.Fatalf("mutate ran %d times, want %d", got, RepeatLimit)
		}
		if out.Repeated != 1 {
			t.Fatalf("Outcome.Repeated = %d, want 1", out.Repeated)
		}
		if !strings.Contains(toolResults(t, h)["m4"], "already made") {
			t.Fatalf("expected repeat refusal on m4, got %q", toolResults(t, h)["m4"])
		}
	})
}

func TestInvalidTopLevelArgsStillReachToolsRunAndPreserveWireLog(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("bad1", "strict_tool", `{"unknown_param":42}`),
		toolTurn("ok1", "strict_tool", `{"path":"main.go","offset":"10","filter":null}`),
		textTurn("done"),
	}
	h := build(t, turns, nil)
	var validationCallID llm.CallID
	var ran atomic.Int32
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "strict_tool",
			Description: "strict tool",
			InputSchema: []byte(`{"type":"object","required":["path"],"additionalProperties":false,"properties":{"path":{"type":"string"},"offset":{"type":"integer"},"filter":{"type":"string"}}}`),
		},
		ReadOnly: true,
		OnValidationError: func(ctx context.Context, call tools.Call, errRes tools.Result) tools.Result {
			if ctx != nil && call.ID != "" {
				validationCallID = call.ID
			}
			errRes.Text = "custom-validation:" + errRes.Text
			return errRes
		},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			ran.Add(1)
			return tools.Result{Text: "ran:" + string(call.Arguments)}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if validationCallID != "bad1" {
		t.Fatalf("OnValidationError call.ID = %q, want %q", validationCallID, "bad1")
	}
	if got := toolResults(t, h)["bad1"]; !strings.Contains(got, "custom-validation:") {
		t.Fatalf("bad1 result = %q, want custom OnValidationError output", got)
	}
	if got := ran.Load(); got != 1 {
		t.Fatalf("handler ran %d times, want 1 (only ok1)", got)
	}
	if out.NoProgressSteps != 1 {
		t.Fatalf("NoProgressSteps = %d, want 1 (SchemaError on bad1 must not count as progress)", out.NoProgressSteps)
	}
	// Verify session.ToolCall logged the original wire fields untouched (not schema-normalized).
	var loggedOK string
	for _, ev := range h.log.Events() {
		if ev.Type != session.ToolCall {
			continue
		}
		var d session.ToolCallData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.ID == "ok1" {
			loggedOK = string(d.Arguments)
		}
	}
	wantOK := `{"path":"main.go","offset":"10","filter":null}`
	if loggedOK != wantOK {
		t.Fatalf("logged session.ToolCall Arguments = %q, want original wire args %q", loggedOK, wantOK)
	}
}


