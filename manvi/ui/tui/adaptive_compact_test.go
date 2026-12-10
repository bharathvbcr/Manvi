package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestAdaptiveCompactApprovalAt80x10(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	a.Dispatch(ActionResize{W: 80, H: 10})

	reply := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request: ui.Request{
			ID:        "A-compact",
			Rule:      "scope.unplanned",
			Severity:  "soft",
			Path:      "src/helper.go",
			Reason:    "not in the task's planned files",
			Grantable: true,
		},
		Reply: reply,
	})

	buf := drawAt(a, 80, 10)
	v := a.Current()
	card := v.Approval()
	if card == nil {
		t.Fatal("expected active approval card")
	}
	if !v.promptRect.Empty() {
		t.Fatalf("expected inactive composer to be hidden at 80x10, promptRect=%+v", v.promptRect)
	}
	if card.cardRect.Empty() || card.cardRect.H < approvalMinHeight || card.cardRect.H > approvalCompactMaxHeight {
		t.Fatalf("expected compact approval card (5..8 rows), got rect=%+v", card.cardRect)
	}
	frame := bufferString(buf)
	for _, want := range []string{"src/helper.go", "1. deny", "2. allow"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("compact approval card missing %q:\n%s", want, frame)
		}
	}

	// Quiet period must still block premature approval keys.
	if eff := a.Dispatch(ActionRune{Runes: []rune{'2'}}); len(eff) != 0 || card.stage != stageChoose {
		t.Fatalf("quiet period did not block early input: eff=%+v stage=%v", eff, card.stage)
	}

	// After quiet period, operator can select allow, type a reason, and approve.
	clk.advance(approvalQuiet + time.Millisecond)
	a.Dispatch(ActionRune{Runes: []rune{'2'}})
	if card.stage != stageReason {
		t.Fatalf("expected stageReason after selecting allow, got %v", card.stage)
	}
	reasonBuf := drawAt(a, 80, 10)
	if card.reasonRect.Empty() {
		t.Fatalf("reason editor not rendered in compact 80x10 card:\n%s", bufferString(reasonBuf))
	}
	for _, r := range "needed for fix" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	eff := key(a, "enter")
	var decided *ui.Decision
	for _, e := range eff {
		if d, ok := e.(EffectDecide); ok {
			decided = &d.Decision
		}
	}
	if decided == nil || !decided.Allow || decided.Reason != "needed for fix" {
		t.Fatalf("expected approved decision with reason, got %+v (effects=%+v)", decided, eff)
	}
}

func TestAdaptiveCompactApprovalPreservesUnreadSubjectGuard(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	a.Dispatch(ActionResize{W: 80, H: 10})

	longCmd := strings.Repeat("echo line && ", 40) + "FINAL_TOKEN"
	reply := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request: ui.Request{
			ID:        "A-long",
			Rule:      "exec.shell",
			Severity:  "soft",
			Subject:   "command",
			Path:      longCmd,
			Reason:    "long command",
			Grantable: true,
		},
		Reply: reply,
	})

	_ = drawAt(a, 80, 10)
	card := a.Current().Approval()
	if !card.SubjectUnread() {
		t.Fatal("expected long subject to be marked unread in compact mode")
	}

	// Even after quiet period, allow must stay disarmed until subject end is painted.
	clk.advance(approvalQuiet + time.Millisecond)
	a.Dispatch(ActionRune{Runes: []rune{'2'}})
	if card.stage != stageChoose {
		t.Fatalf("unread long subject was allowed into stageReason in compact mode")
	}

	// Page down until the end of the subject is painted, then allow is armed.
	for i := 0; i < 20 && card.SubjectUnread(); i++ {
		key(a, "pgdn")
		_ = drawAt(a, 80, 10)
	}
	if card.SubjectUnread() {
		t.Fatal("paging to end of subject did not mark subjectEndPainted")
	}
	a.Dispatch(ActionRune{Runes: []rune{'2'}})
	if card.stage != stageReason {
		t.Fatalf("expected stageReason after scrolling to subject end, got %v", card.stage)
	}
}

func TestAdaptiveApprovalResizeWarningAt80x4(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	a.Dispatch(ActionResize{W: 80, H: 4})

	reply := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request: ui.Request{
			ID:        "A-short",
			Rule:      "scope.unplanned",
			Severity:  "soft",
			Path:      "src/helper.go",
			Reason:    "too short to draw card",
			Grantable: true,
		},
		Reply: reply,
	})

	buf := drawAt(a, 80, 4)
	card := a.Current().Approval()
	if !card.cardRect.Empty() {
		t.Fatalf("expected cardRect to be empty at 80x4, got %+v", card.cardRect)
	}
	frame := bufferString(buf)
	if !strings.Contains(frame, "resize terminal taller") {
		t.Fatalf("expected resize warning banner at 80x4, got:\n%s", frame)
	}

	// Because leave() was called, advancing the clock and pressing '1' must not answer.
	clk.advance(time.Second)
	eff := a.Dispatch(ActionRune{Runes: []rune{'1'}})
	for _, e := range eff {
		if _, ok := e.(EffectDecide); ok {
			t.Fatalf("invisible approval card at 80x4 answered keystroke: %+v", eff)
		}
	}
}

func TestAdaptiveModalInspectorAt80x24AndNarrowReject(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: 80, H: 24})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning,
		Text: strings.Repeat("reasoning line\n", 30),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"main.go","target_content":"old","replacement_content":"new"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "patch_file", Text: "ok",
	}})

	// Ctrl+B at 80x24 opens modal Inspector overlay.
	key(a, "ctrl+b")
	v := a.Current()
	if !v.Inspector.Open {
		t.Fatal("ctrl+b did not open inspector at 80x24")
	}
	if !strings.Contains(a.notice, "modal") {
		t.Fatalf("expected modal notice at 80x24, got %q", a.notice)
	}
	if a.Context() != CtxInspector {
		t.Fatalf("expected CtxInspector context while modal inspector is open, got %v", a.Context())
	}
	buf := drawAt(a, 80, 24)
	if a.overlayRect.Empty() || v.Inspector.rect.Empty() {
		t.Fatalf("expected non-empty modal overlay and inspector rects, overlay=%+v ins=%+v", a.overlayRect, v.Inspector.rect)
	}
	if !strings.Contains(bufferString(buf), "Inspector") {
		t.Fatalf("modal inspector frame missing title:\n%s", bufferString(buf))
	}

	// ] and [ switch tabs inside modal Inspector without typing into hidden prompt.
	a.Dispatch(ActionRune{Runes: []rune{']'}})
	if v.Inspector.Tab != TabSteps {
		t.Fatalf("] did not advance modal inspector tab, got %v", v.Inspector.Tab)
	}
	if v.Prompt.Value() != "" {
		t.Fatalf("modal inspector leaked rune into hidden prompt: %q", v.Prompt.Value())
	}
	a.Dispatch(ActionRune{Runes: []rune{'['}})
	if v.Inspector.Tab != TabThink {
		t.Fatalf("[ did not move modal inspector tab back, got %v", v.Inspector.Tab)
	}

	// Scroll keys work in modal Inspector.
	a.Dispatch(ActionRune{Runes: []rune{'j'}})
	a.Dispatch(ActionRune{Runes: []rune{'j'}})
	if v.Inspector.scroll != 2 {
		t.Fatalf("expected modal inspector scroll=2, got %d", v.Inspector.scroll)
	}

	// Mouse click on Diffs tab switches tab inside modal Inspector.
	_ = drawAt(a, 80, 24)
	diffTab := v.Inspector.tabRects[TabDiffs]
	if diffTab.Empty() {
		t.Fatal("expected non-empty Diffs tab rect in modal inspector")
	}
	a.Dispatch(ActionClick{X: diffTab.X + 1, Y: diffTab.Y, Button: 1})
	if v.Inspector.Tab != TabDiffs {
		t.Fatalf("mouse click on modal Diffs tab failed, tab=%v", v.Inspector.Tab)
	}

	// Esc closes modal Inspector.
	key(a, "esc")
	if v.Inspector.Open {
		t.Fatal("Esc did not close modal inspector")
	}

	// /inspector command also opens modal Inspector at 80x24.
	a.runCommand("inspector", "")
	if !v.Inspector.Open || !strings.Contains(a.notice, "modal") {
		t.Fatalf("/inspector at 80x24 failed: open=%v notice=%q", v.Inspector.Open, a.notice)
	}
	// Click outside modal dismisses it.
	_ = drawAt(a, 80, 24)
	a.Dispatch(ActionClick{X: 0, Y: 0, Button: 1})
	if v.Inspector.Open {
		t.Fatal("click outside modal inspector did not dismiss it")
	}

	// Terminals narrower than 28 columns reject modal Inspector with StatusWarn.
	a.Dispatch(ActionResize{W: 24, H: 24})
	key(a, "ctrl+b")
	if v.Inspector.Open {
		t.Fatal("ctrl+b should reject inspector below 28 columns")
	}
	if a.noticeKind != StatusWarn {
		t.Fatalf("expected StatusWarn notice below 28 cols, got kind=%v notice=%q", a.noticeKind, a.notice)
	}
}

func TestAdaptiveInspectorResizeAcross116Boundary(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: 80, H: 24})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning,
		Text: strings.Repeat("thought line\n", 40),
	}})

	key(a, "ctrl+b")
	v := a.Current()
	v.Inspector.SetTab(TabThink)
	v.Inspector.ScrollBy(3)
	_ = drawAt(a, 80, 24)
	if a.overlayRect.Empty() {
		t.Fatal("expected modal overlay at 80 columns")
	}

	// Widen from 80 to 120 columns: transitions to side-by-side drawer without losing tab or scroll.
	a.Dispatch(ActionResize{W: 120, H: 24})
	_ = drawAt(a, 120, 24)
	if !a.overlayRect.Empty() {
		t.Fatalf("expected side-by-side drawer (empty overlayRect) at 120 cols, got %+v", a.overlayRect)
	}
	if v.Inspector.rect.Empty() {
		t.Fatal("expected visible side-by-side inspector rect at 120 cols")
	}
	if v.Inspector.Tab != TabThink || v.Inspector.scroll != 3 {
		t.Fatalf("resize lost inspector state: tab=%v scroll=%d", v.Inspector.Tab, v.Inspector.scroll)
	}

	// Narrow back across 116 and below 28 while CtxInspector is focused: never strand focus.
	v.Focus = CtxInspector
	a.Dispatch(ActionResize{W: 24, H: 24})
	_ = drawAt(a, 24, 24)
	if v.Focus == CtxInspector {
		t.Fatalf("v.Focus stranded on CtxInspector after shrinking to 24 cols")
	}
}

func TestAdaptiveSessionTabBarAt45And80Columns(t *testing.T) {
	th := unicodeDark()
	views := make([]*AgentView, 8)
	for i := range views {
		views[i] = NewAgentView("S"+itoa(i+1), "long-session-title-"+itoa(i+1))
	}
	// Mark 5 sessions as waiting on approval so some must overflow into +N !K at 45 cols.
	for _, idx := range []int{1, 2, 3, 4, 5} {
		views[idx].PushApproval(NewApprovalCard(ui.Request{
			ID: "A-" + itoa(idx), Rule: "scope", Severity: "soft", Path: "a.go", Grantable: true,
		}, make(chan ui.Decision, 1)))
	}

	for _, width := range []int{45, 80} {
		b := render.NewBuffer(width, 1)
		tabs := DrawSessionTabBar(b, b.Bounds(), th, views, 7, 0)
		row := bufferString(b)

		foundActive := false
		for _, ref := range tabs {
			if ref.IsNewButton {
				continue
			}
			if ref.Rect.Empty() || ref.Rect.X < 0 || ref.Rect.Right() > width {
				t.Fatalf("width %d: invalid TabRef bounds %+v", width, ref)
			}
			if ref.SessionIndex == 7 {
				foundActive = true
				seg := rectString(b, ref.Rect)
				if !strings.Contains(seg, "8:") {
					t.Fatalf("width %d: active TabRef rect %+v does not contain tab 8: %q (full row=%q)", width, ref.Rect, seg, row)
				}
			}
		}
		if !foundActive {
			t.Fatalf("width %d: active tab (index 7) missing from TabRefs=%+v row=%q", width, tabs, row)
		}
		if !strings.Contains(row, "+") {
			t.Fatalf("width %d: expected +N overflow badge in row=%q", width, row)
		}
		if width == 45 && !strings.Contains(row, th.Glyphs().Warn) {
			t.Fatalf("width 45: expected hidden approval warning in +N badge, row=%q", row)
		}
	}
}

func TestAdaptiveFooterPriorityAt40ColumnsAndLatestPillDedup(t *testing.T) {
	th := unicodeDark()
	st := Status{Posture: "strict", Model: "claude-opus-5-5", Grants: 2}

	// At 40 columns with Grants==2 and scrollback notice, posture and "2 granted" survive.
	b := render.NewBuffer(40, 1)
	DrawFooter(b, b.Bounds(), th, st, CtxScrollback, 0, nil, false, "scrolled back — G for latest")
	out := bufferString(b)
	if !strings.Contains(out, "strict") || !strings.Contains(out, "2 granted") {
		t.Fatalf("40-col footer dropped posture or grants: %q", out)
	}

	// When AgentView draws latestPill while scrolled up, the duplicate scrollback notice is omitted.
	a, _ := newTestApp()
	v := a.Current()
	v.Status = st
	for i := 0; i < 40; i++ {
		v.Apply(ui.Event{Kind: ui.KindText, Text: "message line " + itoa(i) + "\n"})
	}
	_ = drawAt(a, 80, 24)
	v.Scroll.ScrollBy(-10)
	buf := drawAt(a, 80, 24)
	if v.latestPill.Empty() {
		t.Fatal("expected latestPill to be visible when scrolled up at 80x24")
	}
	footerRow := rectString(buf, render.Rect{X: 0, Y: 23, W: 80, H: 1})
	if strings.Contains(footerRow, "scrolled back") {
		t.Fatalf("footer repeated scrollback notice while latestPill is visible: %q", footerRow)
	}
	if !strings.Contains(footerRow, "2 granted") {
		t.Fatalf("footer missing 2 granted: %q", footerRow)
	}
}
