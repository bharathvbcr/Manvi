package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// A model that closes its thinking with a blank line before each call has said
// nothing between them: the steps are one run of work.
func TestBlankTextBetweenThoughtAndCallKeepsOneCapsule(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	for i := range 3 {
		id := fmt.Sprint(i)
		s.Append(ui.Event{Kind: ui.KindReasoning, Text: "Look at a file.\n"})
		s.Append(ui.Event{Kind: ui.KindText, Text: "\n\n"})
		s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", CallID: id, Arguments: json.RawMessage(`{"path":"a.go"}`)})
		s.Append(ui.Event{Kind: ui.KindToolResult, CallID: id, Text: "one\ntwo"})
	}
	frame := strings.Join(frameOf(s, unicodeDark(), 80, 24), "\n")
	if !strings.Contains(frame, "3 thoughts") || !strings.Contains(frame, "3 reads") {
		t.Fatalf("one run of work was split by blank text:\n%s", frame)
	}
}

func TestBlankTextIsKeptInsideAReplyAndWhenItIsQualified(t *testing.T) {
	s := NewScrollback()
	for _, text := range []string{"\n", "One.", "\n\n", "Two."} {
		s.Append(ui.Event{Kind: ui.KindText, Text: text})
	}
	entries := s.Entries()
	if len(entries) != 1 || entries[0].text() != "One.\n\nTwo." {
		t.Fatalf("a reply lost its own blank lines: %d entries, first %q", len(entries), entries[0].text())
	}
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "\n", Degraded: []string{"gate did not run"}})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "\n", IsError: true})
	if got := len(s.Entries()); got != 5 {
		t.Fatalf("%d entries, want 5: a check that could not run or an error was dropped with its blank text", got)
	}
}

func TestBlankTextAfterAThoughtIsNotWriting(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindReasoning, Text: "Look."})
	v.Apply(ui.Event{Kind: ui.KindText, Text: "\n\n"})
	if v.phase == phaseWriting || v.activity() == "Writing" {
		t.Errorf("blank text reads as a reply: phase %q, activity %q", v.phase, v.activity())
	}
	if e := v.Scroll.Entries()[0]; e.live {
		t.Error("the thought is still live after its text ended")
	}
}
