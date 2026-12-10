package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func newTestApprovalCard(id string) (*ApprovalCard, chan ui.Decision) {
	ch := make(chan ui.Decision, 1)
	card := NewApprovalCard(ui.Request{
		ID:        id,
		Rule:      "policy.file.scope",
		Severity:  "soft",
		Path:      "main.go",
		Reason:    "out of scope",
		Grantable: true,
	}, ch)
	return card, ch
}

func TestResponsiveApprovalFallbackShortPane(t *testing.T) {
	th := unicodeDark()
	v := NewAgentView("S1", "short-pane")
	v.Status = Status{Posture: "dev", Grants: 1}
	card, ch := newTestApprovalCard("A-short")
	v.PushApproval(card)

	// 80x10 with non-strict status leaves area.H <= 6 after footer, composer, and strict banner.
	buf := render.NewBuffer(80, 10)
	v.Draw(buf, buf.Bounds(), th, 0, nil, false)
	frame := bufferText(buf)

	if !strings.Contains(frame, "approval waiting") || !strings.Contains(frame, "increase terminal height") {
		t.Fatalf("80x10 with pending approval did not render fallback banner:\n%s", frame)
	}
	if !card.cardRect.Empty() {
		t.Fatalf("expected cardRect to remain empty in short pane, got %+v", card.cardRect)
	}
	if card.painted || card.armed {
		t.Fatalf("expected approval activation gate to remain closed (painted=%v armed=%v)", card.painted, card.armed)
	}

	// Safety invariant: a hidden/fallback approval must never accept an allow decision
	// through App key dispatch even after the quiet window elapses.
	a, _ := newTestApp()
	av := a.Current()
	av.Status = Status{Posture: "dev", Grants: 1}
	appCard, appCh := newTestApprovalCard("A-app-short")
	av.PushApproval(appCard)
	appBuf := render.NewBuffer(80, 10)
	a.Draw(appBuf)
	appCard.clock = func() time.Time { return time.Now().Add(10 * time.Second) }
	key(a, "enter")
	select {
	case dec := <-appCh:
		t.Fatalf("unexpected decision emitted for hidden approval: %+v", dec)
	default:
	}
	if av.Approval() == nil {
		t.Fatal("hidden approval was dismissed while fallback banner was active")
	}

	// Minimal height (area.H == 0 after footer + strict banner + composer): warning falls back to footer.
	tiny := render.NewBuffer(80, 4)
	v.Draw(tiny, tiny.Bounds(), th, 0, nil, false)
	footer := rectString(tiny, render.Rect{X: 0, Y: 3, W: 80, H: 1})
	if !strings.Contains(footer, "approval waiting") {
		t.Fatalf("80x4 minimal height did not include approval warning in footer: %q\nfull:\n%s", footer, bufferText(tiny))
	}
	if !card.cardRect.Empty() {
		t.Fatalf("expected cardRect empty at 80x4, got %+v", card.cardRect)
	}
	_ = ch
}

func TestResponsiveTabBarWindowsAroundActive(t *testing.T) {
	th := unicodeDark()
	views := make([]*AgentView, 6)
	for i := range views {
		views[i] = NewAgentView("S"+itoa(i+1), "session-"+itoa(i+1))
	}
	card0, _ := newTestApprovalCard("A0")
	card1, _ := newTestApprovalCard("A1")
	views[0].PushApproval(card0)
	views[1].PushApproval(card1)

	b := render.NewBuffer(80, 1)
	refs := DrawSessionTabBar(b, b.Bounds(), th, views, 5, 0)
	row := bufferString(b)

	if !strings.Contains(row, "6:session-6") {
		t.Fatalf("80-col tab bar with active=5 did not render tab 6 visibly: %q", row)
	}

	foundActive := false
	drawnSessions := map[int]bool{}
	for _, ref := range refs {
		if ref.IsNewButton {
			continue
		}
		drawnSessions[ref.SessionIndex] = true
		if ref.SessionIndex == 5 {
			foundActive = true
		}
		if ref.Rect.Empty() || ref.Rect.X < 0 || ref.Rect.Right() > 80 {
			t.Fatalf("invalid TabRef rect for session %d: %+v", ref.SessionIndex, ref.Rect)
		}
		tabText := rectString(b, ref.Rect)
		wantLabel := itoa(ref.SessionIndex+1) + ":session-" + itoa(ref.SessionIndex+1)
		if !strings.Contains(tabText, wantLabel) {
			t.Fatalf("TabRef rect %+v text %q does not contain %q", ref.Rect, tabText, wantLabel)
		}
	}
	if !foundActive {
		t.Fatalf("active tab 5 missing from TabRefs: %+v", refs)
	}

	hidden := len(views) - len(drawnSessions)
	if hidden <= 0 {
		t.Fatalf("expected overflow tabs at 80 cols with 6 sessions, got drawn=%d", len(drawnSessions))
	}
	wantOverflow := "+" + itoa(hidden)
	if !strings.Contains(row, wantOverflow) {
		t.Fatalf("expected overflow count %q in row: %q", wantOverflow, row)
	}

	hiddenApprovals := 0
	for i, v := range views {
		if !drawnSessions[i] && v.Approval() != nil {
			hiddenApprovals++
		}
	}
	if hiddenApprovals == 0 {
		t.Fatalf("expected at least one hidden approval on the left, drawnSessions=%v", drawnSessions)
	}
	wantWarn := th.Glyphs().Warn + itoa(hiddenApprovals)
	if !strings.Contains(row, wantWarn) {
		t.Fatalf("expected hidden approval badge %q in row: %q", wantWarn, row)
	}
}

func TestResponsiveTabBarTruncatesLongActiveTitle(t *testing.T) {
	th := unicodeDark()
	longTitle := "abcdefghijklmnopqrstuvwxy" // 25 characters
	views := []*AgentView{
		NewAgentView("S1", longTitle),
		NewAgentView("S2", "second"),
	}

	b := render.NewBuffer(45, 1)
	refs := DrawSessionTabBar(b, b.Bounds(), th, views, 0, 0)
	row := bufferString(b)

	if len(refs) == 0 {
		t.Fatalf("45-col tab bar returned zero drawn tabs for 25-char active title: %q", row)
	}
	if refs[0].SessionIndex != 0 {
		t.Fatalf("expected first drawn tab to be active session 0, got %+v", refs[0])
	}
	if refs[0].Rect.Right() > 45 {
		t.Fatalf("truncated active tab overflowed 45-col buffer: %+v", refs[0].Rect)
	}
	tabText := rectString(b, refs[0].Rect)
	if !strings.Contains(tabText, "…") {
		t.Fatalf("expected active tab title to be truncated with ellipsis, got %q (full row: %q)", tabText, row)
	}
	// #114's DrawSessionTabBar (kept over #180's at merge) truncates long
	// titles before dropping tabs, so at 45 columns the second tab still fits
	// and must be drawn; it must never be dropped silently.
	secondDrawn := false
	for _, ref := range refs {
		if !ref.IsNewButton && ref.SessionIndex == 1 {
			secondDrawn = true
		}
	}
	if !secondDrawn {
		t.Fatalf("expected second tab to be drawn after truncating the active title, got %q", row)
	}
	if strings.Contains(row, "+1") {
		t.Fatalf("no tab is hidden, so no +1 overflow indicator is expected, got %q", row)
	}
}

func TestResponsiveInspectorToggleWidthCheck(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	v.Inspector.Open = false

	// Resize below inspectorMinWidth (116).
	a.Dispatch(ActionResize{W: 80, H: 24})

	// 1. Ctrl+B (CmdToggleInspector) rejects opening and sets StatusWarn notice.
	key(a, "ctrl+b")
	if v.Inspector.Open {
		t.Fatal("CmdToggleInspector opened inspector at width 80 (< 116)")
	}
	if a.noticeKind != StatusWarn {
		t.Fatalf("CmdToggleInspector noticeKind = %v, want StatusWarn", a.noticeKind)
	}
	if !strings.Contains(a.notice, "116") || !strings.Contains(a.notice, "80") {
		t.Fatalf("CmdToggleInspector notice = %q, want 116-column requirement and current width 80", a.notice)
	}

	// 2. /inspector slash command rejects opening and sets StatusWarn notice.
	a.notice = ""
	a.noticeKind = StatusNeutral
	v.Prompt.SetValue("/inspector")
	key(a, "enter")
	if v.Inspector.Open {
		t.Fatal("/inspector opened inspector at width 80 (< 116)")
	}
	if a.noticeKind != StatusWarn {
		t.Fatalf("/inspector noticeKind = %v, want StatusWarn", a.noticeKind)
	}
	if !strings.Contains(a.notice, "116") || !strings.Contains(a.notice, "80") {
		t.Fatalf("/inspector notice = %q, want 116-column requirement and current width 80", a.notice)
	}

	// 3. Closing an already-open inspector at width 80 still works cleanly.
	v.Inspector.Open = true
	v.Focus = CtxInspector
	key(a, "ctrl+b")
	if v.Inspector.Open {
		t.Fatal("CmdToggleInspector failed to close already-open inspector at width 80")
	}
	if v.Focus != CtxPrompt {
		t.Fatalf("closing focused inspector left Focus = %v, want CtxPrompt", v.Focus)
	}

	// 4. At width >= 116, toggling opens normally.
	a.Dispatch(ActionResize{W: 120, H: 24})
	v.Prompt.SetValue("/inspector")
	key(a, "enter")
	if !v.Inspector.Open {
		t.Fatal("/inspector did not open at width 120")
	}
	if a.noticeKind != StatusInfo {
		t.Fatalf("/inspector open noticeKind = %v, want StatusInfo", a.noticeKind)
	}
}

func TestResponsiveFooterDeduplicatesScrollAndPreservesGrants(t *testing.T) {
	th := unicodeDark()
	v := NewAgentView("S1", "narrow-grants")
	v.Status = Status{Posture: "strict", Model: "claude-opus-5-5", Grants: 2}
	now := time.Now()
	for i := 0; i < 40; i++ {
		v.Apply(ui.Event{Kind: ui.KindText, At: now, Text: "transcript line " + itoa(i)})
	}
	// Draw once to populate scrollback layout, then scroll up.
	b := render.NewBuffer(40, 20)
	v.Draw(b, b.Bounds(), th, 0, nil, false)
	v.Scroll.ScrollBy(-10)
	if v.Scroll.Following() {
		t.Fatal("expected scrollback to be scrolled up")
	}

	v.Draw(b, b.Bounds(), th, 0, nil, false)
	footer := rectString(b, render.Rect{X: 0, Y: 19, W: 40, H: 1})

	if v.latestPill.Empty() {
		t.Fatalf("expected floating latest pill to be drawn at 40x20:\n%s", bufferText(b))
	}
	pillText := rectString(b, v.latestPill)
	if !strings.Contains(pillText, "latest") {
		t.Fatalf("floating latest pill text = %q, want 'latest'", pillText)
	}
	if strings.Contains(footer, "scrolled back") {
		t.Fatalf("footer duplicated scrollback notice while latest pill is visible: %q", footer)
	}
	if !strings.Contains(footer, "2 granted") {
		t.Fatalf("footer at 40x20 dropped rank-1 grants: %q", footer)
	}
	if !strings.Contains(footer, "strict") {
		t.Fatalf("footer at 40x20 dropped rank-0 posture: %q", footer)
	}
}
