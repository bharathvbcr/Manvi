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

// TestRepeatedMalformedToolCallsStopAfterRetryCap verifies that repeated
// malformed-only responses stop retrying after maxMalformedRetries (3) instead
// of consuming the entire MaxSteps budget, and that the exhausted step still
// records MalformedToolCall, closes the step, and runs closeOrBounce.
func TestRepeatedMalformedToolCallsStopAfterRetryCap(t *testing.T) {
	turns := make([]replay.Turn, 0, 12)
	for range 12 {
		turns = append(turns, malformedTurn("devcouncil_write_file", "the arguments were cut off mid-value"))
	}
	h := build(t, turns, func(c *Config) {
		c.MaxSteps = 12
	})

	var checkRan bool
	if _, err := OnCheck(h.bus, func(_ context.Context, ev *TurnStopping) error {
		checkRan = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Steps != maxMalformedRetries+1 {
		t.Errorf("Steps = %d, want %d (3 retries + 1 final exhausted step)", out.Steps, maxMalformedRetries+1)
	}
	if out.Malformed != maxMalformedRetries+1 {
		t.Errorf("Malformed = %d, want %d", out.Malformed, maxMalformedRetries+1)
	}
	if out.TruncatedBySteps {
		t.Error("TruncatedBySteps = true, want false")
	}
	if !out.FinalTruncated && !out.FinalEmpty {
		t.Error("expected FinalTruncated or FinalEmpty on exhausted malformed turn")
	}
	if !checkRan {
		t.Error("end-of-turn check did not execute on malformed retry exhaustion")
	}

	var malformedEvents, retryMsgs, stepStarts, stepEnds int
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.MalformedToolCall:
			malformedEvents++
		case session.UserMessage:
			var data session.MessageData
			if err := json.Unmarshal(e.Data, &data); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(data.Message.Text(), "could not read") {
				retryMsgs++
			}
		case session.StepStart:
			stepStarts++
		case session.StepEnd:
			stepEnds++
		}
	}
	if malformedEvents != maxMalformedRetries+1 {
		t.Errorf("MalformedToolCall events = %d, want %d", malformedEvents, maxMalformedRetries+1)
	}
	if retryMsgs != maxMalformedRetries {
		t.Errorf("malformed retry UserMessage count = %d, want %d", retryMsgs, maxMalformedRetries)
	}
	if stepStarts != stepEnds {
		t.Errorf("unbalanced steps: StepStart=%d StepEnd=%d", stepStarts, stepEnds)
	}
}

// TestReportMalformedSetsOriginHarness verifies that every retry UserMessage
// written by reportMalformed carries OriginHarness and projects to
// ui.KindHarnessMessage in ui.Project.
func TestReportMalformedSetsOriginHarness(t *testing.T) {
	h := build(t, []replay.Turn{
		malformedTurn("echo", "bad json"),
		malformedTurn("echo", "bad json again"),
		textTurn("recovered"),
	}, nil)

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}

	var harnessMsgs int
	for _, e := range h.log.Events() {
		if e.Type != session.UserMessage {
			continue
		}
		var data session.MessageData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(data.Message.Text(), "could not read") {
			continue
		}
		harnessMsgs++
		if data.Origin != session.OriginHarness {
			t.Errorf("retry UserMessage Origin = %q, want %q", data.Origin, session.OriginHarness)
		}
		projected := ui.Project(e)
		if len(projected) != 1 || projected[0].Kind != ui.KindHarnessMessage {
			t.Errorf("ui.Project(retry) = %+v, want single event with Kind=%q", projected, ui.KindHarnessMessage)
		}
	}
	if harnessMsgs != 2 {
		t.Errorf("saw %d malformed retry messages, want 2", harnessMsgs)
	}
}

// TestZeroTokenMalformedResponseBypassesNullRetry verifies that a malformed-only
// response with zero output and reasoning tokens is not intercepted by
// isNullResponse/retryNullResponse and counts directly against malformedRetries.
func TestZeroTokenMalformedResponseBypassesNullRetry(t *testing.T) {
	zeroTokenMalformed := llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 0, ReasoningTokens: 0},
		Malformed:  []llm.MalformedCall{{ID: "call_0", Name: "echo", Reason: "unparseable arguments"}},
	}
	if isNullResponse(zeroTokenMalformed) {
		t.Fatal("isNullResponse returned true for a response with Malformed tool calls")
	}

	turn := replay.Turn{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 0, ReasoningTokens: 0},
		Malformed:  []llm.MalformedCall{{ID: "call_0", Name: "echo", Reason: "unparseable arguments"}},
	}
	turns := make([]replay.Turn, 0, 8)
	for range 8 {
		turns = append(turns, turn)
	}
	h := build(t, turns, func(c *Config) {
		c.MaxSteps = 12
	})

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Steps != maxMalformedRetries+1 {
		t.Errorf("Steps = %d, want %d", out.Steps, maxMalformedRetries+1)
	}
	if out.Malformed != maxMalformedRetries+1 {
		t.Errorf("Malformed = %d, want %d", out.Malformed, maxMalformedRetries+1)
	}
	if !out.FinalEmpty {
		t.Error("FinalEmpty = false, want true")
	}
	if out.TruncatedBySteps {
		t.Error("TruncatedBySteps = true, want false")
	}
	for _, e := range h.log.Events() {
		if e.Type == session.NullResponseRetried {
			t.Error("zero-token malformed response was retried as a null response")
		}
	}
}
