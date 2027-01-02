package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestChromePolicySessionTabBarOwnsSessionCount(t *testing.T) {
	a, _ := newTestApp()
	a.AddSession("S2", "session two")
	currentView(t, a).Status.Posture = "strict"
	currentView(t, a).Status.Model = "claude-opus"

	buf := drawAt(a, 120, 24)
	frame := bufferString(buf)
	if !currentView(t, a).Status.TabBarVisible {
		t.Fatal("expected App.Draw to set TabBarVisible=true with 2 sessions")
	}
	if !strings.Contains(frame, "1:session one") || !strings.Contains(frame, "2:session two") {
		t.Fatalf("expected session tab bar in frame:\n%s", frame)
	}
	if strings.Contains(frame, "2 sessions") {
		t.Fatalf("status bar duplicated '2 sessions' while session tab bar is visible:\n%s", frame)
	}

	// Standalone DrawStatusBar defaults TabBarVisible to false and keeps rendering "<N> sessions".
	standalone := render.NewBuffer(120, 1)
	DrawStatusBar(standalone, standalone.Bounds(), Dark(), Status{
		Posture: "strict", Model: "claude-opus", Sessions: 3,
	}, 0, nil, false)
	if out := bufferString(standalone); !strings.Contains(out, "3 sessions") {
		t.Fatalf("standalone DrawStatusBar omitted '3 sessions': %q", out)
	}
}

func TestChromePolicyScrolledBackPillOwnsFooterHint(t *testing.T) {
	a, _ := newTestApp()
	a.Theme = unicodeDark()
	v := currentView(t, a)
	for i := range 60 {
		v.Apply(ui.Event{Kind: ui.KindNotice, Text: "line " + itoa(i)})
	}
	// Draw once so scrollback knows its height, then scroll up.
	_ = drawAt(a, 100, 24)
	v.Scroll.ScrollBy(-15)
	if v.Scroll.Following() {
		t.Fatal("expected scrollback to be scrolled back")
	}

	// Standard viewport: floating pill renders, footer omits duplicate hint.
	wideFrame := bufferString(drawAt(a, 100, 24))
	if v.latestPill.Empty() {
		t.Fatal("expected floating ↓ latest pill on 100x24 viewport")
	}
	if !strings.Contains(wideFrame, "↓ latest") {
		t.Fatalf("expected ↓ latest pill in frame:\n%s", wideFrame)
	}
	if strings.Contains(wideFrame, "scrolled back — G for latest") {
		t.Fatalf("footer duplicated scrolled-back hint while floating pill is visible:\n%s", wideFrame)
	}

	// Narrow viewport (area.W < 24): floating pill cannot render, footer falls back.
	narrowFrame := bufferString(drawAt(a, 22, 16))
	if !v.latestPill.Empty() {
		t.Fatalf("expected empty latestPill on 22-col viewport, got %+v", v.latestPill)
	}
	if !strings.Contains(narrowFrame, "scrolled back") {
		t.Fatalf("expected footer scrolled-back fallback on narrow viewport:\n%s", narrowFrame)
	}

	// Short viewport (scrollback area.H < 4): floating pill cannot render, footer falls back.
	shortFrame := bufferString(drawAt(a, 80, 7))
	if !v.latestPill.Empty() {
		t.Fatalf("expected empty latestPill on 80x7 viewport, got %+v", v.latestPill)
	}
	if !strings.Contains(shortFrame, "scrolled back — G for latest") {
		t.Fatalf("expected footer scrolled-back fallback on short viewport:\n%s", shortFrame)
	}
}

func TestChromePolicyQueuePausedSuppressionAndFallbacks(t *testing.T) {
	t.Run("active_session_suppressed_when_queue_header_visible", func(t *testing.T) {
		a, _ := newTestApp()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Current().Queue("follow up")
		a.notice = ""
		a.noticeKind = StatusNeutral

		a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		if !a.Current().QueuePaused() {
			t.Fatal("expected queue to be paused")
		}
		if notice, _ := a.Notice(); notice != "" {
			t.Fatalf("expected active-session queue-paused toast to be suppressed, got %q", notice)
		}
	})

	t.Run("background_session_emits_warning_toast", func(t *testing.T) {
		a, _ := newTestApp()
		a.AddSession("S2", "session two") // S2 is now active
		s1 := a.viewByID("S1")
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		s1.Queue("background follow up")
		a.notice = ""
		a.noticeKind = StatusNeutral

		a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		notice, kind := a.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "queue paused") {
			t.Fatalf("background session queue pause: got (%q, %v), want StatusWarn with 'queue paused'", notice, kind)
		}
	})

	t.Run("dashboard_mode_emits_warning_toast", func(t *testing.T) {
		a, _ := newTestApp()
		a.mode = ModeDashboard
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Current().Queue("queued in dashboard")
		a.notice = ""
		a.noticeKind = StatusNeutral

		a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		notice, kind := a.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "queue paused") {
			t.Fatalf("dashboard mode queue pause: got (%q, %v), want StatusWarn with 'queue paused'", notice, kind)
		}
	})

	t.Run("stale_frame_avoidance_after_resize_to_short_viewport", func(t *testing.T) {
		a, _ := newTestApp()
		// Draw at standard size first so cached rects are from 100x30.
		_ = drawAt(a, 100, 30)
		// Resize to a short terminal WITHOUT calling Draw.
		a.Dispatch(ActionResize{W: 80, H: 6})
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Current().Queue("short viewport item")
		a.notice = ""
		a.noticeKind = StatusNeutral

		a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		notice, kind := a.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "queue paused") {
			t.Fatalf("short viewport queue pause after ActionResize (no Draw): got (%q, %v), want StatusWarn fallback", notice, kind)
		}
	})
}

func TestChromePolicySearchMatchSuppressionAndZeroMatchWarning(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.Apply(ui.Event{Kind: ui.KindNotice, Text: "alpha needle beta"})
	v.Apply(ui.Event{Kind: ui.KindNotice, Text: "second needle line"})
	_ = drawAt(a, 100, 24)

	// Open search overlay and submit a matching query.
	key(a, "ctrl+f")
	typeText(a, "needle")
	a.notice = ""
	key(a, "enter")

	if v.Scroll.MatchCount() != 2 {
		t.Fatalf("MatchCount = %d, want 2", v.Scroll.MatchCount())
	}
	if notice, _ := a.Notice(); notice != "" {
		t.Fatalf("expected search match confirmation toast to be suppressed, got %q", notice)
	}
	frame := bufferString(drawAt(a, 100, 24))
	if !strings.Contains(frame, v.Scroll.SearchStatus()) {
		t.Fatalf("expected footer to render SearchStatus %q:\n%s", v.Scroll.SearchStatus(), frame)
	}

	// Next/Prev match jumps also suppress redundant info notices.
	a.Dispatch(ActionRune{Runes: []rune{'n'}})
	if notice, _ := a.Notice(); notice != "" {
		t.Fatalf("expected CmdFindNext match toast to be suppressed, got %q", notice)
	}
	a.Dispatch(ActionRune{Runes: []rune{'N'}})
	if notice, _ := a.Notice(); notice != "" {
		t.Fatalf("expected CmdFindPrev match toast to be suppressed, got %q", notice)
	}

	// Zero-match search ALWAYS emits a StatusWarn diagnostic.
	v.Scroll.ClearSearch()
	key(a, "ctrl+f")
	typeText(a, "nonexistent-token")
	key(a, "enter")
	notice, kind := a.Notice()
	if kind != StatusWarn || !strings.Contains(notice, "no matches for: nonexistent-token") {
		t.Fatalf("zero-match search: got (%q, %v), want StatusWarn", notice, kind)
	}
}

func TestChromePolicyPasteChipSuppressionAndFallback(t *testing.T) {
	a, _ := newTestApp()
	big := strings.Repeat("x", 300)
	a.notice = ""
	a.Dispatch(ActionPaste{Text: big})

	if !strings.Contains(currentView(t, a).Prompt.RawValue(), "[pasted 300 chars") {
		t.Fatalf("expected paste chip in prompt, got %q", a.Current().Prompt.RawValue())
	}
	if notice, _ := a.Notice(); notice != "" {
		t.Fatalf("expected redundant paste info toast to be suppressed, got %q", notice)
	}

	// Fallback: when composer is hidden (e.g. ModeDashboard or reclaimed by approval on short viewport),
	// TopicPaste emits its notice.
	a.mode = ModeDashboard
	a.emitNotice(TopicPaste, "pasted 300 chars", StatusInfo)
	if notice, kind := a.Notice(); kind != StatusInfo || notice != "pasted 300 chars" {
		t.Fatalf("fallback paste notice: got (%q, %v), want emitted info notice", notice, kind)
	}
}

func TestChromePolicyInspectorToggleAndDiagnostics(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: 130, H: 30})
	v := a.Current()
	a.notice = ""

	// Wide drawer open & close suppress info notices.
	key(a, "ctrl+b")
	if !v.Inspector.Open || v.Inspector.modal {
		t.Fatalf("expected drawer open at 130x30, open=%v modal=%v", v.Inspector.Open, v.Inspector.modal)
	}
	if notice, _ := a.Notice(); notice != "" {
		t.Fatalf("expected drawer open info notice to be suppressed, got %q", notice)
	}
	key(a, "ctrl+b")
	if v.Inspector.Open {
		t.Fatal("expected drawer closed on second ctrl+b")
	}
	if notice, _ := a.Notice(); notice != "" {
		t.Fatalf("expected drawer close info notice to be suppressed, got %q", notice)
	}

	// Short modal viewport (80x4 < 5 rows): modal cannot draw, so fallback notice emits.
	a.Dispatch(ActionResize{W: 80, H: 4})
	key(a, "ctrl+b")
	if notice, kind := a.Notice(); kind != StatusInfo || !strings.Contains(notice, "modal") {
		t.Fatalf("short modal viewport fallback: got (%q, %v), want emitted info notice", notice, kind)
	}
	// Close it before testing narrow reject.
	key(a, "ctrl+b")

	// Narrow terminal (< 28 cols) always emits StatusWarn rejection.
	a.Dispatch(ActionResize{W: 24, H: 24})
	a.notice = ""
	key(a, "ctrl+b")
	if v.Inspector.Open {
		t.Fatal("expected inspector rejected below 28 cols")
	}
	if notice, kind := a.Notice(); kind != StatusWarn || !strings.Contains(notice, "too narrow") {
		t.Fatalf("narrow inspector rejection: got (%q, %v), want StatusWarn", notice, kind)
	}

	// TopicDiagnostic and StatusBlock are never suppressed even when all chrome is visible.
	a.Dispatch(ActionResize{W: 130, H: 30})
	currentView(t, a).Queue("item")
	a.emitNotice(TopicDiagnostic, "diagnostic info", StatusInfo)
	if notice, kind := a.Notice(); notice != "diagnostic info" || kind != StatusInfo {
		t.Fatalf("TopicDiagnostic was suppressed: (%q, %v)", notice, kind)
	}
	a.emitNotice(TopicQueuePaused, "blocking error", StatusBlock)
	if notice, kind := a.Notice(); notice != "blocking error" || kind != StatusBlock {
		t.Fatalf("StatusBlock was suppressed: (%q, %v)", notice, kind)
	}
}

func TestChromePolicyQueueStatusSuppressionAndFallbacks(t *testing.T) {
	t.Run("active_session_busy_submit_suppressed_when_queue_header_visible", func(t *testing.T) {
		a, _ := newTestApp()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.notice = ""
		a.noticeKind = StatusNeutral

		typeText(a, "queued follow up")
		key(a, "enter")

		if got := a.Current().Queued(); len(got) != 1 || got[0] != "queued follow up" {
			t.Fatalf("queued prompts = %v, want [queued follow up]", got)
		}
		if notice, _ := a.Notice(); notice != "" {
			t.Fatalf("expected active-session busy queue toast to be suppressed, got %q", notice)
		}
		frame := bufferString(drawAt(a, 100, 30))
		if !strings.Contains(frame, "queued (sends after turn)") {
			t.Fatalf("expected shortened busy queue header in frame:\n%s", frame)
		}
	})

	t.Run("bare_queue_command_suppressed_when_queue_header_visible", func(t *testing.T) {
		a, _ := newTestApp()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Current().Queue("first item")
		a.notice = ""
		a.noticeKind = StatusNeutral

		typeText(a, "/queue")
		key(a, "enter")
		if notice, _ := a.Notice(); notice != "" {
			t.Fatalf("expected bare /queue status toast to be suppressed while busy, got %q", notice)
		}

		// When paused while busy, bare /queue routes through TopicQueuePaused and is also suppressed.
		a.Current().SetQueuePaused(true)
		a.notice = ""
		typeText(a, "/queue")
		key(a, "enter")
		if notice, _ := a.Notice(); notice != "" {
			t.Fatalf("expected bare /queue paused toast to be suppressed when queue header is visible, got %q", notice)
		}
	})

	t.Run("short_viewport_emits_fallback_queue_status", func(t *testing.T) {
		a, _ := newTestApp()
		_ = drawAt(a, 100, 30)
		// Resize to a short terminal WITHOUT calling Draw.
		a.Dispatch(ActionResize{W: 80, H: 6})
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.notice = ""
		a.noticeKind = StatusNeutral

		typeText(a, "short viewport follow up")
		key(a, "enter")
		notice, kind := a.Notice()
		if kind != StatusInfo || !strings.Contains(notice, "queued") {
			t.Fatalf("short viewport busy submit: got (%q, %v), want StatusInfo fallback", notice, kind)
		}

		// Bare /queue also emits fallback on short viewport.
		a.notice = ""
		typeText(a, "/queue")
		key(a, "enter")
		notice, kind = a.Notice()
		if kind != StatusInfo || !strings.Contains(notice, "queued") {
			t.Fatalf("short viewport bare /queue: got (%q, %v), want StatusInfo fallback", notice, kind)
		}
	})

	t.Run("dashboard_mode_emits_fallback_queue_status", func(t *testing.T) {
		a, _ := newTestApp()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Current().Queue("dashboard item")
		a.mode = ModeDashboard
		a.notice = ""
		a.noticeKind = StatusNeutral

		a.emitNotice(TopicQueueStatus, "1 queued", StatusInfo)
		notice, kind := a.Notice()
		if kind != StatusInfo || notice != "1 queued" {
			t.Fatalf("dashboard mode TopicQueueStatus: got (%q, %v), want ('1 queued', StatusInfo)", notice, kind)
		}
	})

	t.Run("diagnostics_warnings_and_blocks_never_suppressed", func(t *testing.T) {
		a, _ := newTestApp()
		a.Dispatch(ActionResize{W: 120, H: 30})
		a.Current().Queue("item")

		a.emitNotice(TopicQueueStatus, "queue warning", StatusWarn)
		if notice, kind := a.Notice(); notice != "queue warning" || kind != StatusWarn {
			t.Fatalf("TopicQueueStatus StatusWarn was suppressed: (%q, %v)", notice, kind)
		}

		a.emitNotice(TopicQueueStatus, "queue blocked", StatusBlock)
		if notice, kind := a.Notice(); notice != "queue blocked" || kind != StatusBlock {
			t.Fatalf("TopicQueueStatus StatusBlock was suppressed: (%q, %v)", notice, kind)
		}

		a.emitNotice(TopicDiagnostic, "diagnostic message", StatusInfo)
		if notice, kind := a.Notice(); notice != "diagnostic message" || kind != StatusInfo {
			t.Fatalf("TopicDiagnostic was suppressed: (%q, %v)", notice, kind)
		}
	})
}

func TestTrimmedToggleAndInspectorFallbackCopy(t *testing.T) {
	a, _ := newTestApp()

	a.setMultiline(true)
	if notice, _ := a.Notice(); notice != "multiline on" {
		t.Fatalf("setMultiline(true) notice = %q, want %q", notice, "multiline on")
	}
	a.setMultiline(false)
	if notice, _ := a.Notice(); notice != "multiline off" {
		t.Fatalf("setMultiline(false) notice = %q, want %q", notice, "multiline off")
	}

	a.setStackWork(true)
	if notice, _ := a.Notice(); notice != "work: stacked" {
		t.Fatalf("setStackWork(true) notice = %q, want %q", notice, "work: stacked")
	}
	a.setStackWork(false)
	if notice, _ := a.Notice(); notice != "work: expanded" {
		t.Fatalf("setStackWork(false) notice = %q, want %q", notice, "work: expanded")
	}

	a.setTranscriptVerbosity(true)
	if notice, _ := a.Notice(); notice != "transcript: verbose" {
		t.Fatalf("setTranscriptVerbosity(true) notice = %q, want %q", notice, "transcript: verbose")
	}
	a.setTranscriptVerbosity(false)
	if notice, _ := a.Notice(); notice != "transcript: quiet" {
		t.Fatalf("setTranscriptVerbosity(false) notice = %q, want %q", notice, "transcript: quiet")
	}

	// Short modal viewport fallback copy.
	a.Dispatch(ActionResize{W: 80, H: 4})
	a.setInspector(true)
	if notice, _ := a.Notice(); notice != "inspector modal open" {
		t.Fatalf("short modal setInspector(true) notice = %q, want %q", notice, "inspector modal open")
	}

	// Dashboard mode wide drawer fallback copy.
	a.mode = ModeDashboard
	a.Dispatch(ActionResize{W: 130, H: 30})
	a.setInspector(true)
	if notice, _ := a.Notice(); notice != "inspector open" {
		t.Fatalf("wide fallback setInspector(true) notice = %q, want %q", notice, "inspector open")
	}
}

func TestChromeStateMatchesDrawWithAttachedImages(t *testing.T) {
	a, _ := newTestApp()
	a.Theme = unicodeDark()
	v := currentView(t, a)
	v.Status.Posture = "strict"
	for i := range 40 {
		v.Apply(ui.Event{Kind: ui.KindNotice, Text: "line " + itoa(i)})
	}
	pngBytes := makeMultimodalTestPNG(t, 12, 8)
	if _, err := v.Prompt.InsertImage(ui.ImageAttachment{
		MediaType: "image/png",
		Source:    "shot.png",
		Data:      pngBytes,
	}); err != nil {
		t.Fatalf("InsertImage: %v", err)
	}

	// Draw once to initialize scrollback, then scroll up so LatestPillVisible
	// depends directly on whether remaining transcript height >= 4.
	_ = drawAt(a, 100, 20)
	v.Scroll.ScrollBy(-10)
	if v.Scroll.Following() {
		t.Fatal("expected scrollback to be scrolled back")
	}

	// Sweep heights across the exact 4-row transcript boundary:
	// footer(1) + prompt(3) + imageStrip(1) + scrollback(3) = 8 rows total.
	// Without accounting for imageStrip, chromeStateFor thinks scrollback has 4 rows
	// and predicts LatestPillVisible=true while AgentView.Draw leaves 3 rows (false).
	for h := 6; h <= 14; h++ {
		_ = drawAt(a, 100, h)
		chrome := a.chromeStateFor(v)
		drawnPill := !v.latestPill.Empty()
		if chrome.LatestPillVisible != drawnPill {
			t.Fatalf("height %d: chromeStateFor.LatestPillVisible=%v, AgentView.Draw latestPill visible=%v",
				h, chrome.LatestPillVisible, drawnPill)
		}
	}
}
