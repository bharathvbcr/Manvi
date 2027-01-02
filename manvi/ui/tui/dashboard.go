package tui

import (
	"slices"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/fx"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Dashboard is the AppView-level surface: every session at once.
//
// It exists because the harness fans out. A planner spawns search agents and an
// orchestrator spawns builders, each holding a lease on a task, and the
// question an operator actually has is not "what is this session doing" but
// "which of these is blocked on me, which is burning tokens, and which is
// holding which task". A single-session view cannot answer
// any of those.
type Dashboard struct {
	sel int
	// hover is the row under the pointer plus one, so the zero value means
	// "no hover". It is drawn apart from the selection for the same reason
	// the overlays keep the two apart: the pointer shows where a click would
	// land, the selection is what Enter opens, and conflating them means the
	// highlight jumps away from a keyboard user's own navigation every time
	// the mouse moves.
	hover int
	// view records the rendered session list window and row geometry from the
	// last frame. Hit-testing reads this record rather than recomputing the
	// layout — two copies of the same arithmetic are how a click lands on
	// the row beside the one under the pointer, and the recomputed copy is
	// the one that goes stale.
	view    viewport
	preview dashboardPreviewCache
	// now is the app's clock, lent before each draw; nil is the wall clock.
	now func() time.Time
}

type dashboardPreviewCache struct {
	sessionID   string
	entryCount  int
	dropped     int
	lastEntry   *Entry
	lastTextLen int
	lastResult  *Entry
	width       int
	theme       string
	limit       int
	lines       []render.Line
	valid       bool
}

// Clamp keeps the selection inside the list.
func (d *Dashboard) Clamp(n int) {
	if d.sel >= n {
		d.sel = n - 1
	}
	if d.sel < 0 {
		d.sel = 0
	}
}

// Move changes the highlighted session.
func (d *Dashboard) Move(delta, n int) {
	if n == 0 {
		return
	}
	d.sel = (d.sel + delta + n) % n
}

// Selected is the highlighted index.
func (d *Dashboard) Selected() int { return d.sel }

// Select sets the highlighted index.
func (d *Dashboard) Select(i int) { d.sel = i }

// Invalidate drops the recorded geometry because the session list changed.
// The record describes the frame that drew it; a session added or removed
// makes that frame a lie about the index a click would select, so the record
// dies with the membership and the next draw rebuilds it.
func (d *Dashboard) Invalidate() {
	d.view.Reset()
	d.hover = 0
	d.preview = dashboardPreviewCache{}
}

// Page moves the highlight by a screenful of rows, for pgup/pgdn. The page is
// the count of rows the last frame fit, so a page key moves exactly as far as
// the screen it was pressed on showed; before the first frame it falls back
// to a single step rather than doing nothing.
func (d *Dashboard) Page(delta, n int) {
	page := d.view.Visible()
	if page < 1 {
		page = 1
	}
	d.Move(delta*page, n)
}

// HoverAt moves the pointer highlight to the row under (x,y), reporting
// whether it moved. The caller repaints only on a true return, so a pointer
// crossing cells within one row costs no frame.
func (d *Dashboard) HoverAt(x, y int) bool {
	idx := d.HitTest(x, y) + 1
	if idx == d.hover {
		return false
	}
	d.hover = idx
	return true
}

// HitTest maps a point to the session whose row it is on, or -1.
//
// It reads the viewport the last frame drew rather than recomputing the
// layout. The overflow line ("… N more") is not a row, so a click on it hits
// nothing — when this was computed from padding arithmetic it resolved to a
// session that had never been on screen, and a click there selected that
// session sight unseen.
func (d *Dashboard) HitTest(x, y int) int {
	return d.view.HitTest(x, y)
}

// rowHeight is how many rows one session occupies.
const rowHeight = 2

// dashboardMinSplitWidth is the narrowest terminal width that splits the
// dashboard into a 55% session list and 45% live preview pane.
const dashboardMinSplitWidth = 116

// Draw paints the session list.
//
// fxOn animates the header: the mark carries a wave of the gradient's second
// colour, and the blocked count breathes — the two header elements an
// operator glances at, given life without moving a single cell of the list
// itself.
func (d *Dashboard) Draw(b *render.Buffer, r render.Rect, th Theme, views []*AgentView, active string, tick int, fxOn bool) {
	// Nothing drawn means nothing hit-testable: the record must not outlive
	// the frame it describes.
	d.view.Reset()
	if r.Empty() {
		return
	}
	g := th.Glyphs()
	b.Fill(r, ' ', th.Base())

	area := r
	// A blocked session is the only thing on this screen that needs an
	// operator's hands, so it is counted in the header rather than only marked
	// in its row.
	blocked := 0
	for _, v := range views {
		if v.Approval() != nil {
			blocked++
		}
	}
	headerH := 1
	if blocked > 0 {
		headerH = 2
	}
	header, area := area.SplitTop(headerH)
	var title render.Line
	switch {
	case fxOn && th.Unicode && th.Name != "plain":
		title = fx.GradientSweep("  manvi", th.Accent, th.Info, tick, render.Bold)
	case th.Unicode && th.Name != "plain":
		title = render.GradientLine("  manvi", th.Accent, th.Info, render.Bold)
	default:
		title = render.Styled("  manvi", th.AccentStyle())
	}
	title = title.Append("   "+itoa(len(views))+" session(s)", th.Subtle())
	title.DrawIn(b, render.Rect{X: header.X, Y: header.Y, W: header.W, H: 1})

	if blocked > 0 {
		blockedStyle := th.Status(StatusWarn).With(render.Bold)
		if fxOn {
			// The one number on this screen that asks for hands: it breathes.
			blockedStyle.Fg = th.Fg.Blend(th.FgSubtle, fx.Pulse(tick, 18)*0.5)
		}
		render.Styled("  "+g.Warn+" "+itoa(blocked)+" session(s) blocked on you", blockedStyle).
			DrawIn(b, render.Rect{X: header.X, Y: header.Y + 1, W: header.W, H: 1})
	}

	area, hints := area.SplitBottom(1)

	dashAlerts := CollectDashboardSafetyAlerts(views)
	if len(dashAlerts) > 0 && area.H >= 2 {
		var rail render.Rect
		rail, area = area.SplitTop(1)
		drawAlertRail(b, rail, th, dashAlerts)
	}

	if len(views) == 0 {
		body := area.Pad(1, 2, 1, 2)
		render.Styled("no sessions "+g.Dash+" ctrl+n to start one", th.Subtle()).
			DrawIn(b, render.Rect{X: body.X, Y: body.Y, W: body.W, H: 1})
		DrawShortcutBar(b, hints, th, CtxDashboard)
		return
	}

	listArea := area
	var divArea, previewArea render.Rect
	if r.W >= dashboardMinSplitWidth {
		leftW := area.W * 55 / 100
		var rightArea render.Rect
		listArea, rightArea = area.SplitLeft(leftW)
		divArea, previewArea = rightArea.SplitLeft(1)
	}
	body := listArea.Pad(1, 1, 1, 1)

	now := clockOr(d.now)

	// The window follows the selection, so a fleet wider than the screen
	// stays navigable: without it the highlight — and the session Enter
	// opens — walks off the bottom of the list into rows nobody can see,
	// and the overflow line stands in for sessions the dashboard exists to
	// show.
	listRect := render.Rect{X: listArea.X, Y: body.Y, W: listArea.W, H: body.H}
	top := d.view.Update(listRect, rowHeight, len(views), d.sel)
	if top > 0 {
		render.Styled(g.Ellipsis+" "+itoa(top)+" above", th.Subtle()).
			DrawIn(b, render.Rect{X: body.X, Y: body.Y - 1, W: body.W, H: 1})
	}

	for i := top; i < len(views); i++ {
		v := views[i]
		y := body.Y + (i-top)*rowHeight
		if y+1 >= body.Bottom() {
			render.Styled(g.Ellipsis+" "+itoa(len(views)-i)+" more", th.Subtle()).
				DrawIn(b, render.Rect{X: body.X, Y: y, W: body.W, H: 1})
			break
		}
		selected := i == d.sel
		hovered := d.hover == i+1
		rowRect := render.Rect{X: listArea.X, Y: y, W: listArea.W, H: rowHeight}
		rowStyle := func(s render.Style) render.Style {
			if selected {
				return th.SelectionStyle(s)
			}
			if hovered {
				return th.HoverStyle(s)
			}
			return s
		}
		if selected {
			b.Fill(rowRect, ' ', th.SelectionStyle(render.Style{Bg: th.Bg}))
		} else if hovered {
			b.Fill(rowRect, ' ', th.HoverStyle(render.Style{Bg: th.Bg}))
		}

		nameStyle := rowStyle(render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold})
		metaStyle := rowStyle(render.Style{Fg: th.FgMuted, Bg: th.Bg})

		// State chip.
		chip, chipStyle := "idle", rowStyle(render.Style{Fg: th.FgSubtle, Bg: th.Bg})
		switch {
		case v.Closing():
			chip = render.Spinner(g.Spinner, tick) + " closing"
			chipStyle = rowStyle(render.Style{Fg: th.Status(StatusWarn).Fg, Bg: th.Bg, Attrs: render.Bold})
		case v.Approval() != nil:
			chip = "blocked"
			chipStyle = rowStyle(render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold})
		case v.Status.ScheduledState == "approval_waiting" || v.Status.DaemonParkedApprovals > 0:
			chip = "approval_waiting"
			chipStyle = rowStyle(render.Style{Fg: th.Status(StatusWarn).Fg, Bg: th.Bg, Attrs: render.Bold})
		case v.Error() != "":
			chip = "error"
			chipStyle = rowStyle(render.Style{Fg: th.Danger, Bg: th.Bg, Attrs: render.Bold})
		case v.Status.Busy && v.Status.BusyLabel == "cancelling":
			chip = render.Spinner(g.Spinner, tick) + " cancelling"
			chipStyle = rowStyle(render.Style{Fg: th.Status(StatusWarn).Fg, Bg: th.Bg, Attrs: render.Bold})
		case v.Status.Busy:
			chip = render.Spinner(g.Spinner, tick) + " busy"
			chipStyle = rowStyle(render.Style{Fg: th.Accent, Bg: th.Bg, Attrs: render.Bold})
		}

		// Keep keyboard selection (g.Prompt) distinct from the active-session
		// caret (g.Caret) while keeping the leading gutter 2 columns wide.
		marker := "  "
		switch {
		case v.ID == active && selected:
			marker = g.Caret + g.Prompt
		case selected:
			marker = g.Prompt + " "
		case v.ID == active:
			marker = g.Caret + " "
		}
		chipText := " " + chip + " "
		chipW := max(9, render.StringWidth(chipText))
		line := render.Styled(marker, rowStyle(render.Style{Fg: th.Accent, Bg: th.Bg})).
			Append(render.PadWidth(chipText, chipW), chipStyle).
			Append(" ", metaStyle).
			Append(render.TruncateWidth(v.Title, 32, g.Ellipsis), nameStyle)
		if v.Status.TaskID != "" {
			line = line.Append("  "+v.Status.TaskID, rowStyle(render.Style{Fg: th.Info, Bg: th.Bg}))
		}
		th.TruncateLine(line, body.W).Draw(b, body.X, y)

		// Second row: safety signals lead so narrow 60-col rows never clip
		// degraded checks or errors behind model/token telemetry.
		meta := render.Styled("     ", metaStyle)
		unrun, outcomes := ui.SplitDegraded(beyondPostureDegraded(v.Status.Posture, v.Status.Degraded))
		if len(unrun) > 0 {
			meta = meta.Append(g.Degraded+" "+itoa(len(unrun))+" unrun  ",
				rowStyle(th.Status(StatusDegraded)))
		}
		if len(outcomes) > 0 {
			meta = meta.Append(g.Degraded+" "+itoa(len(outcomes))+" not clean  ",
				rowStyle(th.Status(StatusDegraded)))
		}
		if v.Error() != "" {
			meta = meta.Append(render.TruncateWidth(oneLineAlert(v.Error()), 40, g.Ellipsis)+"  ",
				rowStyle(render.Style{Fg: th.Danger, Bg: th.Bg}))
		}
		if v.Status.Model != "" {
			meta = meta.Append(v.Status.Model+"  ", metaStyle)
		}
		if v.Status.InputTokens > 0 || v.Status.OutputTokens > 0 {
			meta = meta.Append(compactCount(v.Status.InputTokens)+g.ArrowDown+" "+
				compactCount(v.Status.OutputTokens)+g.ArrowUp+"  ", metaStyle)
		}
		if v.Status.Grants > 0 {
			meta = meta.Append(g.Granted+" "+itoa(v.Status.Grants)+" granted  ",
				rowStyle(render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold}))
		}
		if !v.Activity().IsZero() {
			// shortDuration answers "just now" under a second, which is already
			// a whole phrase: with the suffix it read "just now ago".
			age := shortDuration(now.Sub(v.Activity()))
			if age != "just now" {
				age += " ago"
			}
			meta = meta.Append(age, rowStyle(render.Style{Fg: th.FgSubtle, Bg: th.Bg}))
		}
		th.TruncateLine(meta, body.W).Draw(b, body.X, y+1)
	}

	if !divArea.Empty() && body.H > 0 {
		divStyle := render.Style{Fg: th.ruleColor(), Bg: th.Bg}
		for y := divArea.Y; y < divArea.Bottom(); y++ {
			b.SetString(divArea.X, y, g.VBar, divStyle)
		}
	}
	if !previewArea.Empty() && body.H > 0 && d.sel >= 0 && d.sel < len(views) {
		d.drawPreview(b, previewArea, th, views[d.sel], now)
	}

	DrawShortcutBar(b, hints, th, CtxDashboard)
}

func (d *Dashboard) drawPreview(b *render.Buffer, r render.Rect, th Theme, v *AgentView, now time.Time) {
	if v == nil || r.Empty() {
		return
	}
	pane := r.Pad(1, 1, 1, 1)
	if pane.Empty() || pane.W < 12 {
		return
	}
	g := th.Glyphs()
	var lines []render.Line

	st := v.Status
	strict, why := st.StrictSummary()
	postureStyle := th.Strong()
	if !strict {
		postureStyle = th.Status(StatusWarn).With(render.Bold)
	}
	postureLine := render.Styled("Posture  ", th.Subtle()).Append(g.OrDash(st.Posture), postureStyle)
	if !strict && why != "" {
		postureLine = postureLine.Append(" ("+why+")", th.Status(StatusWarn))
	}
	lines = append(lines, postureLine)

	unrun, outcomes := ui.SplitDegraded(beyondPostureDegraded(st.Posture, st.Degraded))
	if summary := summarizeDegraded(unrun, 2); summary != "" {
		lines = append(lines, render.WrapText("Unrun: "+summary, pane.W, th.Status(StatusDegraded))...)
	}
	if summary := summarizeDegraded(outcomes, 2); summary != "" {
		lines = append(lines, render.WrapText("Not clean: "+summary, pane.W, th.Status(StatusDegraded))...)
	}

	lines = append(lines, render.Line{})

	if card := v.Approval(); card != nil {
		req := card.Request
		lines = append(lines, render.Styled(g.Warn+" Pending Approval", th.Status(StatusWarn).With(render.Bold)))
		if req.Rule != "" {
			ruleLine := render.Styled("Rule     ", th.Subtle()).Append(req.Rule, th.Strong())
			if req.Severity != "" {
				ruleLine = ruleLine.Append(" ["+req.Severity+"]", th.Status(StatusWarn))
			}
			lines = append(lines, ruleLine)
		}
		if req.Path != "" {
			lbl := "Path     "
			if req.Subject == "command" {
				lbl = "Command  "
			}
			lines = append(lines, render.Styled(lbl, th.Subtle()).Append(req.Path, th.Status(StatusInfo)))
		}
		if req.Reason != "" {
			lines = append(lines, render.WrapText("Reason: "+req.Reason, pane.W, th.Muted())...)
		}
		wait := "waiting " + shortDuration(now.Sub(card.arrived))
		if q := v.PendingApprovals(); q > 0 {
			wait += " " + g.Dot + " +" + itoa(q) + " queued"
		}
		lines = append(lines, render.Styled(wait, th.Subtle()))
	} else {
		if errText := v.Error(); errText != "" {
			lines = append(lines, render.Styled("Last Error", th.Status(StatusBlock).With(render.Bold)))
			lines = append(lines, render.WrapText(errText, pane.W, th.Status(StatusBlock))...)
			lines = append(lines, render.Line{})
		}
		lines = append(lines, render.Styled("Recent Transcript", th.Strong()))
		rows := d.cachedRecentTranscriptLines(v, th, pane.W, 8)
		if len(rows) == 0 {
			lines = append(lines, render.Styled("No transcript activity yet.", th.Subtle()))
		} else {
			lines = append(lines, rows...)
		}
	}

	for row := 0; row < pane.H && row < len(lines); row++ {
		th.TruncateLine(lines[row], pane.W).Draw(b, pane.X, pane.Y+row)
	}
}

func (d *Dashboard) cachedRecentTranscriptLines(v *AgentView, th Theme, width, limit int) []render.Line {
	if v == nil || v.Scroll == nil || width <= 0 || limit <= 0 {
		return nil
	}
	entries := v.Scroll.Entries()
	var last *Entry
	var lastTextLen int
	var lastResult *Entry
	if n := len(entries); n > 0 {
		last = entries[n-1]
		lastTextLen = last.Body.Len()
		lastResult = last.result
	}
	dropped := v.Scroll.Dropped()
	c := &d.preview
	if c.valid &&
		c.sessionID == v.ID &&
		c.entryCount == len(entries) &&
		c.dropped == dropped &&
		c.lastEntry == last &&
		c.lastTextLen == lastTextLen &&
		c.lastResult == lastResult &&
		c.width == width &&
		c.theme == th.Name &&
		c.limit == limit {
		return c.lines
	}
	lines := recentTranscriptLines(v, th, width, limit)
	*c = dashboardPreviewCache{
		sessionID:   v.ID,
		entryCount:  len(entries),
		dropped:     dropped,
		lastEntry:   last,
		lastTextLen: lastTextLen,
		lastResult:  lastResult,
		width:       width,
		theme:       th.Name,
		limit:       limit,
		lines:       lines,
		valid:       true,
	}
	return lines
}

func recentTranscriptLines(v *AgentView, th Theme, width, limit int) []render.Line {
	if v == nil || v.Scroll == nil || width <= 0 || limit <= 0 {
		return nil
	}
	entries := v.Scroll.Entries()
	collected := make([]render.Line, 0, limit)
	for i := len(entries) - 1; i >= 0 && len(collected) < limit; i-- {
		e := entries[i]
		if e.absorbed {
			continue
		}
		lines := e.linesAt(th, width)
		for _, line := range slices.Backward(lines) {
			if len(collected) >= limit {
				break
			}
			if len(line) > 0 {
				collected = append(collected, line)
			}
		}
	}
	for l, r := 0, len(collected)-1; l < r; l, r = l+1, r-1 {
		collected[l], collected[r] = collected[r], collected[l]
	}
	return collected
}
