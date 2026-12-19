package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestOverlayShowsPositionAndScrollIndicatorWithoutNotes(t *testing.T) {
	th := Dark()
	th.Unicode = true

	makeItems := func(n int) []Item {
		items := make([]Item, n)
		for i := range items {
			items[i] = Item{Label: fmt.Sprintf("item-%02d", i+1), Detail: "desc", Value: fmt.Sprintf("v%d", i+1)}
		}
		return items
	}

	makeViews := func(n int) []*AgentView {
		views := make([]*AgentView, n)
		for i := range views {
			views[i] = NewAgentView(fmt.Sprintf("S%d", i+1), fmt.Sprintf("session %d", i+1))
		}
		return views
	}

	makeHistory := func(n int) []string {
		h := make([]string, n)
		for i := range h {
			h[i] = fmt.Sprintf("prompt command %d", i+1)
		}
		return h
	}

	cases := []struct {
		name string
		ov   *Overlay
	}{
		{name: "HelpOverlay", ov: HelpOverlay()},
		{name: "OverlayPalette", ov: NewOverlay(OverlayPalette, "commands", makeItems(20), true)},
		{name: "OverlaySessions", ov: SessionsOverlay(makeViews(20), 0)},
		{name: "OverlayHistory", ov: HistoryOverlay(makeHistory(20))},
		{name: "OverlayComplete", ov: NewOverlay(OverlayComplete, "complete", makeItems(20), false)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ov.notes {
				t.Fatalf("%s unexpectedly has notes=true", tc.name)
			}
			// Draw inside a short box so the list overflows.
			rect := render.Rect{X: 0, Y: 0, W: 50, H: 10}
			buf := render.NewBuffer(50, 10)
			tc.ov.Draw(buf, rect, th)

			pos := tc.ov.position()
			bottomRow := rectString(buf, render.Rect{X: rect.X, Y: rect.Bottom() - 1, W: rect.W, H: 1})
			if !strings.Contains(bottomRow, pos) {
				t.Errorf("%s bottom border %q missing position counter %q", tc.name, bottomRow, pos)
			}

			// Check for 1-column scrollbar thumb on the right inner edge (x = rect.Right() - 2).
			foundThumb := false
			for y := rect.Y + 1; y < rect.Bottom()-1; y++ {
				if buf.Cell(rect.Right()-2, y).R == '┃' {
					foundThumb = true
					break
				}
			}
			if !foundThumb {
				t.Errorf("%s overflowing list missing right-edge scrollbar thumb:\n%s", tc.name, rectString(buf, rect))
			}
		})
	}

	// Active filter on a non-overflowing result still shows filtered position counter ("1/1 of 20").
	ov := NewOverlay(OverlayPalette, "commands", makeItems(20), true)
	ov.SetFilter("item-05")
	buf := render.NewBuffer(50, 14)
	ov.Draw(buf, render.Rect{X: 0, Y: 0, W: 50, H: 14}, th)
	bottomRow := rectString(buf, render.Rect{X: 0, Y: 13, W: 50, H: 1})
	if !strings.Contains(bottomRow, "1/1 of 20") {
		t.Errorf("filtered overlay bottom border %q missing filtered position counter '1/1 of 20'", bottomRow)
	}
}
