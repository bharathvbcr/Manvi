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
