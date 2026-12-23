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

	// Draw card directly into a 90x2 box (below compact 3-row minimum).
	b := render.NewBuffer(90, 2)
	card.Draw(b, render.Rect{X: 0, Y: 0, W: 90, H: 2}, a.Theme, 0, false)

	if card.painted {
		t.Fatal("markPainted() was called even though pinned footer could not fit")
	}
	if !card.ControlsClipped() {
		t.Fatal("expected ControlsClipped() == true when card height < 3")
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

// Pressing digit keys 1-9 or Enter when optionRows does not contain the target
// option returns no decision and displays a StatusWarn notice.
func TestApprovalCardMissingOptionRowRefusesDigitAndEnter(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	reply := raiseApprovalCold(a, true)
	renderFullFrame(a, 80, 24)
	clk.advance(approvalQuiet + time.Millisecond)

	card := a.Current().Approval()
	if card == nil || len(card.optionRows) != 2 {
		t.Fatalf("expected 2 painted option rows, got %+v", card)
	}
	// Simulate option 1 (allow once) not being painted in optionRows.
	card.optionRows = card.optionRows[:1]

	a.notice = ""
	if effects := a.Dispatch(ActionRune{Runes: []rune{'2'}}); advDecided(effects, reply) || card.stage == stageReason {
		t.Fatalf("digit 2 acted on unpainted optionRow: effects=%#v stage=%v", effects, card.stage)
	}
	if a.notice == "" || a.noticeKind != StatusWarn {
		t.Fatalf("expected StatusWarn notice for unpainted digit 2, got %q (%v)", a.notice, a.noticeKind)
	}

	// Highlighting unpainted option 1 and pressing Enter also refuses with StatusWarn.
	card.option = 1
	a.notice = ""
	if effects := key(a, "enter"); advDecided(effects, reply) || card.stage == stageReason {
		t.Fatalf("Enter acted on unpainted optionRow: effects=%#v stage=%v", effects, card.stage)
	}
	if a.notice == "" || a.noticeKind != StatusWarn {
		t.Fatalf("expected StatusWarn notice for Enter on unpainted option, got %q (%v)", a.notice, a.noticeKind)
	}
}

// In a terminal with 4 to 6 rows above the status strip (total height 5 to 7),
// AgentView.Draw reclaims composer/chrome height, renders a compact approval
// card with visible options, and accepts operator input after approvalQuiet.
func TestShortPane4To6RowsRendersCompactCardAndAcceptsInput(t *testing.T) {
	for _, rowsAboveStatus := range []int{4, 5, 6} {
		totalH := rowsAboveStatus + 1 // +1 for status strip
		t.Run(fmt.Sprintf("80x%d_above_%d", totalH, rowsAboveStatus), func(t *testing.T) {
			a, _ := newTestApp()
			clk := newFakeClock(a)
			reply := raiseApprovalCold(a, true)

			frame := renderFullFrame(a, 80, totalH)
			card := a.Current().Approval()
			if card == nil {
				t.Fatal("expected active approval card")
			}
			if !card.painted || card.ControlsClipped() {
				t.Fatalf("compact pane %dx%d should paint card without clipping: painted=%v clipped=%v\n%s",
					80, totalH, card.painted, card.ControlsClipped(), frame)
			}
			if len(card.optionRows) != 2 {
				t.Fatalf("expected 2 painted option rows in compact pane %dx%d, got %d\n%s",
					80, totalH, len(card.optionRows), frame)
			}
			if !strings.Contains(frame, "1. deny") || !strings.Contains(frame, "2. allow once") {
				t.Fatalf("compact pane %dx%d missing visible options:\n%s", 80, totalH, frame)
			}

			// Quiet gate still protects before approvalQuiet elapses.
			if effects := a.Dispatch(ActionRune{Runes: []rune{'1'}}); advDecided(effects, reply) {
				t.Fatalf("compact pane answered before approvalQuiet elapsed: %#v", effects)
			}

			// After approvalQuiet elapses, operator input resolves the card.
			clk.advance(approvalQuiet + time.Millisecond)
			effects := a.Dispatch(ActionRune{Runes: []rune{'1'}})
			if len(effects) != 1 {
				t.Fatalf("expected digit 1 to decide after approvalQuiet in compact pane %dx%d, got %#v",
					80, totalH, effects)
			}
			if dec, ok := effects[0].(EffectDecide); !ok || dec.Decision.Allow {
				t.Fatalf("expected deny EffectDecide, got %#v", effects[0])
			}
		})
	}
}

// In a terminal with fewer than 3 rows above the status strip, AgentView.Draw
// paints a 1-row approval fallback banner, disarms 1/2/Enter with a warning,
// and keeps Esc live to deny even when card.guarded is true.
func TestTinyPaneBelow3RowsFallbackBannerAllowsGuardedEsc(t *testing.T) {
	for _, totalH := range []int{3, 2} {
		t.Run(fmt.Sprintf("80x%d", totalH), func(t *testing.T) {
			a, _ := newTestApp()
			clk := newFakeClock(a)
			reply := raiseApprovalCold(a, true)
			card := a.Current().Approval()
			card.guarded = true

			frame := renderFullFrame(a, 80, totalH)
			if card.painted {
				t.Fatalf("tiny pane 80x%d should not mark card painted", totalH)
			}
			if !card.ControlsClipped() || !card.fallbackShown {
				t.Fatalf("tiny pane 80x%d should mark clipped=%v fallbackShown=%v",
					totalH, card.ControlsClipped(), card.fallbackShown)
			}
			if !strings.Contains(frame, "approval pending") || !strings.Contains(frame, "esc") {
				t.Fatalf("tiny pane 80x%d did not show 1-row fallback approval banner:\n%s", totalH, frame)
			}

			clk.advance(2 * approvalQuiet)
			a.notice = ""
			if effects := a.Dispatch(ActionRune{Runes: []rune{'2'}}); advDecided(effects, reply) {
				t.Fatalf("digit 2 answered card in tiny pane 80x%d: %#v", totalH, effects)
			}
			if a.notice == "" || a.noticeKind != StatusWarn {
				t.Fatalf("expected StatusWarn notice on digit 2 in tiny pane 80x%d, got %q", totalH, a.notice)
			}
			a.notice = ""
			if effects := key(a, "enter"); advDecided(effects, reply) {
				t.Fatalf("enter answered card in tiny pane 80x%d: %#v", totalH, effects)
			}
			if a.notice == "" || a.noticeKind != StatusWarn {
				t.Fatalf("expected StatusWarn notice on enter in tiny pane 80x%d, got %q", totalH, a.notice)
			}

			// Esc denies the request even when card.guarded is true.
			effects := key(a, "esc")
			if len(effects) != 1 {
				t.Fatalf("expected Esc to deny guarded card in tiny pane 80x%d, got %#v", totalH, effects)
			}
			if dec, ok := effects[0].(EffectDecide); !ok || dec.Decision.Allow {
				t.Fatalf("expected deny EffectDecide on Esc, got %#v", effects[0])
			}
		})
	}
}

// The inline 'v expand' / 'v collapse' hint is shown in the approval card
// footer only when Request.Diff is non-empty, and the bottom status bar omits
// duplicate CtxApproval action hints.
func TestApprovalDiffHintSuppressedWhenDiffEmpty(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request: ui.Request{
			ID:        "APPROVAL-NO-DIFF",
			Rule:      "shell.exec",
			Severity:  "soft",
			Subject:   "command",
			Path:      "git status",
			Reason:    "check status",
			Grantable: true,
		},
		Reply: make(chan ui.Decision, 1),
	})
	noDiffFrame := renderFullFrame(a, 120, 24)
	if strings.Contains(noDiffFrame, "v expand") || strings.Contains(noDiffFrame, "v collapse") || strings.Contains(noDiffFrame, "expand diff") {
		t.Fatalf("frame advertised diff toggle when Request.Diff is empty:\n%s", noDiffFrame)
	}
	if !strings.Contains(noDiffFrame, "enter confirm") || !strings.Contains(noDiffFrame, "esc deny") {
		t.Fatalf("inline card hints missing 'enter confirm' / 'esc deny':\n%s", noDiffFrame)
	}
	noDiffRows := strings.Split(noDiffFrame, "\n")
	statusRow := noDiffRows[len(noDiffRows)-1]
	if strings.Contains(statusRow, "enter confirm") || strings.Contains(statusRow, "esc deny") || strings.Contains(statusRow, "expand diff") {
		t.Fatalf("status bar duplicated CtxApproval hints: %q", statusRow)
	}

	b, _ := newTestApp()
	clk := newFakeClock(b)
	b.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   diffRequest(12),
		Reply:     make(chan ui.Decision, 1),
	})
	withDiffFrame := renderFullFrame(b, 120, 24)
	if !strings.Contains(withDiffFrame, "v expand") {
		t.Fatalf("inline card footer did not advertise 'v expand' when Request.Diff is non-empty:\n%s", withDiffFrame)
	}
	if strings.Contains(withDiffFrame, "[v expand]") || strings.Contains(withDiffFrame, "(press v to toggle)") || strings.Contains(withDiffFrame, "expand diff") {
		t.Fatalf("duplicate diff toggle hints still present:\n%s", withDiffFrame)
	}
	withDiffRows := strings.Split(withDiffFrame, "\n")
	withDiffStatus := withDiffRows[len(withDiffRows)-1]
	if strings.Contains(withDiffStatus, "v expand") || strings.Contains(withDiffStatus, "expand diff") || strings.Contains(withDiffStatus, "enter confirm") || strings.Contains(withDiffStatus, "esc deny") {
		t.Fatalf("status bar duplicated CtxApproval hints with diff: %q", withDiffStatus)
	}

	// Expanding the diff switches the inline hint from 'v expand' to 'v collapse'.
	clk.advance(approvalQuiet + time.Millisecond)
	b.Dispatch(ActionRune{Runes: []rune{'v'}})
	expandedFrame := renderFullFrame(b, 120, 24)
	if !strings.Contains(expandedFrame, "v collapse") {
		t.Fatalf("inline card footer did not switch to 'v collapse' after expanding diff:\n%s", expandedFrame)
	}
	if strings.Contains(expandedFrame, "[v collapse]") {
		t.Fatalf("diff header still contains duplicate '[v collapse]':\n%s", expandedFrame)
	}
}

// At 100x30, a standard approval card uses 1 row of top-ruled header chrome
// and 0 rows of bottom border or vertical padding, achieving >= 90% vertical
// content share with no box borders and no duplicated key hints.
func TestApprovalBandVerticalEfficiencyAndNoDuplicateHints(t *testing.T) {
	a, _ := newTestApp()
	a.Theme = Dark()
	a.Theme.Unicode = true
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   diffRequest(12),
		Reply:     make(chan ui.Decision, 1),
	})

	frame := renderFullFrame(a, 100, 30)
	card := a.Current().Approval()
	if card == nil {
		t.Fatal("expected active approval card")
	}
	if card.cardRect.H < 10 {
		t.Fatalf("expected card height >= 10 at 100x30, got %d\n%s", card.cardRect.H, frame)
	}
	contentRows := card.cardRect.H - 1 // 1-row top header rule, 0 bottom border/padding
	share := float64(contentRows) / float64(card.cardRect.H)
	if share < 0.90 {
		t.Fatalf("vertical content share = %.2f%% (%d/%d), want >= 90%%\n%s",
			share*100, contentRows, card.cardRect.H, frame)
	}
	// Card (including its inner diff preview) must not draw box corners anywhere.
	rows := strings.Split(frame, "\n")
	cardTop := rows[card.cardRect.Y]
	cardBottom := rows[card.cardRect.Bottom()-1]
	for y := card.cardRect.Y; y < card.cardRect.Bottom(); y++ {
		if strings.ContainsAny(rows[y], "╭╮╰╯┌┐└┘") {
			t.Fatalf("approval card row %d draws box corner glyphs: %q\n%s", y, rows[y], frame)
		}
	}
	if !strings.Contains(cardTop, "─") {
		t.Fatalf("top header row missing horizontal rule: %q", cardTop)
	}
	// Inline hints appear once in the card bottom row, not in option labels or status bar.
	if !strings.Contains(cardBottom, "enter confirm") || !strings.Contains(cardBottom, "esc deny") || !strings.Contains(cardBottom, "v expand") {
		t.Fatalf("expected inline modal hints on card bottom row, got %q", cardBottom)
	}
	if strings.Contains(frame, "[esc]") || strings.Contains(frame, "[enter]") || strings.Contains(frame, "[esc/enter]") {
		t.Fatalf("option labels still contain bracketed key hints:\n%s", frame)
	}
	statusRow := rows[len(rows)-1]
	for _, forbidden := range []string{"tab focus", "ctrl+p commands", "F1 more"} {
		if strings.Contains(statusRow, forbidden) {
			t.Fatalf("approval status bar must omit global shortcut hint %q: %q", forbidden, statusRow)
		}
	}
	if strings.TrimSpace(statusRow) == "" {
		t.Fatalf("approval status bar should still render session status: %q", statusRow)
	}
}

// During an active approval card, urgent extra notices (such as queued
// approvals) still render in the bottom footer alongside session status while
// global shortcut hints stay omitted.
func TestApprovalFooterPreservesPendingNoticeWithoutGlobalHints(t *testing.T) {
	a, _ := newTestApp()
	a.Theme = Dark()
	a.Theme.Unicode = true
	a.Current().Status.Posture = "supervised"
	a.Current().Status.Model = "claude-sonnet"

	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   diffRequest(8),
		Reply:     make(chan ui.Decision, 1),
	})
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   blockedRequest(true),
		Reply:     make(chan ui.Decision, 1),
	})

	frame := renderFullFrame(a, 100, 30)
	rows := strings.Split(frame, "\n")
	statusRow := rows[len(rows)-1]
	if !strings.Contains(statusRow, "1 more approval(s) waiting") {
		t.Fatalf("approval footer missing pending-approval notice: %q", statusRow)
	}
	if !strings.Contains(statusRow, "supervised") {
		t.Fatalf("approval footer missing session status posture: %q", statusRow)
	}
	for _, forbidden := range []string{"tab focus", "ctrl+p commands", "F1 more"} {
		if strings.Contains(statusRow, forbidden) {
			t.Fatalf("approval footer with extra notice must omit global hint %q: %q", forbidden, statusRow)
		}
	}
}

// Pressing tab during an active approval card does not mutate hidden focus or
// transcript selection, while ctrl+p and F1 still open their global overlays.
func TestTabDuringApprovalDoesNotMutateFocusWhileOverlaysWork(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	v := a.Current()
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindText, Text: "assistant response"},
	})
	_ = renderFullFrame(a, 100, 30)

	if v.Focus != CtxPrompt {
		t.Fatalf("initial Focus = %v, want CtxPrompt", v.Focus)
	}
	if v.Scroll.selected != -1 {
		t.Fatalf("initial Scroll.selected = %d, want -1", v.Scroll.selected)
	}

	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   blockedRequest(true),
		Reply:     make(chan ui.Decision, 1),
	})
	if a.Context() != CtxApproval {
		t.Fatalf("Context() = %v, want CtxApproval", a.Context())
	}
	// Render the card and advance past approvalQuiet so keys actually reach
	// command dispatch rather than being swallowed by the quiet gate.
	_ = renderFullFrame(a, 100, 30)
	clk.advance(approvalQuiet + time.Millisecond)

	a.Dispatch(ActionKey{Binding: "tab"})
	if v.Focus != CtxPrompt {
		t.Fatalf("tab during approval mutated Focus to %v, want CtxPrompt", v.Focus)
	}
	if v.Scroll.selected != -1 {
		t.Fatalf("tab during approval mutated Scroll.selected to %d, want -1", v.Scroll.selected)
	}

	a.Dispatch(ActionKey{Binding: "ctrl+p"})
	if a.overlay == nil || a.overlay.Kind != OverlayPalette {
		t.Fatalf("ctrl+p during approval did not open command palette overlay: %+v", a.overlay)
	}

	b, _ := newTestApp()
	clkB := newFakeClock(b)
	b.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   blockedRequest(true),
		Reply:     make(chan ui.Decision, 1),
	})
	_ = renderFullFrame(b, 100, 30)
	clkB.advance(approvalQuiet + time.Millisecond)

	b.Dispatch(ActionKey{Binding: "f1"})
	if b.overlay == nil || b.overlay.Kind != OverlayHelp {
		t.Fatalf("f1 during approval did not open help overlay: %+v", b.overlay)
	}
}

// ApprovalCard diff previews use the shared borderless hairline rule over
// BgOverlay with zero box corners, zero blank spacer rows, clear +/-/@@ styling,
// and 8/40 line caps across dark, light, monochrome, and ASCII themes.
func TestApprovalCardBorderlessDiffThemesAndCaps(t *testing.T) {
	req := ui.Request{
		ID:        "APPROVAL-THEMES",
		Rule:      "policy.file.scope",
		Severity:  "soft",
		Subject:   "path",
		Path:      "manvi/ui/tui/diff.go",
		Reason:    "unify diff chrome",
		Grantable: true,
		Diff: strings.Join([]string{
			"@@ -1,3 +1,3 @@",
			" ctx := 1",
			"-oldLine := 1",
			"+newLine := 2",
			"+line04",
			"+line05",
			"+line06",
			"+line07",
			"+line08",
			"+line09",
			"+line10",
		}, "\n"),
	}

	themes := []struct {
		name     string
		th       Theme
		wantRule string
		wantVBar string
		hasColor bool
	}{
		{"dark_unicode", func() Theme { th := Dark(); th.Unicode = true; return th }(), "─ diff preview ", "│ ", true},
		{"light_unicode", func() Theme { th := Light(); th.Unicode = true; return th }(), "─ diff preview ", "│ ", true},
		{"mono_unicode", func() Theme { th := NoColorTheme(); th.Unicode = true; return th }(), "─ diff preview ", "│ ", false},
		{"dark_ascii", func() Theme { th := Dark(); th.Unicode = false; return th }(), "- diff preview ", "| ", true},
	}

	for _, tc := range themes {
		t.Run(tc.name, func(t *testing.T) {
			card := NewApprovalCard(req, make(chan ui.Decision, 1))
			lay := card.layout(tc.th, 78)

			// Verify no blank spacer rows in body and no box corner glyphs anywhere.
			foundRule := false
			foundAdd := false
			foundDel := false
			foundHunk := false
			foundOmitted := false
			for i, l := range lay.body {
				txt := l.Text()
				if strings.TrimSpace(txt) == "" {
					t.Fatalf("%s: unexpected blank spacer row at body[%d]", tc.name, i)
				}
				if strings.ContainsAny(txt, "╭╮╰╯┌┐└┘") {
					t.Fatalf("%s: body[%d] contains box corner: %q", tc.name, i, txt)
				}
				if !tc.th.Unicode && (strings.HasPrefix(txt, "+-") || strings.HasPrefix(txt, "+ ")) {
					t.Fatalf("%s: ASCII body[%d] still draws box corner: %q", tc.name, i, txt)
				}
				if strings.Contains(txt, tc.wantRule) {
					foundRule = true
				}
				if strings.Contains(txt, "3 more diff lines") {
					foundOmitted = true
				}
				for _, sp := range l {
					if sp.Style.Bg != tc.th.BgOverlay {
						t.Fatalf("%s: body[%d] span %q Bg=%v, want BgOverlay=%v", tc.name, i, sp.Text, sp.Style.Bg, tc.th.BgOverlay)
					}
					if strings.Contains(sp.Text, "+newLine := 2") {
						foundAdd = true
						if tc.hasColor && sp.Style.Fg != tc.th.Success {
							t.Fatalf("%s: added line Fg=%v, want Success=%v", tc.name, sp.Style.Fg, tc.th.Success)
						}
					}
					if strings.Contains(sp.Text, "-oldLine := 1") {
						foundDel = true
						if tc.hasColor && sp.Style.Fg != tc.th.Danger {
							t.Fatalf("%s: deleted line Fg=%v, want Danger=%v", tc.name, sp.Style.Fg, tc.th.Danger)
						}
					}
					if strings.Contains(sp.Text, "@@ -1,3 +1,3 @@") {
						foundHunk = true
						if sp.Style.Attrs&render.Bold == 0 {
							t.Fatalf("%s: hunk header missing Bold attr", tc.name)
						}
						if tc.hasColor && sp.Style.Fg != tc.th.Info {
							t.Fatalf("%s: hunk header Fg=%v, want Info=%v", tc.name, sp.Style.Fg, tc.th.Info)
						}
					}
				}
			}
			if !foundRule {
				t.Fatalf("%s: missing hairline diff preview rule %q", tc.name, tc.wantRule)
			}
			if !foundAdd || !foundDel || !foundHunk {
				t.Fatalf("%s: missing styled diff lines add=%v del=%v hunk=%v", tc.name, foundAdd, foundDel, foundHunk)
			}
			if !foundOmitted {
				t.Fatalf("%s: collapsed cap (8) did not emit omitted line count", tc.name)
			}

			// Verify expanded cap (40) shows all 11 lines without omitted marker and caps >40 lines.
			bigCard := NewApprovalCard(diffRequest(45), make(chan ui.Decision, 1))
			bigCard.diffExpanded = true
			bigLay := bigCard.layout(tc.th, 78)
			foundBigOmitted := false
			for _, l := range bigLay.body {
				if strings.Contains(l.Text(), "6 more diff lines") {
					foundBigOmitted = true
				}
			}
			if !foundBigOmitted {
				t.Fatalf("%s: expanded cap (40) did not cap 46-line diff with 6 omitted lines", tc.name)
			}
		})
	}
}

// In monochrome / NoColor mode or when Unicode is disabled, the top header
// rule draws visible ASCII '-' characters across the header row, and fxOn
// modulates the top rule color in color themes.
func TestApprovalBandASCIIAndPulseHeaderRule(t *testing.T) {
	req := blockedRequest(true)
	for _, tc := range []struct {
		name string
		th   Theme
	}{
		{"nocolor_unicode_true", func() Theme { th := NoColorTheme(); th.Unicode = true; return th }()},
		{"dark_ascii", func() Theme { th := Dark(); th.Unicode = false; return th }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := NewApprovalCard(req, make(chan ui.Decision, 1))
			h := card.Height(tc.th, 80)
			b := render.NewBuffer(80, h)
			card.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: h}, tc.th, 0, false)
			var top strings.Builder
			for x := 0; x < 80; x++ {
				top.WriteRune(b.Cell(x, 0).R)
			}
			if !strings.Contains(top.String(), "---") {
				t.Fatalf("%s: expected ASCII '-' header rule, got %q", tc.name, top.String())
			}
		})
	}

	// Verify fxOn breathing pulse changes the top header rule color across ticks.
	th := Dark()
	th.Unicode = true
	card := NewApprovalCard(req, make(chan ui.Decision, 1))
	h := card.Height(th, 80)
	b0 := render.NewBuffer(80, h)
	b12 := render.NewBuffer(80, h)
	card.Draw(b0, render.Rect{X: 0, Y: 0, W: 80, H: h}, th, 0, true)
	card.Draw(b12, render.Rect{X: 0, Y: 0, W: 80, H: h}, th, 12, true)
	if b0.Cell(0, 0).Style.Fg == b12.Cell(0, 0).Style.Fg {
		t.Fatalf("expected fxOn pulse to modulate top header rule color between tick 0 and tick 12, both got %v",
			b0.Cell(0, 0).Style.Fg)
	}
}

// Multi-select questions show 'space tick' once in the inline hint row and do
// not duplicate it as a separate prose instruction row.
func TestApprovalMultiSelectInlineHint(t *testing.T) {
	c := NewApprovalCard(questionRequest(true), make(chan ui.Decision, 1))
	text := cardText(c)
	if strings.Count(text, "space tick") != 1 {
		t.Fatalf("expected 'space tick' once in multi-select question footer:\n%s", text)
	}
	if strings.Contains(text, "space ticks an option") {
		t.Fatalf("legacy verbose multi-select prose still present:\n%s", text)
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
