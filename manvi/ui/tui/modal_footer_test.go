package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func setupSessionWithTranscript(t *testing.T, w, h int) (*App, *AgentView) {
	t.Helper()
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: w, H: h})
	v := currentView(t, a)
	v.Status.Posture = flags.PostureStrict
	v.Status.Model = "test-model"
	for i := 0; i < 30; i++ {
		a.Dispatch(ActionEvent{
			SessionID: v.ID,
			Event:     ui.Event{Kind: ui.KindText, Text: "transcript needle line " + itoa(i) + "\n"},
		})
	}
	return a, v
}

func assertNoModalLeakedShortcuts(t *testing.T, label, footer string) {
	t.Helper()
	for _, forbidden := range []string{
		"F1 more",
		"ctrl+p",
		"tab focus",
		"G for latest",
		"(n/N)",
		"alt+c",
		"alt+r",
	} {
		if strings.Contains(footer, forbidden) {
			t.Errorf("%s: bottom row leaked %q while modal open: %q", label, forbidden, footer)
		}
	}
}

func TestModalFooterSuppressionSessionExtras(t *testing.T) {
	t.Run("scrolled back without latest pill", func(t *testing.T) {
		// Height 7 with a 3-row composer leaves a 3-row scrollback area (< 4 rows)
		// so LatestPillVisible is false and AgentView emits "scrolled back — G for latest".
		a, v := setupSessionWithTranscript(t, 120, 7)
		_ = drawAt(a, 120, 7)
		v.Scroll.ScrollBy(-10)

		before := rowTextAt(drawAt(a, 120, 7), 120, 6)
		if !strings.Contains(before, "G for latest") {
			t.Fatalf("setup: expected 'G for latest' in footer before modal, got %q", before)
		}

		a.overlay = &Overlay{Kind: OverlayHelp, Title: "Help"}
		during := rowTextAt(drawAt(a, 120, 7), 120, 6)
		assertNoModalLeakedShortcuts(t, "scrolled-back modal", during)
		if !strings.Contains(during, string(flags.PostureStrict)) {
			t.Errorf("scrolled-back modal dropped posture: %q", during)
		}
		if !strings.Contains(during, "test-model") {
			t.Errorf("scrolled-back modal dropped model: %q", during)
		}
	})

	t.Run("active search query", func(t *testing.T) {
		a, v := setupSessionWithTranscript(t, 120, 24)
		_ = drawAt(a, 120, 24)
		v.Scroll.SetSearch("needle", a.Theme)

		before := rowTextAt(drawAt(a, 120, 24), 120, 23)
		if !strings.Contains(before, "(n/N)") {
			t.Fatalf("setup: expected '(n/N)' in footer before modal, got %q", before)
		}

		a.overlay = &Overlay{Kind: OverlaySettings, Title: "Settings"}
		during := rowTextAt(drawAt(a, 120, 24), 120, 23)
		assertNoModalLeakedShortcuts(t, "active-search modal", during)
		if !strings.Contains(during, string(flags.PostureStrict)) {
			t.Errorf("active-search modal dropped posture: %q", during)
		}
		if !strings.Contains(during, "test-model") {
			t.Errorf("active-search modal dropped model: %q", during)
		}
	})

	t.Run("pending approvals stay visible without shortcuts", func(t *testing.T) {
		a, v := setupSessionWithTranscript(t, 120, 11)
		_ = drawAt(a, 120, 11)
		v.Scroll.ScrollBy(-10)
		v.Scroll.SetSearch("needle", a.Theme)
		v.pending = []*ApprovalCard{
			NewApprovalCard(ui.Request{ID: "p1", Rule: "exec"}, make(chan ui.Decision, 1)),
			NewApprovalCard(ui.Request{ID: "p2", Rule: "exec"}, make(chan ui.Decision, 1)),
		}

		a.overlay = &Overlay{Kind: OverlayPalette, Title: "Commands"}
		during := rowTextAt(drawAt(a, 120, 11), 120, 10)
		assertNoModalLeakedShortcuts(t, "pending-approvals modal", during)
		if !strings.Contains(during, string(flags.PostureStrict)) {
			t.Errorf("pending-approvals modal dropped posture: %q", during)
		}
		if !strings.Contains(during, "2 more approval(s) waiting") {
			t.Errorf("pending-approvals modal dropped urgent approval count: %q", during)
		}
	})

	t.Run("OverlayComplete remains non-modal", func(t *testing.T) {
		a, _ := setupSessionWithTranscript(t, 120, 24)
		a.overlay = &Overlay{Kind: OverlayComplete, Title: "Complete"}
		during := rowTextAt(drawAt(a, 120, 24), 120, 23)
		if !strings.Contains(during, "F1 more") {
			t.Errorf("OverlayComplete should keep footer shortcuts, got %q", during)
		}
	})
}

func TestModalFooterSuppressionNarrowInspectorModal(t *testing.T) {
	t.Run("suppresses composer shortcuts and restores on close", func(t *testing.T) {
		a, _ := setupSessionWithTranscript(t, 80, 24)

		before := rowTextAt(drawAt(a, 80, 24), 80, 23)
		if !strings.Contains(before, "F1 more") {
			t.Fatalf("setup: expected 'F1 more' in footer before modal inspector, got %q", before)
		}

		// Ctrl+B at 80x24 opens the narrow-pane inspector modal.
		key(a, "ctrl+b")
		if !a.inspectorModalOpen() {
			t.Fatalf("setup: expected inspectorModalOpen()=true at 80x24")
		}

		during := rowTextAt(drawAt(a, 80, 24), 80, 23)
		assertNoModalLeakedShortcuts(t, "narrow inspector modal", during)
		if strings.Contains(during, "scroll up") {
			t.Errorf("narrow inspector modal leaked inspector shortcuts into footer: %q", during)
		}
		if !strings.Contains(during, string(flags.PostureStrict)) {
			t.Errorf("narrow inspector modal dropped posture: %q", during)
		}

		// Closing the inspector modal restores footer shortcuts immediately.
		key(a, "esc")
		if a.inspectorModalOpen() {
			t.Fatalf("expected inspector modal to close on Esc")
		}
		after := rowTextAt(drawAt(a, 80, 24), 80, 23)
		if !strings.Contains(after, "F1 more") {
			t.Errorf("closing narrow inspector modal did not restore footer shortcuts: %q", after)
		}
	})

	t.Run("suppresses search and scrollback hints while keeping pending approvals", func(t *testing.T) {
		a, v := setupSessionWithTranscript(t, 80, 24)
		v.Scroll.SetSearch("needle", a.Theme)
		v.pending = []*ApprovalCard{
			NewApprovalCard(ui.Request{ID: "p1", Rule: "exec"}, make(chan ui.Decision, 1)),
		}

		key(a, "ctrl+b")
		if !a.inspectorModalOpen() {
			t.Fatalf("setup: expected inspectorModalOpen()=true at 80x24")
		}

		during := rowTextAt(drawAt(a, 80, 24), 80, 23)
		assertNoModalLeakedShortcuts(t, "narrow inspector modal with extras", during)
		if !strings.Contains(during, string(flags.PostureStrict)) {
			t.Errorf("narrow inspector modal dropped posture: %q", during)
		}
		if !strings.Contains(during, "1 more approval(s) waiting") {
			t.Errorf("narrow inspector modal dropped pending approval notice: %q", during)
		}
	})
}

func TestModalFooterSuppressionDashboard(t *testing.T) {
	t.Run("empty dashboard", func(t *testing.T) {
		a, _ := newTestApp()
		a.views = nil
		a.mode = ModeDashboard
		a.Dispatch(ActionResize{W: 100, H: 24})

		before := rowTextAt(drawAt(a, 100, 24), 100, 23)
		if !strings.Contains(before, "enter open") || !strings.Contains(before, "F1 more") {
			t.Fatalf("setup: expected CtxDashboard shortcuts on empty dashboard, got %q", before)
		}

		a.overlay = &Overlay{Kind: OverlayHelp, Title: "Help"}
		during := rowTextAt(drawAt(a, 100, 24), 100, 23)
		if strings.TrimSpace(during) != "" {
			t.Errorf("empty dashboard with modal open should leave hint row blank, got %q", during)
		}

		a.overlay = nil
		after := rowTextAt(drawAt(a, 100, 24), 100, 23)
		if !strings.Contains(after, "enter open") {
			t.Errorf("closing modal on empty dashboard did not restore CtxDashboard shortcuts: %q", after)
		}
	})

	t.Run("populated dashboard", func(t *testing.T) {
		a, _ := newTestApp()
		a.mode = ModeDashboard
		a.Dispatch(ActionResize{W: 100, H: 24})

		before := rowTextAt(drawAt(a, 100, 24), 100, 23)
		if !strings.Contains(before, "enter open") || !strings.Contains(before, "F1 more") {
			t.Fatalf("setup: expected CtxDashboard shortcuts on populated dashboard, got %q", before)
		}

		a.overlay = &Overlay{Kind: OverlayPalette, Title: "Commands"}
		during := rowTextAt(drawAt(a, 100, 24), 100, 23)
		if strings.TrimSpace(during) != "" {
			t.Errorf("populated dashboard with modal open should leave hint row blank, got %q", during)
		}

		a.overlay = nil
		after := rowTextAt(drawAt(a, 100, 24), 100, 23)
		if !strings.Contains(after, "enter open") {
			t.Errorf("closing modal on populated dashboard did not restore CtxDashboard shortcuts: %q", after)
		}
	})
}

func TestModalFooterPreservesApprovalAndNonStrictBanner(t *testing.T) {
	a, v := setupSessionWithTranscript(t, 120, 24)
	v.Status.Posture = flags.PostureYolo
	v.Scroll.SetSearch("needle", a.Theme)
	v.approval = NewApprovalCard(ui.Request{ID: "a1", Rule: "exec"}, make(chan ui.Decision, 1))
	v.pending = []*ApprovalCard{
		NewApprovalCard(ui.Request{ID: "a2", Rule: "exec"}, make(chan ui.Decision, 1)),
	}

	a.overlay = &Overlay{Kind: OverlayHelp, Title: "Help"}
	buf := drawAt(a, 120, 24)
	footer := rowTextAt(buf, 120, 23)
	assertNoModalLeakedShortcuts(t, "approval + non-strict modal", footer)
	if !strings.Contains(footer, string(flags.PostureYolo)) {
		t.Errorf("expected yolo posture in footer, got %q", footer)
	}
	if !strings.Contains(footer, "1 more approval(s) waiting") {
		t.Errorf("expected pending approval count in footer, got %q", footer)
	}
	if !strings.Contains(bufferString(buf), "NON-STRICT") && !strings.Contains(strings.ToUpper(bufferString(buf)), "YOLO") {
		t.Errorf("expected non-strict posture warning to remain visible")
	}
}
