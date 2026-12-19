package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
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

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The turn stops on the maxMalformedRetries-th consecutive malformed-only
	// step: the earlier ones are retried, the last is recorded and ends the turn.
	if out.Steps != maxMalformedRetries {
		t.Errorf("Steps = %d, want %d", out.Steps, maxMalformedRetries)
	}
	if out.Malformed != maxMalformedRetries {
		t.Errorf("Malformed = %d, want %d", out.Malformed, maxMalformedRetries)
	}
	if out.TruncatedBySteps {
		t.Error("TruncatedBySteps = true, want false")
	}
	if !out.MalformedExhausted {
		t.Error("MalformedExhausted = false, want true")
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
	if malformedEvents != maxMalformedRetries {
		t.Errorf("MalformedToolCall events = %d, want %d", malformedEvents, maxMalformedRetries)
	}
	if retryMsgs != maxMalformedRetries-1 {
		t.Errorf("malformed retry UserMessage count = %d, want %d (no retry prompt on the exhausted step)", retryMsgs, maxMalformedRetries-1)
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
// isNullResponse/retryNullResponse and counts directly against the malformed streak.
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
	if out.Steps != maxMalformedRetries {
		t.Errorf("Steps = %d, want %d", out.Steps, maxMalformedRetries)
	}
	if out.Malformed != maxMalformedRetries {
		t.Errorf("Malformed = %d, want %d", out.Malformed, maxMalformedRetries)
	}
	if !out.MalformedExhausted {
		t.Error("MalformedExhausted = false, want true")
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

// nonReplayableProvider wraps a replay.Provider and reports that reasoning
// blocks are never replayable, matching local adapters so PrepareHistoryFor
// strips reasoning-only assistant turns.
type nonReplayableProvider struct {
	*replay.Provider
}

func (nonReplayableProvider) ReplayableOn(string, string) bool { return false }

// TestReportMalformedRecordsBoundedAssistantPlaceholder verifies that a
// malformed-only turn (both empty and reasoning-only) logs a bounded
// OriginHarness AssistantMessage before the OriginHarness UserMessage, keeps
// alternating user/assistant/user roles through PrepareHistoryFor, and passes
// session.AssertModelVisible.
func TestReportMalformedRecordsBoundedAssistantPlaceholder(t *testing.T) {
	hugeName := strings.Repeat("x", maxMalformedField+64)

	cases := []struct {
		name     string
		turn     replay.Turn
		wantName string
		wantCut  bool
	}{
		{
			name: "empty content",
			turn: replay.Turn{
				Message:    llm.Message{Role: llm.RoleAssistant},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
				Malformed:  []llm.MalformedCall{{ID: "c1", Name: "write_file", Reason: "truncated json"}},
			},
			wantName: "write_file",
		},
		{
			name: "reasoning-only content",
			turn: replay.Turn{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.ReasoningBlock{Text: "let me call a tool"}},
					Provenance: &llm.AssistantProvenance{
						Provider: "replay",
						Model:    "test-model",
					},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5, ReasoningTokens: 4},
				Malformed:  []llm.MalformedCall{{ID: "c2", Name: "read_file", Reason: "bad args"}},
			},
			wantName: "read_file",
		},
		{
			name: "oversized tool name is bounded",
			turn: replay.Turn{
				Message:    llm.Message{Role: llm.RoleAssistant},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
				Malformed:  []llm.MalformedCall{{ID: "c3", Name: hugeName, Reason: "bad args"}},
			},
			wantCut: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{
				tc.turn,
				textTurn("recovered"),
			}, func(c *Config) {
				c.Provider = nonReplayableProvider{Provider: c.Provider.(*replay.Provider)}
				c.AssertInvariant = true
			})

			out, err := h.loop.Run(context.Background(), userMsg("do it"))
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			if out.Final.Text() != "recovered" {
				t.Fatalf("Final = %q, want recovered", out.Final.Text())
			}

			var placeholderSeq, feedbackSeq int
			var placeholderText string
			for _, e := range h.log.Events() {
				switch e.Type {
				case session.AssistantMessage:
					var data session.MessageData
					if err := json.Unmarshal(e.Data, &data); err != nil {
						t.Fatal(err)
					}
					if data.Origin == session.OriginHarness {
						placeholderSeq = e.Seq
						placeholderText = data.Message.Text()
					}
				case session.UserMessage:
					var data session.MessageData
					if err := json.Unmarshal(e.Data, &data); err != nil {
						t.Fatal(err)
					}
					if data.Origin == session.OriginHarness && strings.Contains(data.Message.Text(), "could not read") {
						feedbackSeq = e.Seq
					}
				}
			}
			if placeholderSeq == 0 {
				t.Fatal("expected an OriginHarness AssistantMessage placeholder in the log")
			}
			if feedbackSeq == 0 || placeholderSeq >= feedbackSeq {
				t.Fatalf("expected placeholder (seq %d) before harness UserMessage (seq %d)", placeholderSeq, feedbackSeq)
			}
			if tc.wantName != "" && !strings.Contains(placeholderText, tc.wantName) {
				t.Errorf("placeholder %q does not name malformed tool %q", placeholderText, tc.wantName)
			}
			if tc.wantCut {
				if !strings.Contains(placeholderText, "… (truncated)") {
					t.Errorf("oversized placeholder was not truncated with boundField: %q", placeholderText)
				}
				if len([]rune(placeholderText)) > maxMalformedField+64 {
					t.Errorf("placeholder length = %d runes, expected bounded", len([]rune(placeholderText)))
				}
			}

			reqs := h.provider.Requests()
			if len(reqs) != 2 {
				t.Fatalf("requests = %d, want 2", len(reqs))
			}
			retryMsgs := reqs[1].Messages
			if len(retryMsgs) != 3 ||
				retryMsgs[0].Role != llm.RoleUser ||
				retryMsgs[1].Role != llm.RoleAssistant ||
				retryMsgs[2].Role != llm.RoleUser {
				t.Fatalf("retry request messages = %+v, want alternating user/assistant/user", retryMsgs)
			}
			if retryMsgs[1].Text() != placeholderText {
				t.Errorf("retry assistant message = %q, want placeholder %q", retryMsgs[1].Text(), placeholderText)
			}
			if err := session.AssertModelVisible(h.log, retryMsgs); err != nil {
				t.Fatalf("AssertModelVisible failed on retry request: %v", err)
			}
		})
	}
}

// TestReportMalformedSkipsPlaceholderWhenSendableContentPresent verifies that
// no harness-origin AssistantMessage placeholder is appended when the response
// already carries sendable non-reasoning text or a valid tool call.
func TestReportMalformedSkipsPlaceholderWhenSendableContentPresent(t *testing.T) {
	cases := []struct {
		name string
		turn replay.Turn
	}{
		{
			name: "sendable prose plus malformed call",
			turn: replay.Turn{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "Trying to call echo now."}},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 10},
				Malformed:  []llm.MalformedCall{{ID: "c1", Name: "echo", Reason: "bad json"}},
			},
		},
		{
			name: "valid tool call plus malformed call",
			turn: replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "ok1", Name: "echo", Arguments: json.RawMessage(`{"v":1}`)},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 10},
				Malformed:  []llm.MalformedCall{{ID: "c2", Name: "echo", Reason: "bad json"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{
				tc.turn,
				textTurn("done"),
			}, func(c *Config) {
				c.AssertInvariant = true
			})
			registerEcho(t, h)

			if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			for _, e := range h.log.Events() {
				if e.Type != session.AssistantMessage {
					continue
				}
				var data session.MessageData
				if err := json.Unmarshal(e.Data, &data); err != nil {
					t.Fatal(err)
				}
				if data.Origin == session.OriginHarness {
					t.Fatalf("unexpected OriginHarness AssistantMessage placeholder when sendable content existed: %q", data.Message.Text())
				}
			}
		})
	}
}

// TestRepeatedSchemaValidationErrorsTriggerMalformedRecovery verifies that
// repeated unrecoverable schema validation errors in Loop.runCall /
// dispatchSegment feed malformedCtrl.observe, triggering effort escalation,
// tool surface narrowing, and exhaustion recovery.
func TestRepeatedSchemaValidationErrorsTriggerMalformedRecovery(t *testing.T) {
	turns := make([]replay.Turn, 0, 8)
	for i := range 8 {
		turns = append(turns, toolTurn(
			"bad_"+string(rune('0'+i)),
			"strict_write",
			`{"path":null,"count":"not-a-number"}`,
		))
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort = "low"
		c.EffortCeiling = "high"
		c.MaxSteps = 12
		c.AssertInvariant = true
	})

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "strict_write",
			Description: "strict write tool",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"additionalProperties": false,
				"properties": {
					"path": {"type": "string"},
					"count": {"type": "integer"}
				}
			}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			t.Error("handler must not execute on schema validation failure")
			return tools.Result{Text: "unexpected"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "extended_helper",
			Description: "extended tool to verify narrowing",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("write it"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Steps != maxMalformedRetries {
		t.Errorf("Steps = %d, want %d", out.Steps, maxMalformedRetries)
	}
	if !out.MalformedExhausted {
		t.Errorf("MalformedExhausted = false, want true")
	}
	if out.MalformedExhaustedReason != malformedReasonConsecutive {
		t.Errorf("MalformedExhaustedReason = %q, want %q", out.MalformedExhaustedReason, malformedReasonConsecutive)
	}
	if out.EffortRaised == 0 {
		t.Errorf("EffortRaised = 0, want > 0 on repeated schema validation errors")
	}
	if !out.ToolSurfaceNarrowed {
		t.Errorf("ToolSurfaceNarrowed = false, want true on repeated schema validation errors")
	}

	var sawNarrow, sawExhausted bool
	for _, e := range h.log.Events() {
		if e.Type != session.MalformedRecovery {
			continue
		}
		var data session.MalformedRecoveryData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatal(err)
		}
		switch data.Action {
		case malformedActionNarrow:
			sawNarrow = true
		case malformedActionExhausted:
			sawExhausted = true
		}
	}
	if !sawNarrow || !sawExhausted {
		t.Errorf("MalformedRecovery events: sawNarrow=%v sawExhausted=%v, want both true", sawNarrow, sawExhausted)
	}
}
