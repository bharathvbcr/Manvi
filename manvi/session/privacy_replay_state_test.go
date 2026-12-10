package session

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func replayStateRedactedMark(t *testing.T, ev Event) bool {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(ev.Data, &payload); err != nil {
		t.Fatal(err)
	}
	v, _ := payload["replay_state_redacted"].(bool)
	return v
}

func geminiReplayTurn(thought, text string, replay json.RawMessage) MessageData {
	var content []llm.ContentBlock
	if thought != "" {
		content = append(content, llm.ReasoningBlock{Text: thought})
	}
	if text != "" {
		content = append(content, llm.TextBlock{Text: text})
	}
	return MessageData{Message: llm.Message{
		Role:       llm.RoleAssistant,
		Provenance: &llm.AssistantProvenance{Provider: "gemini", Model: "gemini-3.7-flash", ReplayState: replay},
		Content:    content,
	}}
}

func TestScrubEvictsReplayStateWhenAssistantMessageChanges(t *testing.T) {
	replayWithSecret := json.RawMessage(`{"version":2,"steps":[{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"the password is hunter2"}]},{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`)

	cases := []struct {
		name string
		msg  MessageData
	}{
		{
			name: "secret in reasoning block",
			msg:  geminiReplayTurn("the password is hunter2", "ok", replayWithSecret),
		},
		{
			name: "secret in text block",
			msg:  geminiReplayTurn("clean thought", "token hunter2", replayWithSecret),
		},
		{
			name: "secret in tool call arguments value",
			msg: MessageData{Message: llm.Message{
				Role:       llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{Provider: "gemini", Model: "gemini-3.7-flash", ReplayState: replayWithSecret},
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "http", Arguments: json.RawMessage(`{"token":"hunter2"}`)},
				},
			}},
		},
		{
			name: "secret in tool call arguments key",
			msg: MessageData{Message: llm.Message{
				Role:       llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{Provider: "gemini", Model: "gemini-3.7-flash", ReplayState: replayWithSecret},
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "http", Arguments: json.RawMessage(`{"hunter2":1}`)},
				},
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := NewLog()
			l.SetScrubber(reasoningScrub)
			mustAppend(t, l, UserMessage, MessageData{Message: user("go")})
			mustAppend(t, l, AssistantMessage, tc.msg)

			events := l.Events()
			last := events[len(events)-1]
			if strings.Contains(string(last.Data), reasoningSecret) {
				t.Fatalf("secret persisted in Events(): %s", last.Data)
			}
			if strings.Contains(string(last.Data), "replay_state\"") {
				t.Fatalf("replay_state persisted in rewritten event: %s", last.Data)
			}
			if !replayStateRedactedMark(t, last) {
				t.Fatalf("replay_state_redacted not set on rewritten event: %s", last.Data)
			}

			msgs, err := l.DeriveMessages()
			if err != nil {
				t.Fatal(err)
			}
			if msgs[1].Provenance == nil || msgs[1].Provenance.Provider != "gemini" || msgs[1].Provenance.Model != "gemini-3.7-flash" {
				t.Fatalf("provenance metadata lost: %#v", msgs[1].Provenance)
			}
			if len(msgs[1].Provenance.ReplayState) != 0 {
				t.Fatalf("projected message retained replay_state: %s", msgs[1].Provenance.ReplayState)
			}
		})
	}
}

func TestScrubPreservesReplayStateWhenAssistantMessageUnchanged(t *testing.T) {
	opaque := json.RawMessage(`{"version":2,"steps":[{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"clean"}]},{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`)
	l := NewLog()
	l.SetScrubber(reasoningScrub)
	mustAppend(t, l, UserMessage, MessageData{Message: user("go")})
	mustAppend(t, l, AssistantMessage, geminiReplayTurn("clean", "ok", opaque))

	events := l.Events()
	last := events[len(events)-1]
	if replayStateRedactedMark(t, last) {
		t.Fatalf("replay_state_redacted set on unchanged event: %s", last.Data)
	}
	msgs, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if string(msgs[1].Provenance.ReplayState) != string(opaque) {
		t.Fatalf("unchanged replay_state = %s, want %s", msgs[1].Provenance.ReplayState, opaque)
	}
	public, err := l.PublicEvents()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(public[1].Data), "replay_state") {
		t.Fatalf("PublicEvents() did not omit replay_state: %s", public[1].Data)
	}
}

func TestRestoreSensitiveLogEvictsReplayStateOnEditAndLaterTurns(t *testing.T) {
	replaySecret := json.RawMessage(`{"version":2,"steps":[{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"pw hunter2"}]},{"type":"model_output","content":[{"type":"text","text":"a"}]}]}`)
	replayClean1 := json.RawMessage(`{"version":2,"steps":[{"type":"thought","signature":"SIG-1"},{"type":"model_output","content":[{"type":"text","text":"a"}]}]}`)
	replayClean2 := json.RawMessage(`{"version":2,"steps":[{"type":"thought","signature":"SIG-2"},{"type":"model_output","content":[{"type":"text","text":"b"}]}]}`)
	replayClean3 := json.RawMessage(`{"version":2,"steps":[{"type":"thought","signature":"SIG-3"},{"type":"model_output","content":[{"type":"text","text":"c"}]}]}`)

	call := MessageData{Message: llm.Message{
		Role:       llm.RoleAssistant,
		Provenance: &llm.AssistantProvenance{Provider: "gemini", Model: "gemini-3.7-flash", ReplayState: replayClean1},
		Content:    []llm.ContentBlock{llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{}`)}},
	}}

	for _, tc := range []struct {
		name        string
		journal     []any
		wantKept    []bool // whether replay_state is kept per assistant message
		wantRedMark []bool // replay_state_redacted per assistant event
	}{
		{
			name: "secret in reasoning evicts own and later replay_state",
			journal: []any{
				MessageData{Message: user("one")},
				geminiReplayTurn("pw hunter2", "a", replaySecret),
				MessageData{Message: user("two")},
				geminiReplayTurn("clean", "b", replayClean2),
			},
			wantKept:    []bool{false, false},
			wantRedMark: []bool{true, true},
		},
		{
			name: "secret in user message evicts all later replay_state",
			journal: []any{
				MessageData{Message: user("my pw is hunter2")},
				geminiReplayTurn("clean1", "a", replayClean1),
				MessageData{Message: user("two")},
				geminiReplayTurn("clean2", "b", replayClean2),
			},
			wantKept:    []bool{false, false},
			wantRedMark: []bool{true, true},
		},
		{
			name: "secret in tool result keeps earlier and evicts later replay_state",
			journal: []any{
				MessageData{Message: user("one")},
				call,
				ToolResultData{ToolCallID: "c1", Text: "found hunter2"},
				geminiReplayTurn("clean2", "b", replayClean2),
				MessageData{Message: user("two")},
				geminiReplayTurn("clean3", "c", replayClean3),
			},
			wantKept:    []bool{true, false, false},
			wantRedMark: []bool{false, true, true},
		},
		{
			name: "no rewrite keeps all replay_state intact",
			journal: []any{
				MessageData{Message: user("one")},
				geminiReplayTurn("clean1", "a", replayClean1),
				MessageData{Message: user("two")},
				geminiReplayTurn("clean2", "b", replayClean2),
			},
			wantKept:    []bool{true, true},
			wantRedMark: []bool{false, false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, err := RestoreSensitiveLog(journalOf(t, tc.journal...), reasoningScrub)
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := first.DeriveMessages()
			if err != nil {
				t.Fatal(err)
			}
			var gotKept []bool
			for _, m := range msgs {
				if m.Role == llm.RoleAssistant {
					gotKept = append(gotKept, m.Provenance != nil && len(m.Provenance.ReplayState) > 0)
				}
			}
			if !reflect.DeepEqual(gotKept, tc.wantKept) {
				t.Fatalf("replay_state kept per assistant turn = %v, want %v", gotKept, tc.wantKept)
			}
			var gotMarks []bool
			for _, ev := range first.Events() {
				if strings.Contains(string(ev.Data), reasoningSecret) {
					t.Fatalf("secret survived restore: %s", ev.Data)
				}
				if ev.Type == AssistantMessage {
					gotMarks = append(gotMarks, replayStateRedactedMark(t, ev))
				}
			}
			if !reflect.DeepEqual(gotMarks, tc.wantRedMark) {
				t.Fatalf("replay_state_redacted per assistant event = %v, want %v", gotMarks, tc.wantRedMark)
			}

			// Fixed-point check: restoring what RestoreSensitiveLog produced changes nothing.
			second, err := RestoreSensitiveLog(first.Events(), reasoningScrub)
			if err != nil {
				t.Fatal(err)
			}
			a, b := first.Events(), second.Events()
			for i := range a {
				if string(a[i].Data) != string(b[i].Data) {
					t.Fatalf("event %d not a fixed point:\n%s\n%s", i, a[i].Data, b[i].Data)
				}
			}
		})
	}
}
