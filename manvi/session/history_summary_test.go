package session

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestHistorySummaryValidation(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq: 0,
		Summary:    "summary",
	}); err == nil {
		t.Fatal("expected error for CoveredSeq <= 0")
	}
	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq: 2,
		Summary:    "   \n\t ",
	}); err == nil {
		t.Fatal("expected error for empty summary text")
	}
}

func TestHistorySummaryProjectionAndRestoreParity(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "initial request"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c1", Name: "Read", Arguments: []byte(`{"path":"a.go"}`)},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	res1, err := log.Append(ToolResult, ToolResultData{ToolCallID: "c1", Text: "contents of a.go"})
	if err != nil {
		t.Fatal(err)
	}
	// Compact c1 before summarizing so we also verify IgnoredCompactions does
	// not miscount compactions covered by the summary watermark.
	if _, err := log.Append(ToolResultCompacted, CompactionData{
		ToolCallID: "c1", ResultSeq: res1.Seq, Text: "short a.go", FromBytes: 16, ToBytes: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c2", Name: "Edit", Arguments: []byte(`{"path":"a.go"}`)},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ToolResult, ToolResultData{ToolCallID: "c2", Text: "edited a.go"}); err != nil {
		t.Fatal(err)
	}

	msgsBefore, seqsBefore, err := log.DeriveMessagesWithSeqs()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgsBefore) != 5 || len(seqsBefore) != 5 {
		t.Fatalf("got %d msgs / %d seqs, want 5", len(msgsBefore), len(seqsBefore))
	}
	// Watermark covers [User("initial request"), Asst(c1), ToolResult(c1)].
	coveredSeq := seqsBefore[2]
	if coveredSeq != res1.Seq {
		t.Fatalf("seqsBefore[2] = %d, want res1.Seq = %d", coveredSeq, res1.Seq)
	}

	summaryText := "[Conversation Summary — earlier exchanges condensed]\nRead a.go."
	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq:      coveredSeq,
		Summary:         summaryText,
		Prompt:          "Summarize earlier exchanges",
		Usage:           llm.Usage{InputTokens: 200, OutputTokens: 40},
		Provider:        "local",
		Model:           "qwen-small",
		CoveredMessages: 3,
	}); err != nil {
		t.Fatal(err)
	}

	derived, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(derived) != 3 {
		t.Fatalf("derived len = %d, want 3 (summary + c2 assistant + c2 result)", len(derived))
	}
	if derived[0].Role != llm.RoleUser || derived[0].Text() != summaryText {
		t.Fatalf("derived[0] = (%s, %q), want (user, %q)", derived[0].Role, derived[0].Text(), summaryText)
	}
	if calls := derived[1].ToolCalls(); len(calls) != 1 || calls[0].ID != "c2" {
		t.Fatalf("derived[1] tool calls = %+v, want c2", calls)
	}
	if err := AssertModelVisible(log, derived); err != nil {
		t.Fatalf("AssertModelVisible failed: %v", err)
	}
	if ignored, err := log.IgnoredCompactions(); err != nil || ignored != 0 {
		t.Fatalf("IgnoredCompactions = %d (err %v), want 0", ignored, err)
	}

	// RestoreLog must replay the HistorySummary identically.
	restored, err := RestoreLog(log.Events())
	if err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}
	restoredMsgs, err := restored.DeriveMessages()
	if err != nil {
		t.Fatalf("restored.DeriveMessages: %v", err)
	}
	if !reflect.DeepEqual(derived, restoredMsgs) {
		t.Fatalf("restored messages differ from live projection:\ngot:  %#v\nwant: %#v", restoredMsgs, derived)
	}
}

func TestHistorySummaryRollingSupersedesEarlierSummary(t *testing.T) {
	log := NewLog()
	appendMsg := func(role llm.Role, text string) int {
		typ := UserMessage
		if role == llm.RoleAssistant {
			typ = AssistantMessage
		}
		ev, err := log.Append(typ, MessageData{
			Message: llm.Message{Role: role, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return ev.Seq
	}

	appendMsg(llm.RoleUser, "turn 1")
	s2 := appendMsg(llm.RoleAssistant, "reply 1")
	appendMsg(llm.RoleUser, "turn 2")
	s4 := appendMsg(llm.RoleAssistant, "reply 2")
	appendMsg(llm.RoleUser, "turn 3")

	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq: s2,
		Summary:    "summary 1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq: s4,
		Summary:    "summary 2",
	}); err != nil {
		t.Fatal(err)
	}

	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2 (summary 2 + turn 3)", len(msgs))
	}
	if msgs[0].Text() != "summary 2" || msgs[1].Text() != "turn 3" {
		t.Fatalf("got [%q, %q], want [summary 2, turn 3]", msgs[0].Text(), msgs[1].Text())
	}
}

func TestHistorySummarySensitiveRestoreScrubsSummaryAndPrompt(t *testing.T) {
	const secret = "SECRET-TOKEN-XYZ"
	log := NewLog()
	ev1, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq: ev1.Seq,
		Summary:    "found " + secret,
		Prompt:     "prompt with " + secret,
	}); err != nil {
		t.Fatal(err)
	}

	scrub := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }
	restored, err := RestoreSensitiveLog(log.Events(), scrub)
	if err != nil {
		t.Fatalf("RestoreSensitiveLog: %v", err)
	}
	msgs, err := restored.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(msgs[0].Text(), secret) {
		t.Fatalf("secret survived in projected summary: %q", msgs[0].Text())
	}
	for _, ev := range restored.Events() {
		if strings.Contains(string(ev.Data), secret) {
			t.Fatalf("secret survived in event %d (%s): %s", ev.Seq, ev.Type, ev.Data)
		}
	}
}

func TestHistorySummaryStripsStaleSignedReasoning(t *testing.T) {
	log := NewLog()
	ev1, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "task"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "signed thought", Signature: "sig-1"},
				llm.TextBlock{Text: "kept answer"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(HistorySummary, HistorySummaryData{
		CoveredSeq: ev1.Seq,
		Summary:    "condensed task",
	}); err != nil {
		t.Fatal(err)
	}

	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	stripped, n, err := log.StripStaleReasoning(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("StripStaleReasoning dropped %d blocks, want 1", n)
	}
	if len(stripped) != 2 || stripped[1].Text() != "kept answer" {
		t.Fatalf("unexpected stripped messages: %+v", stripped)
	}
}
