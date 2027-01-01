package tui

import (
	"github.com/bharathvbcr/Manvi/manvi/ui/fx"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Draw paints the whole frame and returns the caret position.
func (a *App) Draw(b *render.Buffer) render.Rect {
	w, h := b.W, b.H
	a.width, a.height = w, h
	full := render.Rect{X: 0, Y: 0, W: w, H: h}
	b.ClearImages()
	b.Fill(full, ' ', a.Theme.Base())
	a.overlayRect = render.Rect{}

	if w >= inspectorMinWidth {
		if v := a.Current(); v != nil && v.Inspector != nil && v.Inspector.modal {
			v.Inspector.modal = false
		}
	}

	modalOpen := (a.overlay != nil && a.overlay.Kind != OverlayComplete) || a.inspectorModalOpen()

	var caret render.Rect
	switch {
	case a.mode == ModeDashboard:
		a.tabs = nil
		a.tabRow = render.Rect{}
		active := ""
		if v := a.Current(); v != nil {
			active = v.ID
		}
		a.dashboard.now = a.clock
		a.dashboard.modalOpen = modalOpen
		a.dashboard.Draw(b, full, a.Theme, a.views, active, a.tick, a.fxOn())
	case a.Current() != nil:
		area := full
		v := a.Current()
		if len(a.views) > 1 {
			// The session strip takes a row of its own only when there is
			// more than one session to switch between — a single session
			// keeps its transcript row rather than losing it to a strip that
			// says nothing.
			a.tabRow, area = area.SplitTop(1)
			a.tabs = DrawSessionTabBar(b, a.tabRow, a.Theme, a.views, a.active, a.tick)
		} else {
			a.tabs = nil
			a.tabRow = render.Rect{}
		}
		v.Status.TabBarVisible = len(a.tabs) > 0
		v.modalOpen = modalOpen
		caret = v.Draw(b, area, a.Theme, a.tick, a.series.Values(), a.fxOn())
	default:
		a.tabs = nil
		a.tabRow = render.Rect{}
		a.drawEmpty(b, full)
	}

	if a.inspectorModalOpen() {
		a.drawInspectorModal(b, full)
		b.ClearImagesInRect(a.overlayRect)
		caret = render.Rect{}
	}
	if a.notice != "" {
		a.drawNotice(b, full)
	}
	if a.overlay != nil {
		if c := a.drawOverlay(b, full); c.W > 0 {
			caret = c
		} else {
			caret = render.Rect{}
		}
		b.ClearImagesInRect(a.overlayRect)
		if fv := a.overlay.FileView(); fv != nil && fv.placed != nil {
			b.AddImage(*fv.placed)
		}
	}
	return caret
}

func (a *App) drawEmpty(b *render.Buffer, r render.Rect) {
	th := a.Theme
	blocks := th.LogoBlocks()

	// The idle backdrop: a rain field, drawn first so the mark and the hint
	// paint over it. Procedural per the fx package's rules — a pure function
	// of the tick — and absent entirely when animation is off or the terminal
	// cannot carry the colour.
	if a.fxOn() {
		fx.Rain{Gap: 3, Tail: 9}.Draw(b, r, a.tick, th.AccentDim, th.Bg, th.Unicode)
	}

	// The mark is centred on the pane rather than pinned to a row, and it
	// shrinks through its own rungs, so a narrow split pane gets a smaller mark
	// instead of a corrupted frame.
	size := logo.Fit(r.W, r.H, blocks)
	top := r.Y + (r.H-size.Height())/2 - 1
	if top < r.Y {
		top = r.Y
	}
	// The ribbon draws itself in when this screen appears, carries a glint now
	// and then, and answers a keypress with another. All of it is the mark's
	// own function of the tick, and with animation off it is the still mark.
	motion := logo.Motion{}
	if a.fxOn() {
		motion = logo.Motion{Live: true, Tick: a.tick, Start: a.emptyAt, Nudge: a.nudgeAt}
	}
	used := logo.DrawAt(b, render.Rect{X: r.X, Y: top, W: r.W, H: r.H - (top - r.Y)},
		th.Logo(), blocks, "the DevCouncil execution harness", motion)

	// The hint types itself out once at startup — a first-run cue that the
	// keys on it are live, timed to finish inside the first couple of seconds.
	hintText := "ctrl+n  new session      ctrl+p  commands      ctrl+q  quit"
	if a.fxOn() {
		hintText = fx.RevealText(hintText, a.tick, 0, 4)
	}
	hint := render.Styled(hintText, th.Subtle())
	if y := top + used + 1; y < r.Bottom() && hintText != "" {
		hint.Truncate(r.W).Draw(b, r.X+(r.W-hint.Width())/2, y)
	}
}

// drawInspectorModal paints the Inspector as a centered, framed overlay for
// terminals too narrow for the side-by-side drawer. The frame is recorded in
// overlayRect so clicks outside it can dismiss the modal.
func (a *App) drawInspectorModal(b *render.Buffer, r render.Rect) {
	v := a.Current()
	if v == nil || v.Inspector == nil || r.W < inspectorModalMinWidth || r.H < 5 {
		return
	}
	w := min(max(r.W*4/5, 26), r.W-2)
	if r.W*4/5 < 50 {
		w = r.W - 2
	}
	h := min(r.H*4/5, r.H-2)
	if h < 12 {
		h = max(r.H-2, 5)
	}
	modal := render.Rect{X: r.X + (r.W-w)/2, Y: r.Y + (r.H-h)/2, W: w, H: h}
	a.overlayRect = modal

	th := a.Theme
	fill := th.Base()
	box := render.Box{
		Border: borderFor(th),
		Style:  render.Style{Fg: th.Accent, Bg: th.Bg},
		Title:  render.Styled(" Inspector ", render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold}),
		Fill:   &fill,
	}
	if inner := box.Draw(b, modal); !inner.Empty() {
		v.Inspector.Draw(b, inner, th, v, true)
	}
}

func (a *App) drawNotice(b *render.Buffer, r render.Rect) {
	th := a.Theme
	style := th.Status(a.noticeKind)
	style.Bg = th.BgRaised
	text := " " + a.notice + " "
	w := render.StringWidth(text)
	if w > r.W-4 {
		w = r.W - 4
	}
	x := r.Right() - w - 2

	// On the first row of the transcript, under the session strip when there
	// is one. A transient message may cover transcript, which scrolls back. It
	// cannot cover the statement that this run's results are not strict: that
	// is drawn above the composer, at the other end of the screen.
	y := r.Y
	switch {
	case a.mode == ModeDashboard:
		// Under the dashboard's own heading, where it has always been.
		y = r.Y + 1
	case !a.tabRow.Empty():
		y = a.tabRow.Bottom()
	}
	if y >= r.Bottom() {
		y = r.Bottom() - 1
	}
	if x < r.X {
		x = r.X
	}
	row := render.Rect{X: x, Y: y, W: w, H: 1}
	b.ClearImagesInRect(row)
	b.Fill(row, ' ', style)
	render.Styled(text, style).Truncate(w).Draw(b, x, y)
}

func (a *App) drawOverlay(b *render.Buffer, r render.Rect) render.Rect {
	o := a.overlay
	// The rect is recorded as well as drawn, so the click handler tests
	// against the frame the operator is looking at rather than recomputing it.
	switch o.Kind {
	case OverlayComplete:
		// Anchored just above the drawn composer frame, where the text being
		// completed is, and capped so it never paints over the composer.
		w := r.W / 2
		if w < 40 {
			w = r.W - 4
		}
		if w > r.W-4 {
			w = r.W - 4
		}
		if w < 1 {
			w = r.W
		}
		composerTop := r.Bottom() - 4
		if v := a.Current(); v != nil && !v.promptRect.Empty() {
			composerTop = v.promptRect.Y - 1
		}
		avail := composerTop - r.Y
		if avail < 0 {
			avail = 0
		}
		h := o.Height(min(10, avail))
		if h > avail {
			h = avail
		}
		y := composerTop - h
		if y < r.Y {
			y = r.Y
		}
		a.overlayRect = render.Rect{X: r.X + 2, Y: y, W: w, H: h}
	case OverlayFileView:
		w := r.W - 4
		if w < 1 {
			w = r.W
		}
		h := r.H - 4
		if r.H <= 10 {
			h = r.H
		} else if r.H <= 14 {
			h = r.H - 2
		}
		if h < 3 {
			h = r.H
		}
		x := r.X + (r.W-w)/2
		y := r.Y + (r.H-h)/2
		a.overlayRect = render.Rect{X: x, Y: y, W: w, H: h}
		if x-r.X <= 5 && a.Current() != nil && a.Current().Approval() == nil {
			b.Fill(render.Rect{X: r.X, Y: y, W: r.W, H: h}, ' ', a.Theme.Base())
		}
	default:
		vMargin := 6
		switch {
		case r.H <= 10:
			vMargin = 0
		case r.H <= 14:
			vMargin = 2
		}
		maxH := r.H - vMargin
		if maxH < 3 {
			maxH = r.H
		}
		w := r.W * 2 / 3
		if o.Kind == OverlaySettings || o.listsCommands() {
			// Four columns and a note strip: at two-thirds of a hundred
			// columns the value column was the last thing on the row and the
			// description was cut after its first few words.
			w = r.W * 9 / 10
		}
		if w < 50 {
			w = r.W - 4
		}
		if w > r.W-4 {
			w = r.W - 4
		}
		if w < 1 {
			w = r.W
		}
		previewRows := o.noteHeight(w)
		h := min(r.H, o.heightFor(len(o.filtered), maxH, previewRows))
		x := r.X + (r.W-w)/2
		// Pin the filter to its original row as matches narrow.
		anchor := h
		if o.Searchable {
			anchor = min(r.H, o.heightFor(len(o.items), maxH, noteRows))
		}
		y := r.Y + (r.H-anchor)/3
		if y+h > r.Bottom() {
			y = r.Bottom() - h
		}
		if y < r.Y {
			y = r.Y
		}
		a.overlayRect = render.Rect{X: x, Y: y, W: w, H: h}
		// Near full width the exposed slivers only show word fragments.
		// Clear those cells for the modal's rows, leaving the footer intact.
		if x-r.X <= 5 && a.Current() != nil && a.Current().Approval() == nil {
			b.Fill(render.Rect{X: r.X, Y: y, W: r.W, H: h}, ' ', a.Theme.Base())
		}
	}
	return o.Draw(b, a.overlayRect, a.Theme)
}
