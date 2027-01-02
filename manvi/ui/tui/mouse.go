package tui

import (
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func (a *App) scroll(t ActionScroll) []Effect {
	// The overlay comes first and unconditionally: it is the topmost
	// surface, and gating its wheel on a session existing made the palette
	// wheel-dead on the empty startup screen — the one screen where the
	// palette is the way forward.
	if a.overlay != nil {
		if a.overlay.Kind == OverlayFileView {
			if fv := a.overlay.FileView(); fv != nil {
				fv.ScrollBy(t.Delta)
			}
			return nil
		}
		if a.overlay.preview.Rect().Contains(t.X, t.Y) {
			a.overlay.scrollPreview(t.Delta)
			return nil
		}
		a.overlay.Move(sign(t.Delta))
		return nil
	}
	if a.inspectorModalOpen() {
		if ins := a.Current().Inspector; ins.Contains(t.X, t.Y) {
			ins.ScrollBy(t.Delta)
		}
		return nil
	}
	if a.mode == ModeDashboard {
		a.dashboard.Move(sign(t.Delta), len(a.views))
		return nil
	}
	v := a.Current()
	if v == nil {
		return nil
	}
	if card := v.Approval(); card != nil {
		// The card is modal for the wheel exactly as it is for keys and
		// clicks: a notch over an overflowing body scrolls the card body, and
		// otherwise moves the highlight between options. A notch is input like
		// any other, so until the card is ready for one it is dropped and
		// restarts the quiet period; it never opens the gate.
		if card.wheel() {
			if card.bodyRect.Contains(t.X, t.Y) && card.bodyTotal > card.bodyViewH {
				card.ScrollBody(t.Delta)
			} else {
				card.Next(sign(t.Delta))
			}
		}
		return nil
	}
	// The session strip is a control, not content: a wheel notch over it
	// cycles sessions, as it does over a browser's tab strip.
	if len(a.views) > 1 && a.tabRow.Contains(t.X, t.Y) {
		return a.cycleSession(sign(t.Delta))
	}
	if v.Inspector != nil && v.Inspector.Contains(t.X, t.Y) {
		v.Inspector.ScrollBy(t.Delta)
		return nil
	}
	v.Scroll.ScrollBy(t.Delta)
	return nil
}

func sign(n int) int {
	if n < 0 {
		return -1
	}
	if n > 0 {
		return 1
	}
	return 0
}

// click routes a pointer press. The grammar is uniform across surfaces, so
// the mouse is learnable from any one of them: a click moves the highlight,
// and a click on the highlighted thing — a second click — confirms it. The
// keyboard's two-step (arrows then Enter) and the pointer's are the same
// shape, which is also what keeps a stray trackpad brush from answering
// anything.
func (a *App) click(t ActionClick) []Effect {
	// An open overlay owns the pointer entirely. Clicks were dropped on the
	// floor here once, which made the palette, the pickers, and the help list
	// keyboard-only surfaces.
	if a.overlay != nil {
		o := a.overlay
		if !a.overlayRect.Contains(t.X, t.Y) {
			// Click-away dismisses, as Esc does — with the left button. Any
			// other press outside the frame is swallowed rather than
			// dismissed: it is as likely a mis-aim as an intent, and the
			// list costs a keystroke to reopen.
			if t.Button == 1 {
				a.overlay = nil
			}
			return nil
		}
		if t.Button != 1 {
			// Inside the frame a non-left press changes nothing. The
			// grammar is "left-click moves the highlight, left-click again
			// confirms", and a confirmation a middle-click can trigger is
			// one the ledger cannot tell from a deliberate one — the row it
			// would accept can be a mutating command.
			return nil
		}
		if fv := o.FileView(); fv != nil {
			if fv.mode != fileViewNormal && fv.input != nil {
				if idx, ok := fv.input.IndexAtPoint(t.X, t.Y); ok {
					fv.input.SetCursor(idx)
					return nil
				}
			}
			fv.BeginDrag(t.X, t.Y)
			return nil
		}
		if q := o.Query(); q != nil {
			if idx, ok := q.IndexAtPoint(t.X, t.Y); ok {
				q.SetCursor(idx)
				return nil
			}
		}
		idx := o.ItemAt(t.X, t.Y)
		if idx < 0 {
			// The border, title, or query field: swallowed, not dismissed —
			// a click that misses a row by one cell must not close the list.
			return nil
		}
		if o.Sel() == idx {
			// Second click on the highlighted row accepts it. A click is a
			// choice even on the row the filter highlighted, so it is recorded
			// as one: the slash dropdown runs only a row the operator chose.
			o.MoveTo(idx)
			return a.accept()
		}
		o.MoveTo(idx)
		return nil
	}

	if a.inspectorModalOpen() {
		// The modal Inspector is topmost: a click inside it belongs to it, a
		// left click outside dismisses it, and nothing reaches the session
		// underneath.
		v := a.Current()
		if !a.overlayRect.Contains(t.X, t.Y) {
			if t.Button == 1 {
				v.Inspector.Open = false
				v.Inspector.modal = false
				if v.Focus == CtxInspector {
					v.Focus = CtxPrompt
				}
			}
			return nil
		}
		if t.Button == 1 && v.Inspector.Contains(t.X, t.Y) {
			if label, text := v.Inspector.Click(t.X, t.Y, v); text != "" {
				return []Effect{EffectCopy{Text: text, Label: label}}
			}
			if !v.Inspector.Open && v.Focus == CtxInspector {
				v.Focus = CtxPrompt
			}
		}
		return nil
	}

	if a.mode == ModeDashboard {
		if t.Button != 1 {
			// Selection and open are left-button verbs, as they are in the
			// overlays.
			return nil
		}
		idx := a.dashboard.HitTest(t.X, t.Y)
		if idx < 0 {
			return nil
		}
		if idx == a.dashboard.Selected() && t.Button == 1 && a.doubleClick(t.X, t.Y) {
			// Second click on the highlighted row opens the session.
			a.showSession(idx)
			return nil
		}
		a.doubleClick(t.X, t.Y)
		a.dashboard.Select(idx)
		return nil
	}

	v := a.Current()
	if v == nil {
		return nil
	}

	// The session strip is app chrome, above the session's own layout.
	if t.Button == 1 && len(a.tabs) > 0 {
		for _, tab := range a.tabs {
			if !tab.Rect.Contains(t.X, t.Y) {
				continue
			}
			if tab.IsNewButton {
				return []Effect{EffectNewSession{}}
			}
			if tab.SessionIndex >= 0 && tab.SessionIndex < len(a.views) && a.views[tab.SessionIndex].Closing() {
				a.setNotice("session "+a.views[tab.SessionIndex].Title+" is closing", StatusInfo)
				return nil
			}
			if tab.SessionIndex != a.active {
				a.setActive(tab.SessionIndex)
			}
			return nil
		}
		if a.tabRow.Contains(t.X, t.Y) {
			return nil
		}
	}

	// An approval card is modal for the pointer exactly as it is for the
	// keyboard: until it is answered, clicks belong to it and to nothing
	// behind it.
	if card := v.Approval(); card != nil {
		// Left-button drag inside the approval card body selects text for
		// inspection without ever admitting, confirming, or denying the
		// pending decision.
		if t.Button == 1 && card.InBody(t.X, t.Y) {
			card.BeginDrag(t.X, t.Y)
			return nil
		}
		card.ClearSelection()
		// The left button only, as the overlays take it: a confirmation that a
		// middle or right press can trigger is one the ledger cannot tell from
		// a deliberate one. A press outside the card does nothing to it. One
		// inside is input like any other: until the card admits input it is
		// dropped, whether it would have moved the highlight or confirmed it,
		// and it restarts the quiet period.
		if t.Button != 1 || !card.cardRect.Contains(t.X, t.Y) || !card.admit() {
			return nil
		}
		if accept, _ := card.Click(t.X, t.Y); accept {
			return a.acceptApproval()
		}
		return nil
	}

	// Inspector Drawer owns clicks inside its pane.
	if t.Button == 1 && v.Inspector != nil && v.Inspector.Contains(t.X, t.Y) {
		v.Focus = CtxInspector
		v.Scroll.ClearSelection()
		if label, text := v.Inspector.Click(t.X, t.Y, v); text != "" {
			return []Effect{EffectCopy{Text: text, Label: label}}
		}
		if !v.Inspector.Open && v.Focus == CtxInspector {
			v.Focus = CtxPrompt
		}
		return nil
	}

	// Floating "↓ latest" jump pill when scrolled back.
	if t.Button == 1 && !v.latestPill.Empty() && v.latestPill.Contains(t.X, t.Y) {
		v.Scroll.ScrollToBottom()
		v.Scroll.ClearSelection()
		return nil
	}

	// The composer: click focuses it and puts the caret where the click
	// landed, the courtesy every text field extends.
	if t.Button == 1 && v.promptRect.Contains(t.X, t.Y) {
		v.Focus = CtxPrompt
		v.Scroll.SelectNone()
		v.Scroll.ClearSelection()
		if v.Inspector != nil {
			v.Inspector.ClearSelection()
		}
		if idx, ok := v.Prompt.IndexAtPoint(t.X, t.Y); ok {
			v.Prompt.SetCursor(idx)
		}
		return nil
	}

	// The scrollbar column is a control, not content: a press on it grabs the
	// thumb and the drag scrolls, rather than selecting transcript text. It
	// sits beside the content rect, so it is tested before the content is.
	if bar := v.Scroll.ScrollbarCol(); t.Button == 1 && bar >= 0 && t.X == bar &&
		t.Y >= v.Scroll.view.Y && t.Y < v.Scroll.view.Bottom() {
		a.dragBar = true
		v.Scroll.ScrollToFraction(scrollFraction(t.Y, v.Scroll.view))
		return nil
	}

	// Hit-tested against the rect the last frame actually drew, rather than
	// against one recomputed here. Recomputing means two versions of the layout
	// arithmetic, and the one in a click handler is the one that goes stale.
	if v.Scroll.Contains(t.X, t.Y) {
		v.Focus = CtxScrollback
		if v.Inspector != nil {
			v.Inspector.ClearSelection()
		}
		if t.Button == 3 {
			// Right-click copies active drag selection if any, else the entry under pointer.
			if drag := v.Scroll.DragSelectedText(); drag != "" {
				return []Effect{EffectCopy{Text: drag, Label: "selection"}}
			}
			if v.Scroll.SelectAt(t.Y) {
				if text := v.Scroll.SelectedText(); text != "" {
					return []Effect{EffectCopy{Text: text}}
				}
				a.noticeNothingToCopy(v)
			}
			return nil
		}
		if t.Button == 0 || t.Button == 1 {
			// Single click on a work capsule header immediately expands/collapses it.
			if capStart := v.Scroll.CapsuleAt(t.Y); capStart >= 0 {
				v.Scroll.SelectAt(t.Y)
				v.Scroll.ClearSelection()
				v.Scroll.ToggleCapsule(capStart)
				a.clickCount = 0
				return nil
			}
			clicks := a.registerClick(t.X, t.Y)
			col := v.Scroll.ColAt(t.X)
			if col < gutter {
				if v.Scroll.SelectAt(t.Y) && clicks >= 2 {
					v.Scroll.ClearSelection()
					v.Scroll.ToggleFold()
					a.clickCount = 0
					return nil
				}
				if t.Button == 1 {
					v.Scroll.BeginDrag(t.X, t.Y)
				}
				return nil
			}
			v.Scroll.SelectAt(t.Y)
			if t.Button == 1 {
				switch (clicks - 1) % 3 {
				case 0:
					v.Scroll.BeginDrag(t.X, t.Y)
				case 1:
					if !v.Scroll.SelectWordAt(t.X, t.Y) {
						v.Scroll.BeginDrag(t.X, t.Y)
					}
				case 2:
					if !v.Scroll.SelectLogicalLineAt(t.X, t.Y) {
						v.Scroll.BeginDrag(t.X, t.Y)
					}
				}
			}
		}
		return nil
	}

	v.Focus = CtxPrompt
	v.Scroll.SelectNone()
	v.Scroll.ClearSelection()
	if v.Inspector != nil {
		v.Inspector.ClearSelection()
	}
	return nil
}

// motion handles the pointer moving: a scrollbar drag or text selection drag
// in progress, or a hover crossing the rows of whatever surface is on top.
func (a *App) motion(t ActionMotion) []Effect {
	if a.dragBar {
		if v := a.Current(); v != nil && v.Scroll.ScrollbarCol() >= 0 {
			v.Scroll.ScrollToFraction(scrollFraction(t.Y, v.Scroll.view))
		}
		return nil
	}
	if t.Button == 1 {
		if a.overlay != nil {
			if fv := a.overlay.FileView(); fv != nil && fv.Dragging() {
				fv.UpdateDrag(t.X, t.Y)
			}
			return nil
		}
		if a.inspectorModalOpen() {
			a.Current().Inspector.UpdateDrag(t.X, t.Y)
			return nil
		}
		if v := a.Current(); v != nil && a.overlay == nil && a.mode == ModeSession {
			if card := v.Approval(); card != nil {
				if card.Dragging() {
					card.UpdateDrag(t.X, t.Y)
				}
				return nil
			}
			if v.Inspector != nil && v.Inspector.Dragging() {
				v.Inspector.UpdateDrag(t.X, t.Y)
				return nil
			}
			v.Scroll.UpdateDrag(t.X, t.Y)
		}
		return nil
	}
	if t.Button != 0 {
		return nil
	}
	if a.overlay != nil {
		a.overlay.HoverAt(t.X, t.Y)
		return nil
	}
	if a.mode == ModeDashboard {
		a.dashboard.HoverAt(t.X, t.Y)
		return nil
	}
	if v := a.Current(); v != nil && v.Approval() == nil {
		v.Scroll.HoverAt(t.X, t.Y)
	}
	return nil
}

// scrollFraction maps a row inside the transcript viewport to a fraction of
// the scroll travel, for a dragged thumb.
func scrollFraction(y int, view render.Rect) float64 {
	if view.H <= 1 {
		return 0
	}
	return float64(y-view.Y) / float64(view.H-1)
}

// registerClick tracks consecutive clicks at the same cell within DoublePress
// and returns the 1-based click count (1 = single, 2 = double, 3 = triple).
func (a *App) registerClick(x, y int) int {
	now := a.clock()
	if x == a.lastClickX && y == a.lastClickY && now.Sub(a.lastClick) < DoublePress {
		a.clickCount++
	} else {
		a.clickCount = 1
	}
	a.lastClick, a.lastClickX, a.lastClickY = now, x, y
	return a.clickCount
}

// doubleClick reports whether this press is the second at the same cell
// within the confirmation window, and records it either way.
func (a *App) doubleClick(x, y int) bool {
	return a.registerClick(x, y) >= 2
}
