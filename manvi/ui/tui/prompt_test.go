package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestBackspaceOverAMultiByteCharacter(t *testing.T) {
	// Editing on a string rather than runes deletes half a character here, and
	// the buffer becomes invalid UTF-8 from that point on.
	p := NewPrompt()
	p.SetValue("héllo漢")
	p.Backspace()
	if got := p.Value(); got != "héllo" {
		t.Fatalf("got %q", got)
	}
	p.Backspace()
	p.Backspace()
	if got := p.Value(); got != "hél" {
		t.Fatalf("got %q", got)
	}
}

func TestWordMotionAndDeletion(t *testing.T) {
	p := NewPrompt()
	p.SetValue("fix the broken parser")
	p.DeleteWord()
	if got := p.Value(); got != "fix the broken " {
		t.Fatalf("ctrl+w left %q", got)
	}
	p.MoveWordLeft()
	p.MoveWordLeft()
	p.DeleteToEnd()
	if got := p.Value(); got != "fix " {
		t.Fatalf("ctrl+k left %q", got)
	}
}

func TestDeleteToStartIsLineScopedNotBufferScoped(t *testing.T) {
	p := NewPrompt()
	p.SetValue("first line\nsecond line")
	p.MoveBufferEnd()
	p.DeleteToStart()
	if got := p.Value(); got != "first line\n" {
		t.Fatalf("ctrl+u crossed the line boundary: %q", got)
	}
}

func TestHistoryRestoresTheDraft(t *testing.T) {
	// Walking off the end of history must restore what was being typed, not
	// clear it.
	p := NewPrompt()
	p.SetValue("first")
	p.Submit()
	p.SetValue("second")
	p.Submit()

	p.SetValue("a draft in progress")
	p.HistoryPrev()
	if got := p.Value(); got != "second" {
		t.Fatalf("got %q", got)
	}
	p.HistoryPrev()
	if got := p.Value(); got != "first" {
		t.Fatalf("got %q", got)
	}
	p.HistoryNext()
	p.HistoryNext()
	if got := p.Value(); got != "a draft in progress" {
		t.Fatalf("the draft was not restored: %q", got)
	}
}

func TestHistorySkipsConsecutiveDuplicates(t *testing.T) {
	p := NewPrompt()
	for i := 0; i < 5; i++ {
		p.SetValue("retry")
		p.Submit()
	}
	if got := len(p.History()); got != 1 {
		t.Fatalf("history holds %d entries, want 1", got)
	}
}

func TestTriggerDetection(t *testing.T) {
	cases := []struct {
		text string
		kind rune
		want string
	}{
		{"/", '/', ""},
		{"/che", '/', "che"},
		{"/check src", 0, ""},          // a space ends the command name
		{"edit src/main.go", 0, ""},    // a slash inside a path is not a trigger
		{"see @src/ma", '@', "src/ma"}, // a file reference
		{"mail@example.com", 0, ""},    // an address is not a file reference
		{"@top", '@', "top"},           // at the start of the buffer
	}
	for _, c := range cases {
		p := NewPrompt()
		p.SetValue(c.text)
		got := p.ActiveTrigger()
		if got.Kind != c.kind || got.Query != c.want {
			t.Errorf("%q: trigger = %q/%q, want %q/%q", c.text,
				string(got.Kind), got.Query, string(c.kind), c.want)
		}
	}
}

func TestActiveTriggerAtCursorZero(t *testing.T) {
	cases := []struct {
		text          string
		wantAfterStep Trigger
	}{
		{"/", Trigger{Kind: '/', Query: "", Start: 0}},
		{"/check", Trigger{Kind: '/', Query: "", Start: 0}},
		{"/etc/hosts", Trigger{Kind: '/', Query: "", Start: 0}},
		{"/check\nnext", Trigger{Kind: '/', Query: "", Start: 0}},
		{"@top", Trigger{Kind: '@', Query: "", Start: 0}},
	}
	for _, c := range cases {
		t.Run(c.text, func(t *testing.T) {
			p := NewPrompt()
			p.SetValue(c.text)
			p.SetCursor(0)
			if got := p.ActiveTrigger(); got != (Trigger{}) {
				t.Fatalf("at cursor 0: ActiveTrigger() = %+v, want zero Trigger", got)
			}
			p.MoveRight()
			if got := p.ActiveTrigger(); got != c.wantAfterStep {
				t.Fatalf("at cursor 1: ActiveTrigger() = %+v, want %+v", got, c.wantAfterStep)
			}
		})
	}

	t.Run("out-of-range cursor", func(t *testing.T) {
		p := &Prompt{runes: []rune("/check"), cursor: 99}
		if got := p.ActiveTrigger(); got != (Trigger{}) {
			t.Fatalf("out-of-range cursor: ActiveTrigger() = %+v, want zero Trigger", got)
		}
		p.cursor = -1
		if got := p.ActiveTrigger(); got != (Trigger{}) {
			t.Fatalf("negative cursor: ActiveTrigger() = %+v, want zero Trigger", got)
		}
	})
}

func TestApplyCompletionReplacesOnlyTheTrigger(t *testing.T) {
	p := NewPrompt()
	p.SetValue("look at @src/ma")
	trigger := p.ActiveTrigger()
	p.ApplyCompletion(trigger, "src/main.go")
	if got := p.Value(); got != "look at @src/main.go " {
		t.Fatalf("got %q", got)
	}
}

func TestLayoutWrapsAndTracksTheCaret(t *testing.T) {
	p := NewPrompt()
	p.SetValue(strings.Repeat("a", 25))
	lines, row, col := p.layout(10)
	if len(lines) != 3 {
		t.Fatalf("%d lines, want 3", len(lines))
	}
	if row != 2 || col != 5 {
		t.Fatalf("caret at %d,%d, want 2,5", row, col)
	}
	for i, l := range lines {
		if len(l) > 10 {
			t.Fatalf("line %d is %q", i, l)
		}
	}
}

func TestLayoutCountsColumnsNotRunes(t *testing.T) {
	// A composer sized by rune count overflows its box with CJK text, and the
	// overflow wraps in the terminal rather than in the layout.
	p := NewPrompt()
	p.SetValue(strings.Repeat("漢", 8))
	lines, _, _ := p.layout(10)
	if len(lines) != 2 {
		t.Fatalf("%d lines, want 2 — eight wide runes are 16 columns", len(lines))
	}
}

func TestSubmitTrimsAndClears(t *testing.T) {
	p := NewPrompt()
	p.SetValue("  text with trailing space   \n")
	if got := p.Submit(); got != "  text with trailing space" {
		t.Fatalf("got %q", got)
	}
	if !p.Empty() {
		t.Fatal("submit did not clear the buffer")
	}
	if got := p.Submit(); got != "" {
		t.Fatalf("submitting an empty prompt returned %q", got)
	}
}

func TestWrappedDraftCaretAndHistory(t *testing.T) {
	a, _ := newTestApp()
	p := currentView(t, a).Prompt
	p.SetValue("older")
	p.Submit()
	drawAt(a, 48, 16)
	width := currentView(t, a).promptRect.W
	draft := strings.Repeat("a", width) + "新b"
	p.SetValue(draft)
	drawAt(a, 48, 16)
	key(a, "up")
	if p.Value() != draft || p.cursor != 3 {
		t.Fatalf("Up took history or lost screen column: %q at %d", p.Value(), p.cursor)
	}
	key(a, "down")
	if p.cursor != width+2 {
		t.Error("Down did not return to the end")
	}
	p.SetCursor(width)
	_, row, col := p.layout(width)
	if row != 1 || col != 0 {
		t.Errorf("wrap caret at %d,%d", row, col)
	}
	p.SetValue(strings.Repeat("x", width))
	_, row, col = p.layout(width)
	if row != 1 || col != 0 {
		t.Errorf("full line obscures final character at %d,%d", row, col)
	}
}

func TestPromptDrawEmptyUnfocusedSuppressesCaret(t *testing.T) {
	p := NewPrompt()
	buf := render.NewBuffer(40, 3)
	rect := render.Rect{X: 2, Y: 1, W: 30, H: 1}
	th := Dark()

	unfocusedCaret := p.Draw(buf, rect, th, false)
	if !unfocusedCaret.Empty() {
		t.Fatalf("empty unfocused Prompt.Draw returned non-empty caret %+v, want empty", unfocusedCaret)
	}
	if !strings.Contains(bufferString(buf), p.Placeholder) {
		t.Fatalf("empty unfocused Prompt.Draw omitted placeholder %q", p.Placeholder)
	}

	focusedCaret := p.Draw(buf, rect, th, true)
	wantFocused := render.Rect{X: rect.X, Y: rect.Y, W: 1, H: 1}
	if focusedCaret != wantFocused {
		t.Fatalf("empty focused Prompt.Draw returned caret %+v, want %+v", focusedCaret, wantFocused)
	}
}
