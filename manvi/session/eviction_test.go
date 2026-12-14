package session

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestHistoryEvictedDeterministicReplayAndRestore(t *testing.T) {
	log := NewLog()
	mustAppend := func(typ Type, payload any) Event {
		t.Helper()
		ev, err := log.Append(typ, payload)
		if err != nil {
			t.Fatalf("append %s: %v", typ, err)
		}
		return ev
	}

	mustAppend(TurnStart, nil)
	mustAppend(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "opening task"}}},
	})

	var firstEvictSeq, lastEvictSeq int
	for i := 1; i <= 5; i++ {
		id := llm.CallID(fmt.Sprintf("c%d", i))
		aEv := mustAppend(AssistantMessage, MessageData{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.ToolCallBlock{ID: id, Name: "Read", Arguments: []byte(`{}`)}},
			},
		})
		rEv := mustAppend(ToolResult, ToolResultData{
			ToolCallID: id,
			Text:       fmt.Sprintf("result %d", i),
		})
		if i == 1 {
			firstEvictSeq = aEv.Seq
		}
		if i == 3 {
			lastEvictSeq = rEv.Seq
		}
	}

	notice := "[earlier conversation omitted to fit the context window: 6 message(s) evicted]"
	mustAppend(HistoryEvicted, EvictionData{
		FromSeq:         firstEvictSeq,
		ThroughSeq:      lastEvictSeq,
		OmittedMessages: 6,
		Notice:          notice,
	})

	derived, err := log.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	// Expected: opening task + notice + exchange 4 (assistant+tool_result) + exchange 5 (assistant+tool_result) = 6 messages.
	if len(derived) != 6 {
		t.Fatalf("len(derived) = %d, want 6", len(derived))
	}
	if got := derived[0].Content[0].(llm.TextBlock).Text; got != "opening task" {
		t.Fatalf("derived[0] = %q, want opening task", got)
	}
	if derived[1].Role != llm.RoleUser || derived[1].Content[0].(llm.TextBlock).Text != notice {
		t.Fatalf("derived[1] = %+v, want user notice %q", derived[1], notice)
	}
	if got := derived[2].Content[0].(llm.ToolCallBlock).ID; got != "c4" {
		t.Fatalf("derived[2] call id = %q, want c4", got)
	}
	if got := derived[3].Content[0].(llm.ToolResultBlock).ToolCallID; got != "c4" {
		t.Fatalf("derived[3] result id = %q, want c4", got)
	}

	// Model-visible invariant must pass on the post-eviction slice.
	if err := AssertModelVisible(log, derived); err != nil {
		t.Fatalf("AssertModelVisible failed: %v", err)
	}

	// HoldsResults and ResultSeqs must reflect only non-evicted results (c4, c5).
	holds, err := log.HoldsResults(derived)
	if err != nil || !holds {
		t.Fatalf("HoldsResults = (%v, %v), want (true, nil)", holds, err)
	}
	if _, err := log.ResultSeqs([]llm.ResultKey{{ID: "c4", Occurrence: 1}, {ID: "c5", Occurrence: 1}}); err != nil {
		t.Fatalf("ResultSeqs for kept results failed: %v", err)
	}

	// RestoreLog + DeriveMessages must reproduce the exact post-eviction slice.
	restored, err := RestoreLog(log.Events())
	if err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}
	restoredMsgs, err := restored.DeriveMessages()
	if err != nil {
		t.Fatalf("restored.DeriveMessages: %v", err)
	}
	if !reflect.DeepEqual(derived, restoredMsgs) {
		t.Fatalf("restored messages differ from live projection:\nlive:     %+v\nrestored: %+v", derived, restoredMsgs)
	}
}

func TestHistoryEvictedExtendedRangeSupersedesEarlierNotice(t *testing.T) {
	log := NewLog()
	mustAppend := func(typ Type, payload any) Event {
		t.Helper()
		ev, err := log.Append(typ, payload)
		if err != nil {
			t.Fatalf("append %s: %v", typ, err)
		}
		return ev
	}

	mustAppend(TurnStart, nil)
	mustAppend(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "task"}}},
	})
	var seqs [4][2]int
	for i := 0; i < 4; i++ {
		id := llm.CallID(fmt.Sprintf("c%d", i+1))
		a := mustAppend(AssistantMessage, MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: id, Name: "Read", Arguments: []byte(`{}`)}}},
		})
		r := mustAppend(ToolResult, ToolResultData{ToolCallID: id, Text: fmt.Sprintf("r%d", i+1)})
		seqs[i] = [2]int{a.Seq, r.Seq}
	}

	// First eviction covers exchange 1.
	mustAppend(HistoryEvicted, EvictionData{
		FromSeq: seqs[0][0], ThroughSeq: seqs[0][1], OmittedMessages: 2,
		Notice: "[earlier conversation omitted to fit the context window: 2 message(s) evicted]",
	})
	// Second eviction widens range to cover exchanges 1..3.
	widerNotice := "[earlier conversation omitted to fit the context window: 6 message(s) evicted]"
	mustAppend(HistoryEvicted, EvictionData{
		FromSeq: seqs[0][0], ThroughSeq: seqs[2][1], OmittedMessages: 6,
		Notice: widerNotice,
	})

	derived, err := log.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	// Expect: task + 1 merged notice + exchange 4 (assistant + tool_result) = 4 messages.
	if len(derived) != 4 {
		t.Fatalf("len(derived) = %d, want 4", len(derived))
	}
	if got := derived[1].Content[0].(llm.TextBlock).Text; got != widerNotice {
		t.Fatalf("notice = %q, want %q", got, widerNotice)
	}
}

func TestHistoryEvictedValidationRejectsInvalidPayloads(t *testing.T) {
	log := NewLog()
	cases := []EvictionData{
		{FromSeq: 0, ThroughSeq: 5, OmittedMessages: 2, Notice: "n"},
		{FromSeq: 5, ThroughSeq: 3, OmittedMessages: 2, Notice: "n"},
		{FromSeq: 1, ThroughSeq: 3, OmittedMessages: 0, Notice: "n"},
		{FromSeq: 1, ThroughSeq: 3, OmittedMessages: 2, Notice: ""},
	}
	for _, tc := range cases {
		if _, err := log.Append(HistoryEvicted, tc); err == nil {
			t.Errorf("expected error for invalid eviction %+v, got nil", tc)
		}
	}
}
