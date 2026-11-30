package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// The session view uses the terminal's whole width. With the Inspector closed
// and work capsules stacked (the interactive default), a wide terminal once
// got a centred ~104-column column and empty side margins that grew with the
// window. The margin is now a fixed breathing space, whatever the width, so
// every extra column the operator gives the terminal goes to the content.
func TestSessionViewFillsWideTerminal(t *testing.T) {
	th := Dark()
	chrome := -1
	for _, w := range []int{120, 140, 200, 320} {
		v := NewAgentView("s1", "test")
		v.Inspector.Open = false
		v.Scroll.StackWork = true
		buf := render.NewBuffer(w, 40)
		v.Draw(buf, render.Rect{X: 0, Y: 0, W: w, H: 40}, th, 0, nil, false)
		if v.promptRect.Empty() {
			t.Fatalf("width %d: composer not drawn", w)
		}
		c := w - v.promptRect.W
		if c > 12 {
			t.Fatalf("width %d: composer at x=%d w=%d leaves %d columns of margin; want at most 12",
				w, v.promptRect.X, v.promptRect.W, c)
		}
		if chrome >= 0 && c != chrome {
			t.Fatalf("width %d: margin %d differs from %d at a narrower width; it must not grow with the window", w, c, chrome)
		}
		chrome = c
	}
}

func spacingRows(s *Scrollback) []rowRef { return s.rows(Dark(), 100) }

func gapCount(rows []rowRef) int {
	n := 0
	for _, r := range rows {
		if r.gap {
			n++
		}
	}
	return n
}

// Each notice is a segment of its own: a blank row sits between consecutive
// notices, so a run of startup warnings reads as separate statements rather
// than one wall of text.
func TestConsecutiveNoticesAreSpacedApart(t *testing.T) {
	s := NewScrollback()
	now := time.Now()
	for _, text := range []string{"first notice", "second notice", "third notice"} {
		s.Append(ui.Event{Kind: ui.KindNotice, At: now, Text: text})
	}
	if got := gapCount(spacingRows(s)); got != 2 {
		t.Fatalf("three notices got %d blank separator row(s); want 2 (one between each)", got)
	}
}

// What was said gets a blank row from what follows it, including a notice.
func TestReplyThenNoticeIsSpaced(t *testing.T) {
	s := NewScrollback()
	now := time.Now()
	s.Append(ui.Event{Kind: ui.KindText, At: now, Text: "a reply"})
	s.Append(ui.Event{Kind: ui.KindNotice, At: now, Text: "a notice"})
	s.Append(ui.Event{Kind: ui.KindReport, At: now, Text: "a report"})
	if got := gapCount(spacingRows(s)); got != 2 {
		t.Fatalf("reply, notice, report got %d separator row(s); want 2", got)
	}
}

// One turn's work steps stay a compact run, a row to a step: a blank row
// between every call would double the height of a long turn without
// separating anything the reader needs separated.
func TestWorkStepsStayCompact(t *testing.T) {
	s := NewScrollback()
	now := time.Now()
	s.Append(ui.Event{Kind: ui.KindText, At: now, Text: "a reply"})
	s.Append(ui.Event{Kind: ui.KindPolicy, At: now, Text: "allowed: read a.go"})
	s.Append(ui.Event{Kind: ui.KindPolicy, At: now, Text: "allowed: read b.go"})
	s.Append(ui.Event{Kind: ui.KindPolicy, At: now, Text: "allowed: read c.go"})
	if got := gapCount(spacingRows(s)); got != 1 {
		t.Fatalf("reply then three work steps got %d separator row(s); want 1 (above the run only)", got)
	}
}

// The transcript does not run straight into the composer: a blank row
// separates the last thing said from the input box.
func TestComposerHasABlankRowAboveIt(t *testing.T) {
	th := Dark()
	v := NewAgentView("s1", "test")
	v.Inspector.Open = false
	now := time.Now()
	for i := 0; i < 40; i++ {
		v.Apply(ui.Event{Kind: ui.KindNotice, At: now, Text: "notice number " + itoa(i)})
	}
	const w, h = 120, 30
	buf := render.NewBuffer(w, h)
	v.Draw(buf, render.Rect{X: 0, Y: 0, W: w, H: h}, th, 0, nil, false)
	rows := strings.Split(bufferText(buf), "\n")
	top := v.promptRect.Y
	for top > 0 && !strings.ContainsAny(rows[top], "╭┌+") {
		top--
	}
	// Above the frame is either the not-strict banner, which belongs to the
	// composer, or the transcript; the row above whichever it is must be blank.
	above := top - 1
	if strict, _ := v.Status.StrictSummary(); !strict {
		above--
	}
	if above < 0 || strings.TrimSpace(rows[above]) != "" {
		t.Fatalf("row %d above the composer is %q; want a blank row between transcript and composer\n%s",
			above, rows[max(above, 0)], strings.Join(rows, "\n"))
	}
}
