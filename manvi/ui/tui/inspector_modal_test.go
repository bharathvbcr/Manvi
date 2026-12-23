package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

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
	v := currentView(t, a)
	if !v.Inspector.Open || !v.Inspector.modal {
		t.Fatalf("ctrl+b did not open modal inspector at 80x24: open=%v modal=%v", v.Inspector.Open, v.Inspector.modal)
	}
	if a.notice != "" {
		t.Fatalf("expected suppressed modal info notice at 80x24, got %q", a.notice)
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
	if !v.Inspector.Open || !v.Inspector.modal {
		t.Fatalf("/inspector at 80x24 failed: open=%v modal=%v", v.Inspector.Open, v.Inspector.modal)
	}
	if a.notice != "" {
		t.Fatalf("expected suppressed /inspector info notice at 80x24, got %q", a.notice)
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
	v := currentView(t, a)
	v.Inspector.SetTab(TabThink)
	_ = drawAt(a, 80, 24)
	// Scrolling up off the live tail stops the Think tab following the stream,
	// so the offset is the operator's and a resize must keep it.
	v.Inspector.ScrollBy(-20)
	wantScroll := v.Inspector.scroll
	if v.Inspector.followThink || wantScroll <= 0 {
		t.Fatalf("setup: expected a scrolled-back offset off the live tail, got scroll=%d follow=%v", wantScroll, v.Inspector.followThink)
	}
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
	if v.Inspector.Tab != TabThink || v.Inspector.scroll != wantScroll {
		t.Fatalf("resize lost inspector state: tab=%v scroll=%d", v.Inspector.Tab, v.Inspector.scroll)
	}

	// Narrow back across 116 and below 28 while CtxInspector is focused: never strand focus.
	v.Focus = CtxInspector
	a.Dispatch(ActionResize{W: 24, H: 24})
	if v.Focus == CtxInspector {
		t.Fatalf("v.Focus stranded on CtxInspector by the resize itself, before any redraw")
	}
	_ = drawAt(a, 24, 24)
	if v.Focus == CtxInspector {
		t.Fatalf("v.Focus stranded on CtxInspector after shrinking to 24 cols")
	}
}

func TestInspectorModalOmitsInnerDividerAndSubtitleAndPreservesDockedDivider(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: 80, H: 24})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning,
		Text: "modal reasoning line",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		CallID:    "c1",
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"main.go","target_content":"old","replacement_content":"new"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, CallID: "c1", Tool: "patch_file", Text: "ok",
	}})

	key(a, "ctrl+b")
	v := currentView(t, a)
	if !v.Inspector.Open || !v.Inspector.modal {
		t.Fatalf("expected modal inspector open at 80x24, open=%v modal=%v", v.Inspector.Open, v.Inspector.modal)
	}

	buf := drawAt(a, 80, 24)
	fullFrame := bufferString(buf)
	if strings.Contains(fullFrame, "Esc close") {
		t.Fatalf("modal inspector frame should not include duplicate \"Esc close\" subtitle:\n%s", fullFrame)
	}

	g := a.Theme.Glyphs()
	vbar := []rune(g.VBar)[0]
	insRect := v.Inspector.rect
	for y := insRect.Y; y < insRect.Bottom(); y++ {
		if got := buf.Cell(insRect.X, y).R; got == vbar {
			t.Fatalf("modal inspector drew redundant inner left divider %q at (%d,%d):\n%s", got, insRect.X, y, fullFrame)
		}
	}
	if v.Inspector.tabRects[TabThink].X != insRect.X {
		t.Fatalf("expected modal tab strip to start at insRect.X=%d (no left divider or extra left padding), got %d",
			insRect.X, v.Inspector.tabRects[TabThink].X)
	}

	// Keyboard 'y' copy must still invoke Inspector.CopyContent across all four tabs.
	for _, tab := range []InspectorTab{TabThink, TabSteps, TabDiffs, TabInfo} {
		v.Inspector.SetTab(tab)
		_ = drawAt(a, 80, 24)
		effs := a.Dispatch(ActionRune{Runes: []rune{'y'}})
		var copied bool
		for _, e := range effs {
			if c, ok := e.(EffectCopy); ok && c.Text != "" {
				copied = true
			}
		}
		if !copied {
			t.Fatalf("keyboard 'y' did not emit non-empty EffectCopy on tab %v, got %#v", tab, effs)
		}
	}

	// Click-to-close via [×] button rect still closes the modal.
	_ = drawAt(a, 80, 24)
	closeBtn := v.Inspector.closeBtn
	if closeBtn.Empty() {
		t.Fatal("expected non-empty closeBtn rect in modal inspector")
	}
	a.Dispatch(ActionClick{X: closeBtn.X, Y: closeBtn.Y, Button: 1})
	if v.Inspector.Open || v.Inspector.modal {
		t.Fatalf("clicking closeBtn %+v did not close modal inspector: open=%v modal=%v", closeBtn, v.Inspector.Open, v.Inspector.modal)
	}

	// Re-open in modal at 80 cols, then widen to 120 cols and verify docked divider returns.
	key(a, "ctrl+b")
	_ = drawAt(a, 80, 24)
	a.notice = ""
	a.Dispatch(ActionResize{W: 120, H: 24})
	dockedBuf := drawAt(a, 120, 24)
	if v.Inspector.modal {
		t.Fatal("expected ins.modal=false after widening to 120 columns")
	}
	dockedRect := v.Inspector.rect
	if dockedRect.Empty() {
		t.Fatal("expected non-empty docked inspector rect at 120 columns")
	}
	for y := dockedRect.Y; y < dockedRect.Bottom(); y++ {
		if got := dockedBuf.Cell(dockedRect.X, y).R; got != vbar {
			t.Fatalf("docked inspector missing left divider %q at (%d,%d), got %q", vbar, dockedRect.X, y, got)
		}
	}
	if v.Inspector.tabRects[TabThink].X != dockedRect.X+2 {
		t.Fatalf("expected docked tab strip at dockedRect.X+2=%d (divider + left pad), got %d",
			dockedRect.X+2, v.Inspector.tabRects[TabThink].X)
	}
}
