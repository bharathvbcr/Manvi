package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestValidateContinuationChecksThoughtSummaries(t *testing.T) {
	const secret = "super-secret-token-42"

	thoughtStep := json.RawMessage(`{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"reasoning with ` + secret + `"}]}`)
	outputStep := json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`)

	matching := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "reasoning with " + secret},
			llm.TextBlock{Text: "ok"},
		},
	}
	if err := validateContinuation(matching, []json.RawMessage{thoughtStep, outputStep}); err != nil {
		t.Fatalf("matching thought summary was rejected: %v", err)
	}

	// Mismatched summary (e.g. edited/scrubbed reasoning text with stale replay_state).
	mismatched := llm.Message{
		Role: llm.RoleAssistant,
		Provenance: &llm.AssistantProvenance{
			Provider: Name,
			Model:    "gemini-3.7-flash",
			ReplayState: mustMarshalJSON(t, replayState{
				Version: 2,
				Steps:   []json.RawMessage{thoughtStep, outputStep},
			}),
		},
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "reasoning with [REDACTED]"},
			llm.TextBlock{Text: "ok"},
		},
	}
	_, err := toWireInputShaped(mismatched, historyShape([]llm.Message{mismatched}))
	if err == nil {
		t.Fatal("toWireInputShaped accepted a mismatched StepThought summary")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("diagnostic leaked secret payload: %v", err)
	}

	// Missing ReasoningBlock when StepThought carries a summary.
	missingReasoning := llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
	}
	if err := validateContinuation(missingReasoning, []json.RawMessage{thoughtStep, outputStep}); err == nil {
		t.Fatal("validateContinuation accepted a StepThought summary with no ReasoningBlock")
	} else if strings.Contains(err.Error(), secret) {
		t.Fatalf("diagnostic leaked secret payload: %v", err)
	}
}

func TestValidateContinuationRejectsUnknownNonTextContentBlocks(t *testing.T) {
	const secret = "non-text-secret-payload"
	msg := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "plan"},
			llm.TextBlock{Text: "ok"},
		},
	}

	cases := []struct {
		name     string
		steps    []json.RawMessage
		wantType string
	}{
		{
			name: "non-text block in model_output content",
			steps: []json.RawMessage{
				json.RawMessage(`{"type":"thought","summary":[{"type":"text","text":"plan"}]}`),
				json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"},{"type":"executable_code","text":"` + secret + `"}]}`),
			},
			wantType: "executable_code",
		},
		{
			name: "image block in model_output content",
			steps: []json.RawMessage{
				json.RawMessage(`{"type":"thought","summary":[{"type":"text","text":"plan"}]}`),
				json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"},{"type":"image","mime_type":"image/png","data":"AQID"}]}`),
			},
			wantType: "image",
		},
		{
			name: "non-text block in thought summary",
			steps: []json.RawMessage{
				json.RawMessage(`{"type":"thought","summary":[{"type":"text","text":"plan"},{"type":"audio","text":"` + secret + `"}]}`),
				json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`),
			},
			wantType: "audio",
		},
		{
			name: "empty type in model_output content",
			steps: []json.RawMessage{
				json.RawMessage(`{"type":"thought","summary":[{"type":"text","text":"plan"}]}`),
				json.RawMessage(`{"type":"model_output","content":[{"type":"","text":"` + secret + `"}]}`),
			},
			wantType: `""`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateContinuation(msg, tc.steps)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("diagnostic leaked payload: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantType) {
				t.Fatalf("err = %q, want it to name %s", err.Error(), tc.wantType)
			}
		})
	}
}

func TestScrubbedGeminiSessionEvictsReplayStateAndResumesDegraded(t *testing.T) {
	const secret = "sk-live-secret-999"
	scrub := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }

	thoughtStream := `event: step.start
data: {"index":0,"step":{"type":"thought"},"event_type":"step.start"}

event: step.delta
data: {"index":0,"delta":{"type":"thought","thought":"checking token ` + secret + `"},"event_type":"step.delta"}

event: step.delta
data: {"index":0,"delta":{"type":"thought_signature","signature":"SIG-SECRET-TURN"},"event_type":"step.delta"}

event: step.stop
data: {"index":0,"event_type":"step.stop"}

event: step.start
data: {"index":1,"step":{"type":"model_output"},"event_type":"step.start"}

event: step.delta
data: {"index":1,"delta":{"type":"text","text":"done"},"event_type":"step.delta"}

event: step.stop
data: {"index":1,"event_type":"step.stop"}

event: interaction.completed
data: {"interaction":{"status":"completed"},"event_type":"interaction.completed"}

event: done
data: [DONE]

`
	a, _ := adapterFor(t, thoughtStream)
	s, err := a.Stream(adaptertest.Ctx(), request())
	if err != nil {
		t.Fatal(err)
	}
	_, resp, err := adaptertest.Drain(s)
	if err != nil {
		t.Fatal(err)
	}
	// #221 keeps human-readable thought summaries only in the neutral
	// llm.ReasoningBlock (where the scrubber can see them) and strips them from
	// opaque replay_state, which keeps the thought signature. The scrubber
	// therefore rewrites this message through its reasoning text, and #237's
	// eviction must drop replay_state (signature included) on that rewrite.
	if !strings.Contains(reasoningText(resp.Message), secret) {
		t.Fatalf("expected neutral reasoning to carry thought summary with secret: %+v", resp.Message.Content)
	}
	if len(resp.Message.Provenance.ReplayState) == 0 || !strings.Contains(string(resp.Message.Provenance.ReplayState), "SIG-SECRET-TURN") {
		t.Fatalf("expected raw Gemini replay_state to carry the thought signature: %s", resp.Message.Provenance.ReplayState)
	}
	if strings.Contains(string(resp.Message.Provenance.ReplayState), secret) {
		t.Fatalf("raw Gemini replay_state duplicated the readable thought summary: %s", resp.Message.Provenance.ReplayState)
	}

	verifyResumes := func(t *testing.T, log *session.Log) {
		t.Helper()
		for _, ev := range log.Events() {
			if strings.Contains(string(ev.Data), secret) {
				t.Fatalf("secret persisted in Events(): %s", ev.Data)
			}
			if ev.Type == session.AssistantMessage && strings.Contains(string(ev.Data), `"replay_state"`) {
				t.Fatalf("replay_state persisted on scrubbed AssistantMessage: %s", ev.Data)
			}
		}
		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		req := request()
		req.Messages = append(msgs, llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}},
		})
		body, err := a.buildRequest(req)
		if err != nil {
			t.Fatalf("resuming scrubbed session failed: %v", err)
		}
		wire, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), secret) {
			t.Fatalf("secret leaked onto wire on resume: %s", wire)
		}
		if !strings.Contains(string(wire), `"text":"done"`) {
			t.Fatalf("neutral assistant text missing from resumed request: %s", wire)
		}
	}

	t.Run("live Append", func(t *testing.T) {
		l := session.NewLog()
		l.SetScrubber(scrub)
		if _, err := l.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(session.AssistantMessage, session.MessageData{Message: resp.Message}); err != nil {
			t.Fatal(err)
		}
		verifyResumes(t, l)
	})

	t.Run("RestoreSensitiveLog", func(t *testing.T) {
		rawLog := session.NewLog()
		if _, err := rawLog.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rawLog.Append(session.AssistantMessage, session.MessageData{Message: resp.Message}); err != nil {
			t.Fatal(err)
		}
		restored, err := session.RestoreSensitiveLog(rawLog.Events(), scrub)
		if err != nil {
			t.Fatal(err)
		}
		verifyResumes(t, restored)
	})

	t.Run("unmodified turn keeps v2 replay fidelity", func(t *testing.T) {
		cleanAdapter, _ := adapterFor(t, liveStream)
		cs, err := cleanAdapter.Stream(adaptertest.Ctx(), request())
		if err != nil {
			t.Fatal(err)
		}
		_, cleanResp, err := adaptertest.Drain(cs)
		if err != nil {
			t.Fatal(err)
		}
		l := session.NewLog()
		l.SetScrubber(scrub)
		if _, err := l.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(session.AssistantMessage, session.MessageData{Message: cleanResp.Message}); err != nil {
			t.Fatal(err)
		}
		msgs, err := l.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if string(msgs[1].Provenance.ReplayState) != string(cleanResp.Message.Provenance.ReplayState) {
			t.Fatalf("clean replay_state changed:\n got %s\nwant %s", msgs[1].Provenance.ReplayState, cleanResp.Message.Provenance.ReplayState)
		}
		req := request()
		req.Messages = append(msgs, llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{llm.ToolResultBlock{
				ToolCallID: "call_1168334",
				Content:    []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
			}},
		})
		body, err := cleanAdapter.buildRequest(req)
		if err != nil {
			t.Fatalf("clean v2 replay failed: %v", err)
		}
		wire, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(wire), `"signature":"EuYBCuMBARFNMg"`) {
			t.Fatalf("clean v2 replay lost thought signature: %s", wire)
		}
	})
}

func mustMarshalJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
