package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// A bare "/" names nothing: Enter must not run the first row, which on a host
// whose first command mutates is the bug the slash Enter rule exists to stop.
func TestSlashEnterOnABareSlashRunsNothing(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/")
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatal("expected the dropdown to open on /")
	}
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/ + Enter ran %#v", effects)
	}
	if a.overlay == nil {
		t.Fatal("Enter on a bare / closed the dropdown; there is nothing to send, so it stays to pick from")
	}
}

// The mouse grammar is "a click on the highlighted row confirms it". Row 0 is
// highlighted by the filter, not by the operator, and the confirming click on
// it was refused as though nothing had been chosen.
func TestSlashDropdownClickOnTheAlreadyHighlightedRowAcceptsIt(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/use") // matched by summary only: pull is row 0
	drawAt(a, 100, 30)
	o := a.overlay
	if o == nil || o.Kind != OverlayComplete || o.Sel() != 0 {
		t.Fatalf("overlay = %+v", o)
	}
	want, _ := o.Selected()
	listRect := o.list.Rect()
	effects := a.Dispatch(ActionClick{X: listRect.X + 2, Y: listRect.Y, Button: 1})
	if got := commandName(t, effects); got != want.Value {
		t.Fatalf("the click on the highlighted row ran %q, want %q", got, want.Value)
	}
}

// An operator's command is not an agent step: the capsule already leaves it
// out, and the inspector's step list must agree with it.
func TestInspectorStepsLeaveOutOperatorCommands(t *testing.T) {
	v := NewAgentView("S1", "one")
	v.Apply(ui.Event{Kind: ui.KindTurnStart})
	v.Apply(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "agent-out"})
	v.Apply(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "/doctor", Text: "doctor-out"})
	ins := &Inspector{Tab: TabSteps}
	_, text := ins.CopyContent(v)
	if !strings.Contains(text, "agent-out") {
		t.Fatalf("the agent's own step is missing:\n%s", text)
	}
	if strings.Contains(text, "doctor-out") {
		t.Fatalf("the operator's /doctor is listed as an agent step:\n%s", text)
	}
}

// Moving the caret inside "/use" rebuilt the dropdown, and the row the
// operator had moved to was forgotten: Down, Left, Enter said "no command".
func TestSlashChoiceSurvivesACaretMove(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/use")
	key(a, "down")
	key(a, "left")
	key(a, "right")
	if got := commandName(t, key(a, "enter")); got != "push" {
		t.Fatalf("Down, Left, Right, Enter ran %q, want the chosen push", got)
	}
}

// Completing with the caret inside a word kept the rest of the word:
// "/pu|ll" completed to "/pull ll".
func TestCompletionInsideAWordReplacesTheWholeWord(t *testing.T) {
	p := NewPrompt()
	p.SetValue("/pull now")
	p.cursor = 3 // "/pu|ll now"
	p.ApplyCompletion(p.ActiveTrigger(), "pull")
	if got := p.Value(); got != "/pull now" && got != "/pull  now" {
		t.Fatalf("got %q, want the word replaced and what followed it kept", got)
	}
	p = NewPrompt()
	p.SetValue("see @src/ma.go")
	p.cursor = len([]rune("see @src/ma"))
	p.ApplyCompletion(p.ActiveTrigger(), "src/main.go")
	if got := p.Value(); got != "see @src/main.go " {
		t.Fatalf("got %q", got)
	}
}

// A completion at the end of a line keeps the line break after it.
func TestCompletionKeepsALineBreakAfterTheWord(t *testing.T) {
	p := NewPrompt()
	p.SetValue("see @src/ma\nnext line")
	p.cursor = len([]rune("see @src/ma"))
	p.ApplyCompletion(p.ActiveTrigger(), "src/main.go")
	if got := p.Value(); got != "see @src/main.go \nnext line" {
		t.Fatalf("got %q, want the line break kept", got)
	}
}

// A mistyped command stayed only in a hint that fades after a few seconds:
// the composer was cleared, so nothing said what had been typed.
func TestAnUnknownCommandStaysInTheComposer(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/nope now")
	a.overlay = nil
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("ran %#v", effects)
	}
	if got := mustCurrent(a).Prompt.Value(); got != "/nope now" {
		t.Fatalf("composer = %q, want the typed text kept", got)
	}
	if notice, _ := a.Notice(); !strings.Contains(notice, "no command /nope") {
		t.Fatalf("notice = %q", notice)
	}
}

func TestArgsAllOptional(t *testing.T) {
	for _, c := range []struct {
		args string
		want bool
	}{
		{"", true},
		{"[--all]", true},
		{"[--all] | set KEY VALUE", true},
		{"[list|acquire|release]", true},
		{"[cloud|local] [--model ID] [--base-url URL]", true},
		{"PATH [--task ID]", false},
		{"NAME", false},
		{"[a] REQUIRED", false},
		{"[a] | B", true},
	} {
		if got := argsAllOptional(c.args); got != c.want {
			t.Errorf("argsAllOptional(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// A command that printed and then failed now answers its row with a failed
// result; what it printed is still drawn in full, line by line.
func TestAFailedOperatorCommandStillShowsWhatItPrinted(t *testing.T) {
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "/doctor", Text: doctorOut, IsError: true})
	text := scrollbackText(s)
	for _, want := range []string{"doctor-line-1", "doctor-line-2", "doctor-line-3"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%s is missing from a failed command's output:\n%s", want, text)
		}
	}
}

// An error of several lines ran its lines together on the composer's frame:
// "exit status 1no git remotes found".
func TestAMultiLineErrorKeepsItsLinesApartOnTheComposerFrame(t *testing.T) {
	a := newSlashApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the slash app has no current view")
	}
	v.Apply(ui.Event{Kind: ui.KindError, Text: "issue report failed: exit status 1\nno git remotes found"})
	text := bufferText(drawAt(a, 100, 30))
	if strings.Contains(text, "1no git") {
		t.Fatalf("the error's lines ran together:\n%s", text)
	}
	if !strings.Contains(text, "no git remotes found") {
		t.Fatalf("the error's second line is missing:\n%s", text)
	}
}
