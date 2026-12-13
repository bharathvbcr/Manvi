package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func diffRequest(numLines int) ui.Request {
	lines := make([]string, 0, numLines+2)
	lines = append(lines, "@@ -1,3 +1,40 @@")
	for i := 1; i <= numLines; i++ {
		lines = append(lines, fmt.Sprintf("+diff-added-line-%02d", i))
	}
	return ui.Request{
		ID:        "APPROVAL-DIFF",
		Rule:      "policy.file.scope",
		Severity:  "soft",
		Subject:   "path",
		Path:      "manvi/ui/tui/approval.go",
		Reason:    "edit approval card layout",
		TaskID:    "TASK-042",
		Grantable: true,
		Diff:      strings.Join(lines, "\n"),
	}
}

func renderFullFrame(a *App, w, h int) string {
	b := render.NewBuffer(w, h)
	a.Draw(b)
	rows := make([]string, h)
	for y := 0; y < h; y++ {
		var sb strings.Builder
		for x := 0; x < w; x++ {
			if c := b.Cell(x, y); !c.IsContinuation() {
				sb.WriteRune(c.R)
			}
		}
		rows[y] = sb.String()
	}
	return strings.Join(rows, "\n")
}

// In an 80x24 terminal with both collapsed (8-line) and expanded (40-line)
// diffs, all decision options and the active stageReason editor must render
// inside the card without clipping.
func TestApprovalCard80x24PinnedFooterWithCollapsedAndExpandedDiff(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	reply := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{SessionID: "S1", Request: diffRequest(40), Reply: reply})

	// Collapsed diff (8 lines) at 80x24.
	frame := renderFullFrame(a, 80, 24)
	card := a.Current().Approval()
	if card == nil {
		t.Fatal("expected active approval card")
	}
	if card.ControlsClipped() || !card.painted {
		t.Fatalf("collapsed diff at 80x24 should paint controls and markPainted: clipped=%v painted=%v\n%s",
			card.ControlsClipped(), card.painted, frame)
	}
	if len(card.optionRows) != 2 {
		t.Fatalf("expected 2 painted option rows at 80x24, got %d\n%s", len(card.optionRows), frame)
	}
	if !strings.Contains(frame, "1. deny") || !strings.Contains(frame, "2. allow once") {
		t.Fatalf("options clipped in 80x24 collapsed diff:\n%s", frame)
	}

	// Expand diff to 40 lines with 'v' after quiet period.
	clk.advance(approvalQuiet + time.Millisecond)
	a.Dispatch(ActionRune{Runes: []rune{'v'}})
	if !card.diffExpanded {
		t.Fatal("expected 'v' to expand diff preview")
	}
	expandedFrame := renderFullFrame(a, 80, 24)
	if card.ControlsClipped() || len(card.optionRows) != 2 {
		t.Fatalf("expanded diff at 80x24 clipped options: clipped=%v rows=%d\n%s",
			card.ControlsClipped(), len(card.optionRows), expandedFrame)
	}
	if !strings.Contains(expandedFrame, "1. deny") || !strings.Contains(expandedFrame, "2. allow once") {
		t.Fatalf("pinned options missing in 80x24 expanded diff:\n%s", expandedFrame)
	}
	if !strings.Contains(expandedFrame, "lines ") {
		t.Fatalf("expected compact scroll indicator for overflowing expanded diff:\n%s", expandedFrame)
	}

	// Enter stageReason via '2' and verify reason editor renders inside card.
	a.Dispatch(ActionRune{Runes: []rune{'2'}})
	if card.stage != stageReason {
		t.Fatalf("expected stageReason after pressing 2, got %v", card.stage)
	}
	reasonFrame := renderFullFrame(a, 80, 24)
	if card.ControlsClipped() || card.reasonRect.Empty() {
		t.Fatalf("stageReason clipped at 80x24 with expanded diff: clipped=%v reasonRect=%+v\n%s",
			card.ControlsClipped(), card.reasonRect, reasonFrame)
	}
	if !strings.Contains(reasonFrame, "reason (required") {
		t.Fatalf("reason prompt label missing in 80x24 expanded diff:\n%s", reasonFrame)
	}
	if !strings.Contains(reasonFrame, "1. deny") || !strings.Contains(reasonFrame, "2. allow once") {
		t.Fatalf("options missing during stageReason in 80x24 expanded diff:\n%s", reasonFrame)
	}

	// Typing a reason and pressing Enter completes the approval.
	typeText(a, "diff reviewed line by line")
	effects := key(a, "enter")
	if len(effects) != 1 {
		t.Fatalf("expected EffectDecide on Enter with reason, got %#v", effects)
	}
	dec, ok := effects[0].(EffectDecide)
	if !ok || !dec.Decision.Allow || dec.Decision.Reason != "diff reviewed line by line" {
		t.Fatalf("unexpected decision: %#v", effects[0])
	}
}

// PgUp, PgDn, and mouse wheel over the body scroll expanded diffs while
// keeping the pinned options visible.
func TestApprovalCardBodyScrollingWithPgDnPgUpAndWheel(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	a.Dispatch(ActionApprovalRequest{SessionID: "S1", Request: diffRequest(40), Reply: make(chan ui.Decision, 1)})
	renderFullFrame(a, 80, 24)
	clk.advance(approvalQuiet + time.Millisecond)

	// Expand diff so body overflows significantly.
	a.Dispatch(ActionRune{Runes: []rune{'v'}})
	topFrame := renderFullFrame(a, 80, 24)
	card := a.Current().Approval()
	if strings.Contains(topFrame, "+diff-added-line-35") {
		t.Fatalf("setup: late diff line already visible before scrolling:\n%s", topFrame)
	}

	// Scroll down via PgDn until late diff lines appear.
	var scrolledFrame string
	for i := 0; i < 10; i++ {
		key(a, "pgdn")
		scrolledFrame = renderFullFrame(a, 80, 24)
		if strings.Contains(scrolledFrame, "+diff-added-line-35") {
			break
		}
	}
	if !strings.Contains(scrolledFrame, "+diff-added-line-35") {
		t.Fatalf("PgDn did not scroll expanded diff to line 35:\n%s", scrolledFrame)
	}
	if !strings.Contains(scrolledFrame, "1. deny") || !strings.Contains(scrolledFrame, "2. allow once") {
		t.Fatalf("pinned options disappeared after PgDn:\n%s", scrolledFrame)
	}

	// Scroll back up via PgUp.
	for i := 0; i < 10; i++ {
		key(a, "pgup")
		renderFullFrame(a, 80, 24)
	}
	if card.bodyTop != 0 {
		t.Fatalf("PgUp did not return bodyTop to 0, got %d", card.bodyTop)
	}

	// Mouse wheel over bodyRect scrolls body without changing option highlight.
	if card.bodyRect.Empty() {
		t.Fatal("expected non-empty bodyRect for overflowing card")
	}
	optBefore := card.option
	a.Dispatch(ActionScroll{X: card.bodyRect.X + 2, Y: card.bodyRect.Y + 1, Delta: 3})
	if card.bodyTop == 0 {
		t.Fatal("mouse wheel over bodyRect did not scroll body")
	}
	if card.option != optBefore {
		t.Fatalf("mouse wheel over bodyRect changed option from %d to %d", optBefore, card.option)
	}

	// Mouse wheel over footer (outside bodyRect) still moves option highlight.
	footerY := card.optionRows[0].Y
	a.Dispatch(ActionScroll{X: card.optionRows[0].X + 2, Y: footerY, Delta: 1})
	if card.option == optBefore {
		t.Fatal("mouse wheel over option row did not move highlight")
	}
}

// When card height cannot fit the pinned footer, markPainted is not called,
// hit rects are cleared, and 1/2/Enter are rejected with a status warning.
func TestApprovalCardClippedControlsDisarmAndWarn(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	reply := raiseApprovalCold(a, true)
	card := a.Current().Approval()

	// Draw card directly into a 90x5 box (inner.H = 1 < footerH = 2).
	b := render.NewBuffer(90, 5)
	card.Draw(b, render.Rect{X: 0, Y: 0, W: 90, H: 5}, a.Theme, 0, false)

	if card.painted {
		t.Fatal("markPainted() was called even though pinned footer could not fit")
	}
	if !card.ControlsClipped() {
		t.Fatal("expected ControlsClipped() == true when inner.H < footerH")
	}
	if len(card.optionRows) != 0 || !card.reasonRect.Empty() {
		t.Fatalf("expected cleared control rects when clipped, got opts=%d reasonRect=%+v",
			len(card.optionRows), card.reasonRect)
	}
	if _, done := card.Accept(); done {
		t.Fatal("Accept() succeeded while controls were clipped")
	}

	clk.advance(2 * approvalQuiet)

	// Digits 1, 2, and Enter must not decide and must emit a status warning.
	for _, act := range []Action{
		ActionRune{Runes: []rune{'1'}},
		ActionRune{Runes: []rune{'2'}},
		ActionKey{Binding: "enter"},
	} {
		a.notice = ""
		effects := a.Dispatch(act)
		if advDecided(effects, reply) {
			t.Fatalf("clipped card decided on %#v: %#v", act, effects)
		}
		if a.notice == "" || a.noticeKind != StatusWarn {
			t.Fatalf("expected StatusWarn notice when %#v rejected on clipped card, got notice=%q kind=%v",
				act, a.notice, a.noticeKind)
		}
	}
}

// Terminals shorter than 6 rows render a borderless 1-to-2-row fallback strip
// with resize and Esc cues, disarm the card, reject 1/2/Enter with a warning,
// and allow Esc to deny (even when card.guarded is true).
func TestShortPaneRendersCompactPendingApprovalStrip(t *testing.T) {
	for _, h := range []int{5, 4, 2, 1} {
		t.Run(fmt.Sprintf("80x%d", h), func(t *testing.T) {
			a, _ := newTestApp()
			clk := newFakeClock(a)
			reply := raiseApprovalCold(a, true)

			frame := renderFullFrame(a, 80, h)
			card := a.Current().Approval()
			if card == nil {
				t.Fatal("expected active approval card")
			}
			if card.painted {
				t.Fatalf("short pane %dx%d should not mark card painted", 80, h)
			}
			if !card.ControlsClipped() {
				t.Fatalf("short pane %dx%d should mark controls clipped", 80, h)
			}
			if !strings.Contains(frame, "approval pending") || !strings.Contains(frame, "resize") || !strings.Contains(frame, "esc") {
				t.Fatalf("short pane 80x%d did not show borderless fallback strip with resize and esc cues:\n%s", h, frame)
			}

			clk.advance(2 * approvalQuiet)
			a.notice = ""
			if effects := a.Dispatch(ActionRune{Runes: []rune{'2'}}); advDecided(effects, reply) {
				t.Fatalf("digit 2 answered card in short pane 80x%d: %#v", h, effects)
			}
			if a.notice == "" || a.noticeKind != StatusWarn {
				t.Fatalf("expected StatusWarn notice on digit 2 in short pane 80x%d, got %q", h, a.notice)
			}
			a.notice = ""
			if effects := key(a, "enter"); advDecided(effects, reply) {
				t.Fatalf("enter answered card in short pane 80x%d: %#v", h, effects)
			}
			if a.notice == "" || a.noticeKind != StatusWarn {
				t.Fatalf("expected StatusWarn notice on enter in short pane 80x%d, got %q", h, a.notice)
			}

			// Esc still denies even when card.guarded is true on an unpaintable terminal.
			card.guarded = true
			effects := key(a, "esc")
			if len(effects) != 1 {
				t.Fatalf("expected Esc to deny guarded card in short pane 80x%d, got %#v", h, effects)
			}
			if dec, ok := effects[0].(EffectDecide); !ok || dec.Decision.Allow {
				t.Fatalf("expected deny EffectDecide on Esc, got %#v", effects[0])
			}
		})
	}
}

// In 6-row to 10-row terminals, the approval modal claims the full viewport
// without reserving rows for the composer or follow-up queue, staying fully
// visible and interactive through both choose and reason stages.
func TestApprovalModal6To10RowsFullyInteractive(t *testing.T) {
	for _, h := range []int{6, 8, 10} {
		t.Run(fmt.Sprintf("80x%d", h), func(t *testing.T) {
			a, _ := newTestApp()
			clk := newFakeClock(a)
			v := a.Current()
			v.Queue("queued follow-up one")
			v.Queue("queued follow-up two")
			reply := raiseApprovalCold(a, true)

			frame := renderFullFrame(a, 80, h)
			card := v.Approval()
			if card == nil {
				t.Fatal("expected active approval card")
			}
			if card.ControlsClipped() || !card.painted {
				t.Fatalf("80x%d modal should paint controls and markPainted: clipped=%v painted=%v\n%s",
					h, card.ControlsClipped(), card.painted, frame)
			}
			if card.cardRect.H != h {
				t.Fatalf("80x%d modal cardRect.H = %d, want full viewport height %d", h, card.cardRect.H, h)
			}
			if !strings.Contains(frame, "1. deny") || !strings.Contains(frame, "2. allow once") {
				t.Fatalf("options missing in 80x%d modal:\n%s", h, frame)
			}

			// Complete full allow flow: page to subject end if needed -> 2 -> stageReason -> type reason -> Enter.
			clk.advance(approvalQuiet + time.Millisecond)
			for i := 0; i < 4 && card.SubjectUnread(); i++ {
				key(a, "pgdn")
				renderFullFrame(a, 80, h)
			}
			a.Dispatch(ActionRune{Runes: []rune{'2'}})
			if card.stage != stageReason {
				t.Fatalf("80x%d: expected stageReason after pressing 2, got %v", h, card.stage)
			}
			reasonFrame := renderFullFrame(a, 80, h)
			if card.ControlsClipped() || card.reasonRect.Empty() {
				t.Fatalf("80x%d stageReason clipped: clipped=%v reasonRect=%+v\n%s",
					h, card.ControlsClipped(), card.reasonRect, reasonFrame)
			}
			typeText(a, "safe in split pane")
			effects := key(a, "enter")
			if len(effects) != 1 {
				t.Fatalf("80x%d: expected EffectDecide on Enter, got %#v", h, effects)
			}
			dec, ok := effects[0].(EffectDecide)
			if !ok || !dec.Decision.Allow || dec.Reply != reply || dec.Decision.Reason != "safe in split pane" {
				t.Fatalf("80x%d: unexpected decision: %#v", h, effects[0])
			}
		})
	}
}

// In an 80x24 terminal with a non-strict session and an expanded diff, the
// modal claims full viewport height, keeps the non-strict warning pinned in
// the modal header across scrolling, and swallows clicks outside cardRect.
func TestApprovalModal80x24NonStrictHeaderAndClickContainment(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	v := a.Current()
	v.Status.Posture = "dev"
	a.Dispatch(ActionApprovalRequest{SessionID: "S1", Request: diffRequest(40), Reply: make(chan ui.Decision, 1)})

	renderFullFrame(a, 80, 24)
	clk.advance(approvalQuiet + time.Millisecond)
	a.Dispatch(ActionRune{Runes: []rune{'v'}})
	frame := renderFullFrame(a, 80, 24)
	card := v.Approval()

	if card.cardRect.H != 24 {
		t.Fatalf("80x24 expanded diff modal cardRect.H = %d, want 24", card.cardRect.H)
	}
	if !strings.Contains(frame, "not a strict run:") {
		t.Fatalf("non-strict warning missing from modal header:\n%s", frame)
	}

	// Scroll down; non-strict header and pinned options must remain visible.
	key(a, "pgdn")
	scrolled := renderFullFrame(a, 80, 24)
	if !strings.Contains(scrolled, "not a strict run:") {
		t.Fatalf("non-strict warning scrolled out of modal header:\n%s", scrolled)
	}
	if !strings.Contains(scrolled, "1. deny") || !strings.Contains(scrolled, "2. allow once") {
		t.Fatalf("pinned options disappeared after scrolling:\n%s", scrolled)
	}

	// Click in the horizontal margin outside cardRect must not leak focus to transcript.
	v.Focus = CtxPrompt
	a.Dispatch(ActionClick{X: 0, Y: 10, Button: 1})
	if v.Focus != CtxPrompt {
		t.Fatalf("click outside approval modal leaked focus to %v", v.Focus)
	}
}

// Utility overlays (help, palette, sessions) render above the approval modal
// and continue calling noteOverlayInput to reset the approval card gate.
func TestApprovalModalOverlayRendersAboveAndCallsNoteOverlayInput(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	raiseApprovalCold(a, true)
	renderFullFrame(a, 80, 24)
	clk.advance(approvalQuiet + time.Millisecond)

	card := a.Current().Approval()
	if !card.painted {
		t.Fatal("expected approval card painted")
	}

	a.overlay = HelpOverlay()
	frame := renderFullFrame(a, 80, 24)
	if !strings.Contains(frame, "shortcuts") && !strings.Contains(frame, "help") && !strings.Contains(frame, "Esc") {
		t.Fatalf("expected help overlay drawn above approval modal:\n%s", frame)
	}

	// Input while utility overlay is open triggers noteOverlayInput -> card.leave().
	a.Dispatch(ActionKey{Binding: "down"})
	if card.painted || !card.returned {
		t.Fatalf("expected noteOverlayInput to call card.leave(); painted=%v returned=%v", card.painted, card.returned)
	}
}

// Digit shortcuts and Accept() refuse to confirm options or a reason editor
// whose bounds were not painted on the last frame.
func TestApprovalAcceptAndDigitsGateOnPaintedBounds(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	reply := raiseApprovalCold(a, true)
	renderFullFrame(a, 80, 24)
	clk.advance(approvalQuiet + time.Millisecond)

	card := a.Current().Approval()
	// Simulate option 2 (index 1) not painted.
	card.optionRows = card.optionRows[:1]
	a.notice = ""
	if effects := a.Dispatch(ActionRune{Runes: []rune{'2'}}); advDecided(effects, reply) || card.stage == stageReason {
		t.Fatalf("digit 2 acted on unprinted optionRow: effects=%#v stage=%v", effects, card.stage)
	}
	if a.notice == "" || a.noticeKind != StatusWarn {
		t.Fatalf("expected StatusWarn for unprinted digit 2, got %q", a.notice)
	}

	card.option = 1
	if _, done := card.Accept(); done || card.stage == stageReason {
		t.Fatalf("Accept() acted on unprinted optionRow: done=%v stage=%v", done, card.stage)
	}

	// Simulate stageReason painted with empty reasonRect.
	card.stage = stageReason
	card.paintedStage = stageReason
	card.reasonRect = render.Rect{}
	card.reason.SetValue("valid reason")
	if _, done := card.Accept(); done {
		t.Fatal("Accept() confirmed stageReason with empty reasonRect")
	}
}

// Dismissing or answering an active card with a queued card behind it sets
// guarded = true on the promoted card, so an immediate Esc is dropped until
// the promoted card paints and completes approvalQuiet.
func TestPopApprovalGuardsPromotedCardAgainstStrayEsc(t *testing.T) {
	cases := []struct {
		name     string
		retireFn func(a *App)
	}{
		{
			name: "dismiss_via_esc",
			retireFn: func(a *App) {
				key(a, "esc")
			},
		},
		{
			name: "acceptApproval_via_digit_1",
			retireFn: func(a *App) {
				a.Dispatch(ActionRune{Runes: []rune{'1'}})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			clk := newFakeClock(a)
			r1 := raiseApprovalCold(a, true)
			r2 := make(chan ui.Decision, 1)
			req2 := blockedRequest(true)
			req2.ID = "APPROVAL-QUEUED"
			a.Dispatch(ActionApprovalRequest{SessionID: "S1", Request: req2, Reply: r2})

			// Paint first card and complete quiet period.
			renderFullFrame(a, 100, 30)
			clk.advance(approvalQuiet + time.Millisecond)

			// Retire first card; second card is promoted via PopApproval.
			tc.retireFn(a)
			_ = r1
			promoted := a.Current().Approval()
			if promoted == nil || promoted.Request.ID != "APPROVAL-QUEUED" {
				t.Fatalf("expected queued card promoted, got %+v", promoted)
			}
			if !promoted.guarded {
				t.Fatal("PopApproval did not set guarded = true on promoted card")
			}

			// Immediate stray Esc before paint must be dropped.
			if effects := key(a, "esc"); len(effects) != 0 {
				t.Fatalf("stray Esc before paint answered promoted card: %#v", effects)
			}
			if a.Current().Approval() != promoted {
				t.Fatal("promoted card was dismissed by stray Esc before paint")
			}

			// Paint promoted card, then stray Esc during approvalQuiet must still be dropped.
			renderFullFrame(a, 100, 30)
			clk.advance(50 * time.Millisecond)
			if effects := key(a, "esc"); len(effects) != 0 {
				t.Fatalf("stray Esc during approvalQuiet answered promoted card: %#v", effects)
			}

			// After approvalQuiet elapses, deliberate Esc denies the promoted card.
			clk.advance(approvalQuiet + time.Millisecond)
			effects := key(a, "esc")
			if len(effects) != 1 {
				t.Fatalf("deliberate Esc after quiet produced %#v, want 1 EffectDecide", effects)
			}
			dec, ok := effects[0].(EffectDecide)
			if !ok || dec.Decision.Allow || dec.Reply != r2 {
				t.Fatalf("unexpected decision on promoted card: %#v", effects[0])
			}
		})
	}
}
