package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestProgressTrackerEndStepMalformedOnly(t *testing.T) {
	p := newProgressTracker(nil)

	// Genuine text-only step charges 1 and leaves streak untouched.
	cost, noProgress := p.endStep(0, 0, 0, false)
	if cost != 1 || noProgress || p.streak != 0 {
		t.Fatalf("text-only endStep = (%d, %v), streak=%d; want (1, false), streak=0", cost, noProgress, p.streak)
	}

	// Malformed-only step charges StallCost, marks noProgress, and increments streak.
	cost, noProgress = p.endStep(0, 0, 1, false)
	if cost != StallCost || !noProgress || p.streak != 1 {
		t.Fatalf("malformed-only endStep = (%d, %v), streak=%d; want (%d, true), streak=1", cost, noProgress, p.streak, StallCost)
	}

	// Mixed step with valid progressing call resets streak and charges 1.
	cost, noProgress = p.endStep(1, 1, 1, true)
	if cost != 1 || noProgress || p.streak != 0 {
		t.Fatalf("mixed progressing endStep = (%d, %v), streak=%d; want (1, false), streak=0", cost, noProgress, p.streak)
	}
}

func TestRepeatedMalformedResponsesStopAtCap(t *testing.T) {
	var turns []replay.Turn
	for i := 0; i < 12; i++ {
		turns = append(turns, malformedTurn("write_file", "arguments cut off mid-JSON"))
	}
	h := build(t, turns, func(c *Config) {
		c.MaxSteps = 12
	})

	out, err := h.loop.Run(context.Background(), userMsg("write the file"))
	if err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	if out.Steps != maxMalformedRetries {
		t.Errorf("Steps = %d, want %d", out.Steps, maxMalformedRetries)
	}
	if out.BudgetSpent != maxMalformedRetries*StallCost {
		t.Errorf("BudgetSpent = %d, want %d", out.BudgetSpent, maxMalformedRetries*StallCost)
	}
	if out.Malformed != maxMalformedRetries {
		t.Errorf("Malformed = %d, want %d", out.Malformed, maxMalformedRetries)
	}
	if out.NoProgressSteps != maxMalformedRetries {
		t.Errorf("NoProgressSteps = %d, want %d", out.NoProgressSteps, maxMalformedRetries)
	}
	if !out.MalformedExhausted {
		t.Error("MalformedExhausted = false, want true")
	}
	if out.TruncatedBySteps {
		t.Error("TruncatedBySteps = true, want false")
	}

	// Verify log boundary balance and evidence events.
	var turnStarts, turnEnds, stepStarts, stepEnds, malformedEvents, retryMsgs int
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.TurnStart:
			turnStarts++
		case session.TurnEnd:
			turnEnds++
		case session.StepStart:
			stepStarts++
		case session.StepEnd:
			stepEnds++
		case session.MalformedToolCall:
			malformedEvents++
		case session.UserMessage:
			var data session.MessageData
			if json.Unmarshal(e.Data, &data) == nil && data.Origin == session.OriginHarness {
				retryMsgs++
			}
		}
	}
	if turnStarts != 1 || turnEnds != 1 {
		t.Errorf("turn boundaries unbalanced: start=%d end=%d", turnStarts, turnEnds)
	}
	if stepStarts != maxMalformedRetries || stepEnds != maxMalformedRetries {
		t.Errorf("step boundaries = start:%d end:%d, want %d each", stepStarts, stepEnds, maxMalformedRetries)
	}
	if malformedEvents != maxMalformedRetries {
		t.Errorf("MalformedToolCall events = %d, want %d", malformedEvents, maxMalformedRetries)
	}
	if retryMsgs != maxMalformedRetries-1 {
		t.Errorf("harness retry UserMessages = %d, want %d (no retry prompt on exhausted final step)", retryMsgs, maxMalformedRetries-1)
	}
}

func TestRepeatedMalformedResponsesEscalateAdaptiveEffort(t *testing.T) {
	var turns []replay.Turn
	for i := 0; i < 6; i++ {
		turns = append(turns, malformedTurn("write_file", "truncated arguments"))
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort = "low"
		c.EffortCeiling = "high"
		c.MaxSteps = 12
	})

	out, err := h.loop.Run(context.Background(), userMsg("write the file"))
	if err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	if !out.MalformedExhausted {
		t.Fatal("MalformedExhausted = false, want true")
	}
	if out.EffortRaised < 1 {
		t.Fatalf("EffortRaised = %d, want >= 1", out.EffortRaised)
	}
	if out.EffortFrom != "low" || out.EffortTo == "low" {
		t.Fatalf("EffortFrom=%q EffortTo=%q, want escalation above low", out.EffortFrom, out.EffortTo)
	}

	got := efforts(h)
	if len(got) != maxMalformedRetries {
		t.Fatalf("provider served %d requests, want %d", len(got), maxMalformedRetries)
	}
	// Step 1 is the initial request; step 2 must NOT have escalated after a single
	// transient malformed step (malformedStreak == 1); step 3 must carry medium.
	if got[0] != "low" {
		t.Errorf("request 1 effort = %q, want low", got[0])
	}
	if got[1] != "low" {
		t.Errorf("request 2 effort = %q, want low (must not escalate on first transient malformed step)", got[1])
	}
	if got[2] != "medium" {
		t.Errorf("request 3 effort = %q, want medium (must escalate on second consecutive malformed step)", got[2])
	}
}

func TestMalformedRetryMessagesCarryOriginHarness(t *testing.T) {
	h := build(t, []replay.Turn{
		malformedTurn("echo", "truncated JSON"),
		malformedTurn("echo", "truncated JSON again"),
		textTurn("recovered"),
	}, nil)

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var retryCount, harnessProjected int
	for _, e := range h.log.Events() {
		if e.Type != session.UserMessage {
			continue
		}
		var data session.MessageData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatalf("unmarshal UserMessage: %v", err)
		}
		if strings.Contains(data.Message.Text(), "could not read") {
			retryCount++
			if data.Origin != session.OriginHarness {
				t.Errorf("malformed retry UserMessage Origin = %q, want %q", data.Origin, session.OriginHarness)
			}
			projected := ui.Project(e)
			if len(projected) != 1 || projected[0].Kind != ui.KindHarnessMessage {
				t.Errorf("ui.Project(malformed retry) = %+v, want single KindHarnessMessage", projected)
			} else {
				harnessProjected++
			}
		}
	}
	if retryCount != 2 {
		t.Fatalf("retryCount = %d, want 2", retryCount)
	}
	if harnessProjected != 2 {
		t.Fatalf("harnessProjected = %d, want 2", harnessProjected)
	}
}

func TestZeroTokenMalformedResponseBypassesNullRetry(t *testing.T) {
	zeroTokenMalformed := replay.Turn{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 0, ReasoningTokens: 0},
		Malformed:  []llm.MalformedCall{{ID: "call_0", Name: "echo", Reason: "invalid JSON"}},
	}
	h := build(t, []replay.Turn{
		zeroTokenMalformed,
		textTurn("done"),
	}, nil)

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Malformed != 1 {
		t.Errorf("Malformed = %d, want 1", out.Malformed)
	}
	if out.Steps != 2 {
		t.Errorf("Steps = %d, want 2 (must not burn null retries first)", out.Steps)
	}
	if out.NoProgressSteps != 1 {
		t.Errorf("NoProgressSteps = %d, want 1", out.NoProgressSteps)
	}
	if out.BudgetSpent != StallCost+1 {
		t.Errorf("BudgetSpent = %d, want %d", out.BudgetSpent, StallCost+1)
	}
}

func TestMixedValidAndMalformedCallsResetStreak(t *testing.T) {
	mixed := replay.Turn{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c1", Name: "echo", Arguments: json.RawMessage(`{"v":1}`)},
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 50},
		Malformed:  []llm.MalformedCall{{ID: "c2", Name: "echo", Reason: "second call truncated"}},
	}
	h := build(t, []replay.Turn{
		malformedTurn("echo", "cut off 1"),
		malformedTurn("echo", "cut off 2"),
		mixed,
		malformedTurn("echo", "cut off 3"),
		malformedTurn("echo", "cut off 4"),
		textTurn("finished"),
	}, func(c *Config) {
		c.MaxSteps = 30
	})
	registerEcho(t, h)

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.MalformedExhausted {
		t.Fatal("MalformedExhausted = true, want false because mixed step reset the streak")
	}
	if out.ToolCalls != 1 {
		t.Errorf("ToolCalls = %d, want 1 (valid call in mixed step must run)", out.ToolCalls)
	}
	if out.Malformed != 5 {
		t.Errorf("Malformed = %d, want 5", out.Malformed)
	}
	if got := out.Final.Text(); got != "finished" {
		t.Errorf("Final = %q, want finished", got)
	}
}

func TestMalformedExhaustedRunsFinalCheckAfterMutation(t *testing.T) {
	t.Run("EndOfTurnCheck runs finalCheck", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("call-1", "write", `{"path":"a.go"}`),
			malformedTurn("write", "cut off 1"),
			malformedTurn("write", "cut off 2"),
			malformedTurn("write", "cut off 3"),
		}, func(c *Config) {
			c.MaxSteps = 20
			c.EndOfTurnCheck = true
		})
		registerWriteTool(t, h)

		var sawFinal bool
		if _, err := OnCheck(h.bus, func(_ context.Context, ev *TurnStopping) error {
			sawFinal = ev.Final
			ev.Verdict = SensorFailed
			return nil
		}); err != nil {
			t.Fatalf("OnCheck: %v", err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("edit a.go"))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !out.MalformedExhausted {
			t.Fatal("MalformedExhausted = false, want true")
		}
		if !out.Mutated {
			t.Fatal("Mutated = false, want true")
		}
		if !sawFinal {
			t.Error("finalCheck did not invoke TurnStopping listener with Final=true")
		}
		if out.Sensor != SensorFailed {
			t.Errorf("Sensor = %q, want %q", out.Sensor, SensorFailed)
		}
	})

	t.Run("markCheckpointMissed fallback when finalCheck does not run", func(t *testing.T) {
		h := build(t, []replay.Turn{
			toolTurn("call-1", "write", `{"path":"a.go"}`),
			malformedTurn("write", "cut off 1"),
			malformedTurn("write", "cut off 2"),
			malformedTurn("write", "cut off 3"),
		}, func(c *Config) {
			c.MaxSteps = 20
			c.EndOfTurnCheck = false
		})
		registerWriteTool(t, h)

		if _, err := OnCheck(h.bus, func(_ context.Context, _ *TurnStopping) error {
			return nil
		}); err != nil {
			t.Fatalf("OnCheck: %v", err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("edit a.go"))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !out.MalformedExhausted {
			t.Fatal("MalformedExhausted = false, want true")
		}
		if out.Sensor != SensorInterrupted {
			t.Errorf("Sensor = %q, want %q", out.Sensor, SensorInterrupted)
		}
	})
}
