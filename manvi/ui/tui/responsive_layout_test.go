package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestResponsiveSessionTabBar(t *testing.T) {
	th := unicodeDark()

	makeViews := func(approvalIdx int) []*AgentView {
		views := make([]*AgentView, 5)
		for i := range views {
			views[i] = NewAgentView("S"+itoa(i+1), "session-long-title-"+itoa(i+1))
		}
		if approvalIdx >= 0 {
			views[approvalIdx].PushApproval(NewApprovalCard(ui.Request{
				Rule:   "shell.exec",
				Reason: "run command",
			}, make(chan ui.Decision, 1)))
		}
		return views
	}

	cases := []struct {
		name             string
		width            int
		active           int
		approvalIdx      int
		titles           []string
		wantFullTitles   bool
		wantNewButton    bool
		wantHints        bool
		wantFullHints    bool
		wantCompactHints bool
	}{
		{name: "40cols_active0_hiddenApprovalEnd", width: 40, active: 0, approvalIdx: 4},
		{name: "40cols_active2_hiddenApprovalStart", width: 40, active: 2, approvalIdx: 0},
		{name: "40cols_active4_hiddenApprovalStart", width: 40, active: 4, approvalIdx: 0},
		{name: "50cols_active3_hiddenApprovalEnd", width: 50, active: 3, approvalIdx: 0},
		{name: "70cols_active4_noHints", width: 70, active: 4, approvalIdx: 0},
		{
			name:           "80cols_3sessions_prioritizeTabsOverHints",
			width:          80,
			active:         1,
			approvalIdx:    -1,
			titles:         []string{"auth-refactor", "billing-api", "search-index"},
			wantFullTitles: true,
			wantNewButton:  true,
		},
		{
			name:           "100cols_3longSessions_prioritizeTabsOverHints",
			width:          100,
			active:         1,
			approvalIdx:    -1,
			titles:         []string{"session-long-title-1", "session-long-title-2", "session-long-title-3"},
			wantFullTitles: true,
			wantNewButton:  true,
		},
		{
			name:             "100cols_3sessions_compactHintsFallback",
			width:            100,
			active:           0,
			approvalIdx:      -1,
			titles:           []string{"auth-refactor", "billing-api", "search-idx"},
			wantFullTitles:   true,
			wantNewButton:    true,
			wantHints:        true,
			wantCompactHints: true,
		},
		{
			name:        "132cols_5longSessions_noHintCrowding",
			width:       132,
			active:      2,
			approvalIdx: -1,
		},
		{
			name:           "132cols_wide_withHints",
			width:          132,
			active:         1,
			approvalIdx:    -1,
			titles:         []string{"auth-refactor", "billing-api", "search-index"},
			wantFullTitles: true,
			wantNewButton:  true,
			wantHints:      true,
			wantFullHints:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var views []*AgentView
			if len(tc.titles) > 0 {
				views = make([]*AgentView, len(tc.titles))
				for i, title := range tc.titles {
					views[i] = NewAgentView("S"+itoa(i+1), title)
				}
			} else {
				views = makeViews(tc.approvalIdx)
			}
			b := render.NewBuffer(tc.width, 1)
			refs := DrawSessionTabBar(b, b.Bounds(), th, views, tc.active, 0)
			row := bufferString(b)

			var activeRef *TabRef
			hasNewButton := false
			maxRefRight := 0
			for i := range refs {
				if refs[i].Rect.Right() > maxRefRight {
					maxRefRight = refs[i].Rect.Right()
				}
				if refs[i].IsNewButton {
					hasNewButton = true
					continue
				}
				if refs[i].SessionIndex == tc.active {
					activeRef = &refs[i]
				}
			}
			if activeRef == nil {
				t.Fatalf("width=%d active=%d: active tab not in TabRefs %+v (row=%q)", tc.width, tc.active, refs, row)
			}
			if activeRef.Rect.X < 0 || activeRef.Rect.Right() > tc.width || activeRef.Rect.W <= 0 {
				t.Fatalf("width=%d: invalid active TabRef rect %+v", tc.width, activeRef.Rect)
			}

			// Active tab prefix "N:" must appear in the rendered row.
			wantPrefix := itoa(tc.active+1) + ":"
			if !strings.Contains(row, wantPrefix) {
				t.Fatalf("width=%d active=%d: row %q missing active prefix %q", tc.width, tc.active, row, wantPrefix)
			}

			if tc.wantFullTitles {
				for i, v := range views {
					want := itoa(i+1) + ":" + v.Title
					if !strings.Contains(row, want) {
						t.Fatalf("width=%d: expected untruncated title %q in %q", tc.width, want, row)
					}
				}
			}
			if tc.wantNewButton && !hasNewButton {
				t.Fatalf("width=%d: expected '+ New' button in TabRefs %+v (row=%q)", tc.width, refs, row)
			}

			// At 40 columns with long titles, active title should be truncated cleanly.
			if tc.width == 40 && !strings.Contains(row, "…") {
				t.Fatalf("width=40: expected truncated title with ellipsis in %q", row)
			}

			// If the approval session is not rendered, overflow warning must surface.
			if tc.approvalIdx >= 0 {
				approvalRendered := false
				for _, ref := range refs {
					if !ref.IsNewButton && ref.SessionIndex == tc.approvalIdx {
						approvalRendered = true
						break
					}
				}
				if !approvalRendered {
					if !strings.Contains(row, "+") || !strings.Contains(row, th.Glyphs().Warn+"1") {
						t.Fatalf("width=%d: hidden approval not surfaced in %q", tc.width, row)
					}
				}
			}

			hasHints := strings.Contains(row, "ctrl+t next")
			if tc.wantHints != hasHints {
				t.Fatalf("width=%d: hasHints=%v, want %v (row=%q)", tc.width, hasHints, tc.wantHints, row)
			}
			if tc.wantFullHints {
				if !strings.Contains(row, "ctrl+t next") || !strings.Contains(row, "ctrl+s switch") || !strings.Contains(row, "ctrl+g all") {
					t.Fatalf("width=%d: expected full hint strip in %q", tc.width, row)
				}
			}
			if tc.wantCompactHints {
				if !strings.Contains(row, "ctrl+t next") || !strings.Contains(row, "ctrl+s switch") || strings.Contains(row, "ctrl+g all") {
					t.Fatalf("width=%d: expected compact hint strip without 'ctrl+g all' in %q", tc.width, row)
				}
			}
			if hasHints {
				hintCol := render.StringWidth(row[:strings.Index(row, "ctrl+t next")])
				if hintCol < maxRefRight+2 {
					t.Fatalf("width=%d: hint starts at col %d, overlapping or too close to last tab end %d (row=%q)", tc.width, hintCol, maxRefRight, row)
				}
			}
		})
	}
}

func TestResponsiveLiveThoughtFallbackAndInspectorToggle(t *testing.T) {
	a, _ := newTestApp()
	a.Theme = unicodeDark()
	v := currentView(t, a)
	v.Scroll.StackWork = true
	v.Inspector.Open = true

	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindReasoning, Text: "evaluating narrow layout fallback"},
	})

	// At 100 columns (< inspectorMinWidth=116), drawerRect is empty and modal
	// is NOT auto-opened, so the compact liveThoughtPreview strip must appear
	// unobstructed while Inspector.Open stays true.
	buf := drawAt(a, 100, 24)
	frame := bufferString(buf)
	if !a.overlayRect.Empty() || !v.Inspector.rect.Empty() {
		t.Fatalf("100 cols: must not auto-open modal on narrow draw, overlay=%+v ins=%+v", a.overlayRect, v.Inspector.rect)
	}
	if !strings.Contains(frame, "evaluating narrow layout fallback") {
		t.Fatalf("100 cols: expected liveThoughtPreview strip when drawer is hidden:\n%s", frame)
	}
	if !v.Inspector.Open {
		t.Fatal("100 cols: AgentView.Draw must keep v.Inspector.Open unchanged")
	}

	// Pressing ctrl+b at 100 columns explicitly opens the modal overlay; a
	// second ctrl+b closes it and keeps live reasoning visible. Both transitions
	// are visible on screen so redundant info toasts are suppressed.
	key(a, "ctrl+b")
	if !v.Inspector.Open || !v.Inspector.modal || a.notice != "" {
		t.Fatalf("first ctrl+b at 100 cols: open=%v modal=%v notice=%q, want modal open with suppressed notice", v.Inspector.Open, v.Inspector.modal, a.notice)
	}
	key(a, "ctrl+b")
	if v.Inspector.Open || v.Inspector.modal || a.notice != "" {
		t.Fatalf("second ctrl+b at 100 cols: open=%v modal=%v notice=%q, want closed with suppressed notice", v.Inspector.Open, v.Inspector.modal, a.notice)
	}
	buf = drawAt(a, 100, 24)
	frame = bufferString(buf)
	if !strings.Contains(frame, "evaluating narrow layout fallback") {
		t.Fatalf("ctrl+b at 100 cols: live reasoning was silenced:\n%s", frame)
	}

	// Widening to 132 columns restores the Inspector drawer when open.
	v.Inspector.Open = true
	buf = drawAt(a, 132, 24)
	if v.Inspector.rect.Empty() {
		t.Fatal("132 cols: expected Inspector drawer to restore after widening")
	}
	_ = buf
}

func TestResponsiveOverlayShortViewports(t *testing.T) {
	items := []Item{
		{Label: "Alpha", Value: "alpha"},
		{Label: "Beta", Value: "beta"},
		{Label: "Gamma", Value: "gamma"},
		{Label: "Delta", Value: "delta"},
		{Label: "Epsilon", Value: "epsilon"},
	}

	cases := []struct {
		height       int
		minListItems int
	}{
		{height: 7, minListItems: 1},
		{height: 8, minListItems: 2},
		{height: 10, minListItems: 2},
		{height: 12, minListItems: 3},
		{height: 14, minListItems: 4},
		{height: 30, minListItems: 5},
	}

	for _, tc := range cases {
		t.Run("H="+itoa(tc.height), func(t *testing.T) {
			a, _ := newTestApp()
			ov := NewOverlay(OverlayPalette, "Commands", items, true)
			a.overlay = ov

			buf := drawAt(a, 80, tc.height)
			frame := bufferString(buf)

			listRect := ov.list.Rect()
			if listRect.H < tc.minListItems {
				t.Fatalf("H=%d: listRect.H = %d, want >= %d (overlayRect=%+v)", tc.height, listRect.H, tc.minListItems, a.overlayRect)
			}
			for i := 0; i < tc.minListItems; i++ {
				if !strings.Contains(frame, items[i].Label) {
					t.Fatalf("H=%d: expected item %q in frame:\n%s", tc.height, items[i].Label, frame)
				}
				if got := ov.ItemAt(listRect.X+2, listRect.Y+i); got != i {
					t.Fatalf("H=%d: ItemAt row %d = %d, want %d", tc.height, i, got, i)
				}
			}
		})
	}
}

func TestResponsiveOverlayCompleteAnchoring(t *testing.T) {
	items := []Item{
		{Label: "/help", Value: "/help"},
		{Label: "/model", Value: "/model"},
		{Label: "/theme", Value: "/theme"},
		{Label: "/clear", Value: "/clear"},
		{Label: "/compact", Value: "/compact"},
		{Label: "/settings", Value: "/settings"},
		{Label: "/sessions", Value: "/sessions"},
		{Label: "/copy", Value: "/copy"},
	}

	cases := []struct {
		name   string
		height int
		draft  string
	}{
		{name: "short12_singleline", height: 12, draft: "/"},
		{name: "short12_multiline", height: 12, draft: "line1\nline2\n/"},
		{name: "short8_singleline", height: 8, draft: "/"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			v := a.Current()
			v.Prompt.SetValue(tc.draft)
			a.overlay = NewOverlay(OverlayComplete, "Slash Commands", items, false)

			_ = drawAt(a, 80, tc.height)

			composerTop := v.promptRect.Y - 1
			if a.overlayRect.Bottom() > composerTop {
				t.Fatalf("%s: OverlayComplete rect %+v overlaps composer frame top %d (promptRect=%+v)",
					tc.name, a.overlayRect, composerTop, v.promptRect)
			}
			if a.overlayRect.Y < 0 {
				t.Fatalf("%s: OverlayComplete Y=%d < 0", tc.name, a.overlayRect.Y)
			}
		})
	}
}

func TestResponsiveScrollbackResizeAnchorsEntry(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	for i := 0; i < 12; i++ {
		s.Append(ui.Event{
			Kind: ui.KindTurnStart,
			Text: "prompt " + itoa(i),
		})
		s.Append(ui.Event{
			Kind: ui.KindText,
			Text: "ENTRY_" + itoa(i) + ": " + strings.Repeat("word ", 22),
		})
	}

	// Draw at 100 columns first.
	b100 := render.NewBuffer(100, 12)
	s.Draw(b100, b100.Bounds(), th, true)

	// Scroll up so entry K=8 sits at the top of the viewport.
	const targetEntry = 8
	targetRow := -1
	for i, r := range s.layout {
		if !r.gap && r.entry == targetEntry {
			targetRow = i
			break
		}
	}
	if targetRow < 0 {
		t.Fatalf("could not locate entry %d in initial layout", targetEntry)
	}
	s.scroll = targetRow
	s.follow = false
	s.Draw(b100, b100.Bounds(), th, true)

	// Resize to 60 columns: entry K=8 must stay at the top of the viewport.
	b60 := render.NewBuffer(60, 12)
	s.Draw(b60, b60.Bounds(), th, true)
	if s.follow {
		t.Fatal("resize must not re-enable follow mode")
	}
	if s.scroll >= len(s.layout) || s.layout[s.scroll].entry != targetEntry {
		gotEntry := -1
		if s.scroll >= 0 && s.scroll < len(s.layout) {
			gotEntry = s.layout[s.scroll].entry
		}
		t.Fatalf("after 100->60 resize: top visible entry = %d (scroll=%d), want %d", gotEntry, s.scroll, targetEntry)
	}

	// Resize back to 100 columns: entry K=8 must still stay at the top.
	s.Draw(b100, b100.Bounds(), th, true)
	if s.scroll >= len(s.layout) || s.layout[s.scroll].entry != targetEntry {
		gotEntry := -1
		if s.scroll >= 0 && s.scroll < len(s.layout) {
			gotEntry = s.layout[s.scroll].entry
		}
		t.Fatalf("after 60->100 resize: top visible entry = %d (scroll=%d), want %d", gotEntry, s.scroll, targetEntry)
	}
}
