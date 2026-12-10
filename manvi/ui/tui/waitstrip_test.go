package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

func bufferLines(b *render.Buffer) []string {
	lines := make([]string, b.H)
	for y := range b.H {
		var sb strings.Builder
		for x := range b.W {
			sb.WriteRune(b.Cell(x, y).R)
		}
		lines[y] = strings.TrimRight(sb.String(), " ")
	}
	return lines
}

func TestDrawActivityTwoLineExpectedWaitWithoutMarqueeOrStall(t *testing.T) {
	th := darkBlocks()
	st := Status{
		Posture:      "strict",
		Busy:         true,
		BusyLabel:    "Retrying",
		BusySecs:     45,
		StallSecs:    40, // must be suppressed when WaitExpected is true
		WaitPhase:    "retrying",
		WaitDetail:   "attempt 2/4 · retrying in 14s · HTTP 429 Too Many Requests",
		WaitExpected: true,
	}

	// Render across multiple ticks with fxOn=true to prove wait text does not marquee-scroll.
	var firstLine1, firstLine2 string
	for tick := range 10 {
		b := render.NewBuffer(72, 2)
		DrawActivity(b, render.Rect{W: 72, H: 2}, th, st, tick, true)
		lines := bufferLines(b)
		if strings.Contains(lines[0], "no progress") {
			t.Fatalf("tick %d: expected wait showed false stall: %q", tick, lines[0])
		}
		if !strings.Contains(lines[0], "Retrying") || !strings.Contains(lines[0], "45s") || !strings.Contains(lines[0], "ctrl+c to interrupt") {
			t.Fatalf("tick %d: line 1 missing phase/elapsed/interrupt: %q", tick, lines[0])
		}
		if !strings.Contains(lines[1], "attempt 2/4") || !strings.Contains(lines[1], "retrying in 14s") {
			t.Fatalf("tick %d: line 2 missing retry detail: %q", tick, lines[1])
		}
		if tick == 0 {
			firstLine1, firstLine2 = lines[0], lines[1]
		} else if lines[1] != firstLine2 {
			t.Fatalf("tick %d: line 2 changed (marquee scrolling?): got %q, want %q", tick, lines[1], firstLine2)
		}
		_ = firstLine1
	}

	// Short terminal (H=1) collapses to one compact row without losing phase.
	bShort := render.NewBuffer(100, 1)
	DrawActivity(bShort, render.Rect{W: 100, H: 1}, th, st, 0, true)
	shortLines := bufferLines(bShort)
	if !strings.Contains(shortLines[0], "Retrying") || !strings.Contains(shortLines[0], "ctrl+c to interrupt") {
		t.Fatalf("short row missing phase/interrupt: %q", shortLines[0])
	}
	if strings.Contains(shortLines[0], "no progress") {
		t.Fatalf("short row showed false stall: %q", shortLines[0])
	}
}

func TestExpectedWaitSuppressesTabStalledAndScrollbackPollution(t *testing.T) {
	a := newTabApp()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	v := a.Current()
	beforeEntries := v.Scroll.Len()

	// Compaction status arrives (no fixed deadline, e.g. local KV cache re-prefill).
	event(a, "S1", ui.Event{
		Kind:         ui.KindStatus,
		Phase:        "compacting",
		Text:         "Compacting context",
		Detail:       "shortened tool result (900 → 90 bytes)",
		WaitExpected: true,
	})
	if v.Scroll.Len() != beforeEntries {
		t.Fatalf("KindStatus polluted scrollback: len=%d, want %d", v.Scroll.Len(), beforeEntries)
	}

	started := time.Now()
	a.now = func() time.Time { return started.Add(90 * time.Second) }
	wantTab(t, a, "compacting · session one", term.ProgressBusy)

	// Retry wait with deadline: suppressed during backoff, surfaces tabStalled 30s after deadline passes.
	waitUntil := started.Add(15 * time.Second)
	event(a, "S1", ui.Event{
		Kind:         ui.KindStatus,
		Phase:        "retrying",
		Text:         "Retrying",
		Detail:       "HTTP 429 Too Many Requests",
		Attempt:      2,
		MaxAttempts:  4,
		WaitUntil:    waitUntil,
		WaitExpected: true,
	})
	a.now = func() time.Time { return started.Add(10 * time.Second) }
	wantTab(t, a, "retrying · session one", term.ProgressBusy)

	a.now = func() time.Time { return waitUntil.Add(35 * time.Second) }
	wantTab(t, a, "no progress · session one", term.ProgressPaused)

	// Normal output clears the wait state and restores writing phase.
	a.now = time.Now
	event(a, "S1", ui.Event{Kind: ui.KindText, Text: "Recovered."})
	wantTab(t, a, "writing · session one", term.ProgressBusy)
}

func TestAgentViewDrawTwoLineAndShortTerminalCollapse(t *testing.T) {
	v := NewAgentView("S1", "session one")
	v.SetBusy(true, "working")
	v.Apply(ui.Event{
		Kind:         ui.KindStatus,
		Phase:        "compacting",
		Text:         "Compacting context",
		Detail:       "shortened tool result (900 → 90 bytes)",
		WaitExpected: true,
	})
	v.lastActivity = time.Now().Add(-45 * time.Second)

	// Tall terminal draws 2-line activity strip with compaction detail and no stall alarm.
	bTall := render.NewBuffer(100, 24)
	v.Draw(bTall, render.Rect{W: 100, H: 24}, darkBlocks(), 1, nil, true)
	tallText := strings.Join(bufferLines(bTall), "\n")
	if !strings.Contains(tallText, "Compacting context") || !strings.Contains(tallText, "shortened tool result (900 → 90 bytes)") {
		t.Fatalf("tall frame missing compaction strip:\n%s", tallText)
	}
	if strings.Contains(tallText, "no progress") {
		t.Fatalf("tall frame showed false stall during compaction:\n%s", tallText)
	}

	// Short terminal collapses to 1-line strip while preserving transcript space.
	bShort := render.NewBuffer(100, 10)
	v.Draw(bShort, render.Rect{W: 100, H: 10}, darkBlocks(), 1, nil, true)
	shortText := strings.Join(bufferLines(bShort), "\n")
	if !strings.Contains(shortText, "Compacting context") {
		t.Fatalf("short frame missing compaction header:\n%s", shortText)
	}
}
