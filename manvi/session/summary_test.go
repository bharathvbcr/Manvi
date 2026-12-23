package session

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func appendMessage(t *testing.T, l *Log, typ Type, blocks ...llm.ContentBlock) Event {
	t.Helper()
	role := llm.RoleUser
	if typ == AssistantMessage {
		role = llm.RoleAssistant
	}
	e, err := l.Append(typ, MessageData{Message: llm.Message{Role: role, Content: blocks}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func signed(sig string) llm.ContentBlock {
	return llm.ReasoningBlock{Text: "thought " + sig, Signature: sig}
}

// summarized is a two-message conversation replaced by a summary, and one
// exchange after it.
func summarized(t *testing.T) *Log {
	t.Helper()
	l := NewLog()
	mustAppend(t, l, TurnStart, nil)
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "old prompt"})
	last := appendMessage(t, l, AssistantMessage, signed("old"), llm.TextBlock{Text: "old answer"})
	mustAppend(t, l, TurnEnd, nil)
	mustAppend(t, l, TurnStart, nil)
	mustAppend(t, l, HistoryEvicted, EvictionData{
		FromSeq: 1, ThroughSeq: last.Seq, OmittedMessages: 2, Notice: "THE SUMMARY", Summary: true,
	})
	mustAppend(t, l, TurnEnd, nil)
	mustAppend(t, l, TurnStart, nil)
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "new prompt"})
	appendMessage(t, l, AssistantMessage, signed("new"), llm.TextBlock{Text: "new answer"})
	mustAppend(t, l, TurnEnd, nil)
	return l
}

func messageTexts(t *testing.T, l *Log) string {
	t.Helper()
	msgs, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		out = append(out, m.Text())
	}
	return strings.Join(out, "|")
}

// TestReasoningSignedBehindASummaryIsKept: any other edit makes every later
// signed block stale. A summary replaces everything before it, so what follows
// was signed behind the summary and has to be replayed, live and after a resume.
func TestReasoningSignedBehindASummaryIsKept(t *testing.T) {
	live := summarized(t)
	restored, err := RestoreLog(live.Events())
	if err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]*Log{"live": live, "restored": restored} {
		if got, want := messageTexts(t, l), "THE SUMMARY|new prompt|new answer"; got != want {
			t.Fatalf("%s: history = %q, want %q", name, got, want)
		}
		msgs, err := l.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if _, drops, err := l.StripStale(msgs); err != nil || len(drops) != 0 {
			t.Errorf("%s: drops = %+v, err = %v; want the reasoning after the summary kept", name, drops, err)
		}
	}
}

// TestASummaryOutlivesTheTurnsItReplaced: retention drops whole turns off the
// front of a file, and a notice used to appear only where an evicted message
// still stood. The summary is the only copy of those turns.
func TestASummaryOutlivesTheTurnsItReplaced(t *testing.T) {
	events := summarized(t).Events()
	kept := events
	for i, e := range events {
		if e.Type == HistoryEvicted {
			kept = events[i-1:]
		}
	}
	for name, evs := range map[string][]Event{"with later turns": kept, "summary last": kept[:3]} {
		l, err := RestoreLog(evs)
		if err != nil {
			t.Fatal(err)
		}
		if got := messageTexts(t, l); !strings.HasPrefix(got, "THE SUMMARY") {
			t.Errorf("%s: history = %q, want it to open with the summary", name, got)
		}
	}
}

func TestASummaryMustCoverTheWholeConversation(t *testing.T) {
	l := NewLog()
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "a"})
	last := appendMessage(t, l, AssistantMessage, llm.TextBlock{Text: "b"})
	for _, data := range []EvictionData{
		{FromSeq: 2, ThroughSeq: last.Seq, OmittedMessages: 1, Notice: "s", Summary: true},
		{FromSeq: 1, ThroughSeq: last.Seq - 1, OmittedMessages: 1, Notice: "s", Summary: true},
	} {
		if _, err := l.Append(HistoryEvicted, data); err == nil {
			t.Errorf("summary over [%d,%d] was accepted with a message outside it", data.FromSeq, data.ThroughSeq)
		}
	}
	if got := messageTexts(t, l); got != "a|b" {
		t.Fatalf("a refused summary changed the history: %q", got)
	}
}

// TestASummarizedFrameResetsWhatTheModelWasTold: a notice that moved the model
// on to a new prompt goes with the messages around it, so the log must not go on
// counting it as delivered.
func TestASummarizedFrameResetsWhatTheModelWasTold(t *testing.T) {
	l := NewLog()
	mustAppend(t, l, WireFrame, FrameData{System: "first", Why: WhyOpened})
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "a"})
	mustAppend(t, l, WireNotice, NoticeData{Text: "now second", Prompt: "second", Offered: []string{"echo"}})
	last := appendMessage(t, l, AssistantMessage, llm.TextBlock{Text: "b"})
	if got := l.Wire(); got.Delivered != "second" || len(got.Told) != 1 {
		t.Fatalf("setup: wire = %+v", got)
	}
	mustAppend(t, l, HistoryEvicted, EvictionData{FromSeq: 1, ThroughSeq: last.Seq, OmittedMessages: 3, Notice: "s", Summary: true})
	mustAppend(t, l, WireFrame, FrameData{System: "third", Why: WhySummarized})
	restored, err := RestoreLog(l.Events())
	if err != nil {
		t.Fatal(err)
	}
	for name, log := range map[string]*Log{"live": l, "restored": restored} {
		if got := log.Wire(); got.Delivered != "third" || got.Told != nil || got.Frame == nil || got.Frame.System != "third" {
			t.Errorf("%s: wire = %+v, want the new frame's prompt and nothing told since", name, got)
		}
	}
}

// TestAPromptNothingAnsweredMayFollowASummary: an automatic summary runs with
// the next prompt already in the log. Nothing was signed behind it, so it stays
// where it is, live and after a resume.
func TestAPromptNothingAnsweredMayFollowASummary(t *testing.T) {
	l := NewLog()
	if got := l.SummaryBound(); got != 0 {
		t.Errorf("SummaryBound of an empty log = %d", got)
	}
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "a"})
	if got := l.SummaryBound(); got != 0 {
		t.Errorf("SummaryBound with only a prompt = %d, want 0", got)
	}
	last := appendMessage(t, l, AssistantMessage, signed("old"), llm.TextBlock{Text: "b"})
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "c"})
	if got := l.SummaryBound(); got != last.Seq {
		t.Fatalf("SummaryBound = %d, want the reply at %d", got, last.Seq)
	}
	mustAppend(t, l, HistoryEvicted, EvictionData{FromSeq: 1, ThroughSeq: last.Seq, OmittedMessages: 2, Notice: "s", Summary: true, Auto: true})
	appendMessage(t, l, AssistantMessage, signed("new"), llm.TextBlock{Text: "d"})
	restored, err := RestoreLog(l.Events())
	if err != nil {
		t.Fatal(err)
	}
	for name, log := range map[string]*Log{"live": l, "restored": restored} {
		if got := messageTexts(t, log); got != "s|c|d" {
			t.Errorf("%s: history = %q, want s|c|d", name, got)
		}
		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if _, drops, err := log.StripStale(msgs); err != nil || len(drops) != 0 {
			t.Errorf("%s: drops = %+v, err = %v", name, drops, err)
		}
	}
}

// TestASecretInASummaryIsScrubbedOnRestore: a summary is model-written text kept
// outside any message, and it can repeat what the conversation held.
func TestASecretInASummaryIsScrubbedOnRestore(t *testing.T) {
	const secret = "hunter2-very-secret-value"
	l := NewLog()
	appendMessage(t, l, UserMessage, llm.TextBlock{Text: "a"})
	last := appendMessage(t, l, AssistantMessage, llm.TextBlock{Text: "b"})
	mustAppend(t, l, HistoryEvicted, EvictionData{FromSeq: 1, ThroughSeq: last.Seq, OmittedMessages: 2, Notice: "the key is " + secret, Summary: true})
	restored, err := RestoreSensitiveLog(l.Events(), func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") })
	if err != nil {
		t.Fatal(err)
	}
	if got := messageTexts(t, restored); got != "the key is [REDACTED]" {
		t.Errorf("history = %q", got)
	}
}
