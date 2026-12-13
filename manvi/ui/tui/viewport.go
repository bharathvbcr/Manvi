package tui

import "github.com/bharathvbcr/Manvi/manvi/ui/render"

// viewport records a vertically scrollable surface's last-rendered geometry
// and translates screen pointer coordinates back into absolute item or
// wrapped-line indices.
//
// The zero value represents an unrendered, non-hit-testable viewport and
// requires no heap allocations.
type viewport struct {
	rect      render.Rect
	rowHeight int
	count     int
	top       int
}

// viewportTop computes the first visible item index so that selected stays
// within [top, top+visible).
func viewportTop(selected, count, visible int) int {
	if count <= 0 || visible <= 0 {
		return 0
	}
	if selected < 0 {
		selected = 0
	}
	if selected >= count {
		selected = count - 1
	}
	top := 0
	if selected >= visible {
		top = selected - visible + 1
	}
	if maxTop := count - visible; maxTop < 0 {
		top = 0
	} else if top > maxTop {
		top = maxTop
	}
	return top
}

// Reset clears the recorded frame geometry so subsequent hit tests return -1.
func (v *viewport) Reset() {
	*v = viewport{}
}

// Set records the rendered viewport bounds, row height, total item count, and
// top scroll offset for the current frame. If the viewport cannot fit at least
// one full row or has no items, it resets to an empty state.
func (v *viewport) Set(rect render.Rect, rowHeight, count, top int) {
	if rect.Empty() || rowHeight <= 0 || count <= 0 {
		v.Reset()
		return
	}
	fit := rect.H / rowHeight
	if fit <= 0 {
		v.Reset()
		return
	}
	if top < 0 {
		top = 0
	}
	if maxTop := max(0, count-fit); top > maxTop {
		top = maxTop
	}
	v.rect = rect
	v.rowHeight = rowHeight
	v.count = count
	v.top = top
}

// Update computes the vertical window top offset for selected within rect,
// records the resulting frame geometry, and returns the top offset.
func (v *viewport) Update(rect render.Rect, rowHeight, count, selected int) int {
	if rect.Empty() || rowHeight <= 0 || count <= 0 {
		v.Reset()
		return 0
	}
	fit := rect.H / rowHeight
	if fit <= 0 {
		v.Reset()
		return 0
	}
	top := viewportTop(selected, count, fit)
	v.Set(rect, rowHeight, count, top)
	return top
}

// HitTest maps a screen point (x, y) to the absolute item or line index under
// it, or -1 if the point falls outside the rendered rows (including partial
// trailing rows used for overflow indicators).
func (v *viewport) HitTest(x, y int) int {
	if v.rect.Empty() || v.rowHeight <= 0 || v.count <= 0 || !v.rect.Contains(x, y) {
		return -1
	}
	fit := v.rect.H / v.rowHeight
	if fit <= 0 {
		return -1
	}
	rel := (y - v.rect.Y) / v.rowHeight
	if rel < 0 || rel >= fit {
		return -1
	}
	idx := v.top + rel
	if idx < 0 || idx >= v.count {
		return -1
	}
	return idx
}

// Rect returns the last-recorded viewport bounds.
func (v *viewport) Rect() render.Rect { return v.rect }

// Top returns the last-recorded top scroll offset.
func (v *viewport) Top() int { return v.top }

// Count returns the last-recorded total item count.
func (v *viewport) Count() int { return v.count }

// RowHeight returns the last-recorded height per item row.
func (v *viewport) RowHeight() int { return v.rowHeight }

// Capacity returns the maximum number of full rows that fit in the viewport.
func (v *viewport) Capacity() int {
	if v.rect.Empty() || v.rowHeight <= 0 {
		return 0
	}
	return v.rect.H / v.rowHeight
}

// Visible returns the number of items actually rendered in the last frame.
func (v *viewport) Visible() int {
	cap := v.Capacity()
	if cap <= 0 || v.count <= v.top {
		return 0
	}
	return min(cap, v.count-v.top)
}

// RowRect returns the screen rectangle for absolute item index idx if it was
// rendered in the last frame.
func (v *viewport) RowRect(idx int) (render.Rect, bool) {
	vis := v.Visible()
	if vis <= 0 || idx < v.top || idx >= v.top+vis {
		return render.Rect{}, false
	}
	return render.Rect{
		X: v.rect.X,
		Y: v.rect.Y + (idx-v.top)*v.rowHeight,
		W: v.rect.W,
		H: v.rowHeight,
	}, true
}
