package tui

import "github.com/bharathvbcr/Manvi/manvi/ui/render"

// ChromeState describes which persistent chrome regions are visible for a
// session on the current frame. Both layout rendering (App.Draw /
// AgentView.Draw) and transient notice routing (emitNotice) consult this state
// so each status signal has a single visible owner.
type ChromeState struct {
	TabBarVisible       bool
	LatestPillVisible   bool
	QueueHeaderVisible  bool
	SearchFooterVisible bool
	InspectorVisible    bool
	PromptVisible       bool
}

// NoticeTopic classifies transient notices so the chrome-ownership policy can
// suppress notices whose owning persistent chrome region is already visible
// for the active session, while always emitting diagnostics and fallbacks.
type NoticeTopic int

// Notice topics governed by the chrome-ownership policy.
const (
	TopicDiagnostic NoticeTopic = iota
	TopicQueuePaused
	TopicQueueStatus
	TopicSearchMatch
	TopicPaste
	TopicInspectorToggle
)

// latestPillLabel returns the text of the floating scrollback jump pill.
func latestPillLabel(unicode bool) string {
	if !unicode {
		return " v latest "
	}
	return " ↓ latest "
}

// canRenderLatestPill reports whether the floating "↓ latest" pill fits inside
// the scrollback area for a scrolled-back transcript.
func canRenderLatestPill(following bool, area render.Rect, unicode bool) bool {
	if following || area.H < 4 || area.W < 24 {
		return false
	}
	pw := render.StringWidth(latestPillLabel(unicode))
	px := area.Right() - pw - 2
	py := area.Bottom() - 1
	return px >= area.X && py >= area.Y
}

// inspectorDrawerWidth returns the width of the side-by-side Inspector drawer
// for an available session width.
func inspectorDrawerWidth(areaW int) int {
	dw := areaW * 38 / 100
	if dw < 40 {
		dw = 40
	}
	if dw > 68 {
		dw = 68
	}
	return dw
}

// canRenderInspectorDrawer reports whether the side-by-side Inspector drawer
// can render at the given terminal width.
func canRenderInspectorDrawer(w int) bool {
	return w >= inspectorMinWidth
}

// canRenderInspectorModal reports whether the centered modal Inspector overlay
// can render at the given terminal dimensions.
func canRenderInspectorModal(w, h int) bool {
	return w >= inspectorModalMinWidth && h >= 5
}

// effectiveViewport returns the current terminal dimensions, falling back to a
// standard wide viewport for any dimension not yet initialized by ActionResize
// or Draw.
func (a *App) effectiveViewport() (int, int) {
	w, h := a.width, a.height
	if w <= 0 {
		w = 120
	}
	if h <= 0 {
		h = 30
	}
	return w, h
}

// chromeStateFor computes the live ChromeState for target using current App
// dimensions, mode, and view state rather than rects cached from the previous
// Draw pass.
func (a *App) chromeStateFor(target *AgentView) ChromeState {
	var st ChromeState
	if target == nil || a.mode != ModeSession || a.Current() != target {
		return st
	}

	w, h := a.effectiveViewport()
	full := render.Rect{X: 0, Y: 0, W: w, H: h}
	area := full

	if len(a.views) > 1 && area.W > 2 && area.H > 0 {
		st.TabBarVisible = true
		_, area = area.SplitTop(1)
	}

	var footer render.Rect
	area, footer = area.SplitBottom(1)

	drawerVisible := target.Inspector != nil && target.Inspector.Open && canRenderInspectorDrawer(area.W)
	if drawerVisible {
		area, _ = area.SplitRight(inspectorDrawerWidth(area.W))
	}
	modalVisible := a.overlay == nil &&
		target.Inspector != nil && target.Inspector.Open && target.Inspector.modal &&
		target.activeCard() == nil &&
		!canRenderInspectorDrawer(w) && canRenderInspectorModal(w, h)
	st.InspectorVisible = drawerVisible || modalVisible

	if m := sessionMargin(area.W); m > 0 {
		area = area.Pad(0, m, 0, m)
	}

	hasAlerts := len(CollectSafetyAlerts(target.Status, target.err)) > 0
	room := area.H
	if hasAlerts {
		room--
	}

	fallbackInFooter := false
	if card := target.activeCard(); card != nil {
		promptH := target.promptHeight(area.W) + 2
		if promptH > room/2 {
			promptH = room / 2
		}
		if promptH < 3 {
			promptH = 3
		}
		if promptH > room {
			promptH = max(room, 0)
		}

		switch {
		case area.H < 3:
			if area.H >= 1 {
				area, _ = area.SplitBottom(1)
			} else if !footer.Empty() {
				fallbackInFooter = true
			}
		case area.H <= 6:
			if hasAlerts {
				_, area = area.SplitTop(1)
			}
			ch := card.Height(a.Theme, area.W)
			if ch > area.H {
				ch = area.H
			}
			area, _ = area.SplitBottom(ch)
		default:
			if promptH > 0 && room-promptH >= 7 {
				var pr render.Rect
				area, pr = area.SplitBottom(promptH)
				st.PromptVisible = !pr.Empty()
			}
			if hasAlerts && area.H > 3 {
				area, _ = area.SplitBottom(1)
			}
			if len(target.queued) > 0 {
				qh := min(len(target.queued), 3) + 1
				if area.H-qh >= 9 {
					var queue render.Rect
					area, queue = area.SplitBottom(qh)
					st.QueueHeaderVisible = !queue.Empty() && queue.W > 2
				}
			}
			if area.H > composerGapMinRows {
				area, _ = area.SplitBottom(1)
			}
			ch := card.Height(a.Theme, area.W)
			if area.H >= 9 && ch > area.H-2 {
				ch = area.H - 2
			} else if area.H >= 7 && ch > area.H-1 {
				ch = area.H - 1
			} else if ch > area.H {
				ch = area.H
			}
			area, _ = area.SplitBottom(ch)
		}
	} else {
		promptH := target.promptHeight(area.W) + 2
		if promptH > room/2 {
			promptH = room / 2
		}
		if promptH < 3 {
			promptH = 3
		}
		if promptH > room {
			promptH = max(room, 0)
		}
		var pr render.Rect
		area, pr = area.SplitBottom(promptH)
		st.PromptVisible = !pr.Empty()

		if hasAlerts && area.H >= 1 {
			area, _ = area.SplitBottom(1)
		}

		if target.Prompt != nil && len(target.Prompt.InspectImages()) > 0 && area.H > 3 {
			area, _ = area.SplitBottom(1)
		}

		if len(target.queued) > 0 && area.H > 4 {
			qh := min(len(target.queued), 3) + 1
			var queue render.Rect
			area, queue = area.SplitBottom(qh)
			st.QueueHeaderVisible = !queue.Empty() && queue.W > 2
		}

		spaced := false
		if target.Status.Busy && area.H > 4 {
			area, _ = area.SplitBottom(1)
			if target.shouldShowLiveThoughtPreview(a.Theme, drawerVisible, area.W, area.H) {
				area, _ = area.SplitBottom(1)
			}
			if area.H > 8 {
				area, _ = area.SplitBottom(1)
				spaced = true
			}
		}
		if !spaced && area.H > composerGapMinRows {
			area, _ = area.SplitBottom(1)
		}
	}

	if target.Scroll != nil {
		st.LatestPillVisible = canRenderLatestPill(target.Scroll.Following(), area, a.Theme.Unicode)
		st.SearchFooterVisible = !fallbackInFooter && !footer.Empty() && target.Scroll.SearchQuery() != ""
	}
	return st
}

// shouldSuppressNotice decides whether a transient notice for target is
// redundant because its owning persistent chrome region is already visible.
func (a *App) shouldSuppressNotice(target *AgentView, topic NoticeTopic, kind StatusKind) bool {
	// Diagnostics and blocking errors are never suppressed.
	if topic == TopicDiagnostic || kind == StatusBlock {
		return false
	}
	if target == nil || a.mode != ModeSession || a.Current() != target {
		return false
	}

	chrome := a.chromeStateFor(target)
	switch topic {
	case TopicQueuePaused:
		// Active-session queue pauses are rendered directly in drawQueue's
		// warning header with the exact /queue commands; background sessions
		// and viewports too small for the queue panel still emit the toast.
		return chrome.QueueHeaderVisible
	case TopicQueueStatus:
		if kind == StatusWarn {
			return false
		}
		return chrome.QueueHeaderVisible
	case TopicSearchMatch:
		if kind == StatusWarn {
			return false
		}
		return chrome.SearchFooterVisible
	case TopicPaste:
		if kind == StatusWarn {
			return false
		}
		return chrome.PromptVisible
	case TopicInspectorToggle:
		if kind == StatusWarn {
			return false
		}
		if target.Inspector != nil && target.Inspector.Open {
			return chrome.InspectorVisible
		}
		// Closing the inspector is visually evident whenever the viewport can
		// render the drawer or modal overlay.
		w, h := a.effectiveViewport()
		return canRenderInspectorDrawer(w) || canRenderInspectorModal(w, h)
	default:
		return false
	}
}
