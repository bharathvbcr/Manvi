package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func pausedTurn(text string) replay.Turn {
	turn := answerTurn(text)
	turn.StopReason = llm.StopPause
	turn.Usage.WebSearchRequests = 1
	return turn
}

func emptyPausedTurn() replay.Turn {
	return replay.Turn{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopPause,
		Usage:      llm.Usage{InputTokens: 90, OutputTokens: 12, WebSearchRequests: 1},
	}
}

func assertNoHarnessMessages(t *testing.T, log *session.Log) {
	t.Helper()
	for _, ev := range log.Events() {
		if ev.Type != session.AssistantMessage && ev.Type != session.UserMessage {
			continue
		}
		var data session.MessageData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal %s: %v", ev.Type, err)
		}
		if data.Origin == session.OriginHarness {
			t.Fatalf("unexpected OriginHarness %s appended on pause exhaustion: %q", ev.Type, data.Message.Text())
		}
	}
}

// A turn the provider paused inside a hosted tool is not over: the same history
// goes back and the provider continues it. Each continuation is its own step.
func TestAPausedHostedToolTurnIsContinuedNotEnded(t *testing.T) {
	loop, _ := loopOver(t, []replay.Turn{pausedTurn("searching"), pausedTurn("still searching"), answerTurn("the answer")})
	out := run(t, loop)
	if out.Steps != 3 || out.Final.Text() != "the answer" || out.StopReason != llm.StopEndTurn {
		t.Fatalf("a paused turn ended the run: steps=%d stop=%q final=%q", out.Steps, out.StopReason, out.Final.Text())
	}
	if out.Usage.WebSearchRequests != 2 {
		t.Errorf("billed searches in the outcome = %d, want 2", out.Usage.WebSearchRequests)
	}
}

// A provider that pauses forever must not hold the turn open.
func TestPausesAreBounded(t *testing.T) {
	turns := make([]replay.Turn, 0, maxPauses+3)
	for i := 0; i < maxPauses+3; i++ {
		turns = append(turns, pausedTurn("again"))
	}
	loop, _ := loopOver(t, turns)
	out := run(t, loop)
	if out.StopReason != llm.StopPause || out.Steps != maxPauses+1 {
		t.Fatalf("unbounded continuation: steps=%d stop=%q (bound %d)", out.Steps, out.StopReason, maxPauses)
	}
}

func TestPauseExhaustionEmptyTextDoesNotBounce(t *testing.T) {
	turns := make([]replay.Turn, 0, maxPauses+3)
	for i := 0; i < maxPauses+3; i++ {
		turns = append(turns, emptyPausedTurn())
	}
	h := build(t, turns, func(c *Config) {
		c.MaxSteps = 20
	})
	out, err := h.loop.Run(context.Background(), userMsg("search"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Steps != maxPauses+1 {
		t.Errorf("Steps = %d, want %d", out.Steps, maxPauses+1)
	}
	if out.StopReason != llm.StopPause {
		t.Errorf("StopReason = %q, want %q", out.StopReason, llm.StopPause)
	}
	if out.FinalEmpty {
		t.Errorf("FinalEmpty = true, want false")
	}
	if out.FinalTruncated {
		t.Errorf("FinalTruncated = true, want false")
	}
	if out.Bounces != 0 {
		t.Errorf("Bounces = %d, want 0", out.Bounces)
	}
	assertNoHarnessMessages(t, h.log)
}

func TestPauseExhaustionIgnoresTurnStoppingInject(t *testing.T) {
	turns := make([]replay.Turn, 0, maxPauses+3)
	for i := 0; i < maxPauses+3; i++ {
		turns = append(turns, pausedTurn("again"))
	}
	h := build(t, turns, func(c *Config) {
		c.MaxSteps = 20
	})
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, ev *TurnStopping) error {
		ev.Inject = "keep going"
		return nil
	}); err != nil {
		t.Fatalf("OnSerial: %v", err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("search"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Steps != maxPauses+1 {
		t.Errorf("Steps = %d, want %d", out.Steps, maxPauses+1)
	}
	if out.StopReason != llm.StopPause {
		t.Errorf("StopReason = %q, want %q", out.StopReason, llm.StopPause)
	}
	if out.Bounces != 0 {
		t.Errorf("Bounces = %d, want 0", out.Bounces)
	}
	assertNoHarnessMessages(t, h.log)
}

func TestPauseExhaustedRunsFinalCheckAfterMutation(t *testing.T) {
	t.Run("EndOfTurnCheck runs finalCheck", func(t *testing.T) {
		turns := make([]replay.Turn, 0, maxPauses+4)
		turns = append(turns, toolTurn("call-1", "write", `{"path":"a.go"}`))
		for i := 0; i < maxPauses+3; i++ {
			turns = append(turns, emptyPausedTurn())
		}
		h := build(t, turns, func(c *Config) {
			c.MaxSteps = 20
			c.EndOfTurnCheck = true
		})
		registerWriteTool(t, h)

		var sawFinal bool
		if _, err := OnCheck(h.bus, func(_ context.Context, ev *TurnStopping) error {
			sawFinal = ev.Final
			ev.Verdict = SensorFailed
			ev.Inject = "fix build"
			return nil
		}); err != nil {
			t.Fatalf("OnCheck: %v", err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("edit a.go"))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if out.Steps != maxPauses+2 {
			t.Errorf("Steps = %d, want %d", out.Steps, maxPauses+2)
		}
		if out.StopReason != llm.StopPause {
			t.Errorf("StopReason = %q, want %q", out.StopReason, llm.StopPause)
		}
		if out.FinalEmpty {
			t.Errorf("FinalEmpty = true, want false")
		}
		if out.Bounces != 0 {
			t.Errorf("Bounces = %d, want 0", out.Bounces)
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
		assertNoHarnessMessages(t, h.log)
	})

	t.Run("markCheckpointMissed fallback when finalCheck does not run", func(t *testing.T) {
		turns := make([]replay.Turn, 0, maxPauses+4)
		turns = append(turns, toolTurn("call-1", "write", `{"path":"a.go"}`))
		for i := 0; i < maxPauses+3; i++ {
			turns = append(turns, emptyPausedTurn())
		}
		h := build(t, turns, func(c *Config) {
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
		if out.Steps != maxPauses+2 {
			t.Errorf("Steps = %d, want %d", out.Steps, maxPauses+2)
		}
		if out.StopReason != llm.StopPause {
			t.Errorf("StopReason = %q, want %q", out.StopReason, llm.StopPause)
		}
		if out.FinalEmpty {
			t.Errorf("FinalEmpty = true, want false")
		}
		if out.Bounces != 0 {
			t.Errorf("Bounces = %d, want 0", out.Bounces)
		}
		if !out.Mutated {
			t.Fatal("Mutated = false, want true")
		}
		if out.Sensor != SensorInterrupted {
			t.Errorf("Sensor = %q, want %q", out.Sensor, SensorInterrupted)
		}
		assertNoHarnessMessages(t, h.log)
	})
}
