package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// malformedNoUsageTurn simulates a local inference server that omits SSE usage
// frames while returning an all-malformed tool call response.
func malformedNoUsageTurn(name, reason string) replay.Turn {
	return replay.Turn{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{},
		Malformed:  []llm.MalformedCall{{ID: "call_bad", Name: name, Reason: reason}},
	}
}

func isTextOnlyUserMsg(m llm.Message) bool {
	if m.Role != llm.RoleUser || len(m.Content) == 0 {
		return false
	}
	for _, b := range m.Content {
		if _, ok := b.(llm.TextBlock); !ok {
			return false
		}
	}
	return true
}

func assertStrictlyAlternatingRoles(t *testing.T, reqs []llm.Request) {
	t.Helper()
	for rIdx, req := range reqs {
		for i := 1; i < len(req.Messages); i++ {
			if isTextOnlyUserMsg(req.Messages[i-1]) && isTextOnlyUserMsg(req.Messages[i]) {
				t.Fatalf("request %d has consecutive text-only RoleUser messages at indices %d and %d: %+v",
					rIdx+1, i-1, i, req.Messages)
			}
		}
	}
}

// TestMalformedOnlyWithoutUsageBypassesNullResponse verifies that an
// all-malformed response with zero usage tokens is not swallowed by
// isNullResponse/retryNullResponse, logs session.MalformedToolCall on the first
// attempt, and sends strictly alternating coalesced history on retry.
func TestMalformedOnlyWithoutUsageBypassesNullResponse(t *testing.T) {
	if isNullResponse(llm.Response{
		Message:   llm.Message{Role: llm.RoleAssistant},
		Malformed: []llm.MalformedCall{{Name: "echo", Reason: "invalid json"}},
	}) {
		t.Fatal("isNullResponse must return false when Malformed is non-empty")
	}

	h := build(t, []replay.Turn{
		malformedNoUsageTurn("echo", "invalid json"),
		textTurn("recovered"),
	}, func(c *Config) {
		c.AssertInvariant = true
	})

	out, err := h.loop.Run(context.Background(), userMsg("run echo"))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Malformed != 1 {
		t.Fatalf("Malformed = %d, want 1", out.Malformed)
	}
	if out.MalformedExhausted {
		t.Fatal("MalformedExhausted should be false after recovery")
	}
	if out.Steps != 2 {
		t.Fatalf("Steps = %d, want 2 (no silent null-response retries)", out.Steps)
	}
	if out.Final.Text() != "recovered" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "recovered")
	}

	var malformedEvents int
	for _, e := range h.log.Events() {
		if e.Type == session.MalformedToolCall {
			malformedEvents++
		}
	}
	if malformedEvents != 1 {
		t.Fatalf("logged MalformedToolCall events = %d, want 1", malformedEvents)
	}

	reqs := h.provider.Requests()
	assertStrictlyAlternatingRoles(t, reqs)
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if len(reqs[1].Messages) != 1 || reqs[1].Messages[0].Role != llm.RoleUser || len(reqs[1].Messages[0].Content) != 2 {
		t.Fatalf("retry request should carry 1 coalesced user message with 2 blocks, got %+v", reqs[1].Messages)
	}
}

// TestReportMalformedSetsOriginHarnessAndProjectsAsHarnessMessage verifies that
// malformed recovery feedback is tagged OriginHarness and projected by ui.Project
// as KindHarnessMessage rather than an operator turn.
func TestReportMalformedSetsOriginHarnessAndProjectsAsHarnessMessage(t *testing.T) {
	h := build(t, []replay.Turn{
		malformedNoUsageTurn("write_file", "truncated arguments"),
		textTurn("done"),
	}, nil)

	if _, err := h.loop.Run(context.Background(), userMsg("write it")); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	var found bool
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
		found = true
		if data.Origin != session.OriginHarness {
			t.Fatalf("malformed recovery UserMessage Origin = %q, want %q", data.Origin, session.OriginHarness)
		}
		projected := ui.Project(e)
		if len(projected) != 1 || projected[0].Kind != ui.KindHarnessMessage {
			t.Fatalf("ui.Project(malformed recovery) = %+v, want single KindHarnessMessage", projected)
		}
	}
	if !found {
		t.Fatal("did not find malformed recovery UserMessage in session log")
	}
}

// TestConsecutiveMalformedStepsChargeStallEscalateAndExhaustDefaultCap verifies
// stall charging, NoProgressSteps, EffortCeiling escalation, strict alternation,
// and termination at the default MaxMalformedRetries (3).
func TestConsecutiveMalformedStepsChargeStallEscalateAndExhaustDefaultCap(t *testing.T) {
	turns := []replay.Turn{
		malformedNoUsageTurn("edit", "bad json 1"),
		malformedNoUsageTurn("edit", "bad json 2"),
		malformedNoUsageTurn("edit", "bad json 3"),
		textTurn("should never be reached"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort = "low"
		c.EffortCeiling = "high"
		c.MaxSteps = 100
		c.AssertInvariant = true
	})

	out, err := h.loop.Run(context.Background(), userMessage("fix the bug"))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !out.MalformedExhausted {
		t.Fatal("MalformedExhausted = false, want true")
	}
	if out.Steps != DefaultMaxMalformedRetries {
		t.Fatalf("Steps = %d, want %d", out.Steps, DefaultMaxMalformedRetries)
	}
	if out.Malformed != DefaultMaxMalformedRetries {
		t.Fatalf("Malformed = %d, want %d", out.Malformed, DefaultMaxMalformedRetries)
	}
	if out.NoProgressSteps != DefaultMaxMalformedRetries {
		t.Fatalf("NoProgressSteps = %d, want %d", out.NoProgressSteps, DefaultMaxMalformedRetries)
	}
	if wantBudget := DefaultMaxMalformedRetries * StallCost; out.BudgetSpent != wantBudget {
		t.Fatalf("BudgetSpent = %d, want %d (%d * StallCost)", out.BudgetSpent, wantBudget, DefaultMaxMalformedRetries)
	}

	gotEfforts := efforts(h)
	wantEfforts := []string{"low", "medium", "high"}
	if len(gotEfforts) != len(wantEfforts) {
		t.Fatalf("request efforts = %v, want %v", gotEfforts, wantEfforts)
	}
	for i := range wantEfforts {
		if gotEfforts[i] != wantEfforts[i] {
			t.Fatalf("request %d effort = %q, want %q (all: %v)", i+1, gotEfforts[i], wantEfforts[i], gotEfforts)
		}
	}
	if out.EffortFrom != "low" || out.EffortTo != "high" || out.EffortRaised != 2 {
		t.Fatalf("Outcome effort = %q -> %q raised %d, want low -> high raised 2",
			out.EffortFrom, out.EffortTo, out.EffortRaised)
	}

	assertStrictlyAlternatingRoles(t, h.provider.Requests())

	var malformedEvents, recoveryPrompts int
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.MalformedToolCall:
			malformedEvents++
		case session.UserMessage:
			var data session.MessageData
			if json.Unmarshal(e.Data, &data) == nil && data.Origin == session.OriginHarness {
				recoveryPrompts++
			}
		}
	}
	if malformedEvents != DefaultMaxMalformedRetries {
		t.Fatalf("MalformedToolCall events = %d, want %d", malformedEvents, DefaultMaxMalformedRetries)
	}
	// Only the non-exhausting steps append recovery feedback; the exhausting step terminates.
	if recoveryPrompts != DefaultMaxMalformedRetries-1 {
		t.Fatalf("harness recovery prompts = %d, want %d", recoveryPrompts, DefaultMaxMalformedRetries-1)
	}
}

// TestCustomMaxMalformedRetriesCapsAtConfiguredLimit verifies operator control
// via Config.MaxMalformedRetries (e.g. 2) with immediate effort escalation.
func TestCustomMaxMalformedRetriesCapsAtConfiguredLimit(t *testing.T) {
	turns := []replay.Turn{
		malformedNoUsageTurn("edit", "bad json 1"),
		malformedNoUsageTurn("edit", "bad json 2"),
		malformedNoUsageTurn("edit", "bad json 3"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort = "low"
		c.EffortCeiling = "high"
		c.MaxMalformedRetries = 2
		c.MaxSteps = 100
		c.AssertInvariant = true
	})

	out, err := h.loop.Run(context.Background(), userMessage("fix the bug"))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !out.MalformedExhausted {
		t.Fatal("MalformedExhausted = false, want true")
	}
	if out.Steps != 2 || out.Malformed != 2 || out.NoProgressSteps != 2 {
		t.Fatalf("Steps=%d Malformed=%d NoProgressSteps=%d, want all 2",
			out.Steps, out.Malformed, out.NoProgressSteps)
	}
	if out.BudgetSpent != 2*StallCost {
		t.Fatalf("BudgetSpent = %d, want %d", out.BudgetSpent, 2*StallCost)
	}
	gotEfforts := efforts(h)
	if len(gotEfforts) != 2 || gotEfforts[0] != "low" || gotEfforts[1] != "medium" {
		t.Fatalf("efforts = %v, want [low medium]", gotEfforts)
	}
	if out.EffortFrom != "low" || out.EffortTo != "medium" || out.EffortRaised != 1 {
		t.Fatalf("Outcome effort = %q -> %q raised %d, want low -> medium raised 1",
			out.EffortFrom, out.EffortTo, out.EffortRaised)
	}
}

// TestNonConsecutiveMalformedStepsResetCounter verifies that a valid tool step
// resets the consecutive malformed-only counter.
func TestNonConsecutiveMalformedStepsResetCounter(t *testing.T) {
	h := build(t, []replay.Turn{
		malformedNoUsageTurn("echo", "bad 1"),
		toolTurn("c1", "echo", `{"v":1}`),
		malformedNoUsageTurn("echo", "bad 2"),
		toolTurn("c2", "echo", `{"v":2}`),
		malformedNoUsageTurn("echo", "bad 3"),
		textTurn("all good"),
	}, func(c *Config) {
		c.MaxSteps = 100
		c.MaxMalformedRetries = 2
		c.AssertInvariant = true
	})
	registerEcho(t, h)

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.MalformedExhausted {
		t.Fatal("non-consecutive malformed steps should not exhaust MaxMalformedRetries")
	}
	if out.Malformed != 3 {
		t.Fatalf("Malformed = %d, want 3", out.Malformed)
	}
	if out.Final.Text() != "all good" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "all good")
	}
	assertStrictlyAlternatingRoles(t, h.provider.Requests())
}

func TestNegativeMaxMalformedRetriesIsRejected(t *testing.T) {
	b := bus.New()
	provider := replay.New(replay.Fixture{Provider: "replay", Capabilities: []llm.Capability{caps("test-model")}})
	_, err := NewLoop(Config{
		Provider:            provider,
		Model:               "test-model",
		MaxSteps:            10,
		MaxMalformedRetries: -1,
	}, b, session.NewLog(), tools.NewRegistry(b))
	if err == nil {
		t.Fatal("expected NewLoop to reject negative MaxMalformedRetries")
	}
}
