package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// OverlayKind is which floating surface is open.
type OverlayKind int

// The overlays.
const (
	OverlayNone OverlayKind = iota
	// OverlayComplete is the inline dropdown anchored to the prompt, for slash
	// commands and file references.
	OverlayComplete
	// OverlayPalette is the searchable command list.
	OverlayPalette
	// OverlayHelp lists every binding, grouped by context.
	OverlayHelp
	// OverlaySessions is the session picker.
	OverlaySessions
	// OverlayTheme is the theme picker.
	OverlayTheme
	// OverlaySettings is the harness settings picker: every flag, its value,
	// where the value came from, and whether it can be moved from here.
	OverlaySettings
	// OverlaySearch is the transcript search bar.
	OverlaySearch
	// OverlayRename is the session rename modal.
	OverlayRename
	// OverlayCopy is the contextual smart copy picker (reply, code blocks, diffs, thinking).
	OverlayCopy
	// OverlayHistory is the fuzzy prompt history picker (Ctrl+R).
	OverlayHistory
)

// Item is one row in an overlay.
type Item struct {
	Label  string
	Detail string
	// Value is what is inserted or acted on when the item is chosen.
	Value  string
	Status StatusKind
}

// Overlay is a floating list.
type Overlay struct {
	Kind  OverlayKind
	Title string
	// Trigger records the completion context an OverlayComplete came from, so
	// accepting an item replaces the right span of the prompt.
	Trigger Trigger

	items    []Item
	filtered []Item
	query    *Prompt
	sel      int
	// hover is the row under the pointer, or -1. It is drawn apart from the
	// selection: the pointer shows where a click would land, the selection is
	// what Enter would accept, and conflating them means the highlight jumps
	// away from a keyboard user's own navigation every time the mouse moves.
	hover int
	// listRect and listTop record where the last frame drew the item rows, so
	// a click or hover is tested against the geometry on screen rather than a
	// recomputed guess at it.
	listRect render.Rect
	listTop  int
	// Searchable gives the overlay its own query editor.
	Searchable bool
	// navigated records that the operator moved the highlight themselves —
	// arrow keys, page keys or the pointer — since the filter last changed.
	// The inline command completer reads it: a highlight the operator chose is
	// a choice, one that is merely the first filtered row is not.
	navigated bool
}

// NewOverlay builds a list overlay.
func NewOverlay(kind OverlayKind, title string, items []Item, searchable bool) *Overlay {
	o := &Overlay{Kind: kind, Title: title, items: items, Searchable: searchable, hover: -1}
	if searchable {
		o.query = NewPrompt()
		o.query.Placeholder = "type to filter"
	}
	o.refilter()
	return o
}

// Query is the overlay's own search editor, or nil when it has none.
//
// Nil for the inline completer specifically. Its query is the text already in
// the composer, and handing a second editor back would make typed characters
// land in the dropdown instead of the prompt they are meant to be filtering —
// which reads as the composer having stopped accepting input.
func (o *Overlay) Query() *Prompt {
	if !o.Searchable {
		return nil
	}
	return o.query
}

// SetFilter narrows the list to a query, used by the inline completer whose
// query lives in the main prompt rather than in the overlay.
func (o *Overlay) SetFilter(q string) {
	if o.query == nil {
		o.query = NewPrompt()
	}
	o.query.SetValue(q)
	o.refilter()
}

// Refilter recomputes the visible list after the query changed.
func (o *Overlay) Refilter() { o.refilter() }

func (o *Overlay) refilter() {
	q := ""
	if o.query != nil {
		q = strings.ToLower(o.query.Value())
	}
	// A new filter reorders the rows, so a highlight the operator chose under
	// the old one no longer names what they were looking at.
	o.navigated = false
	if q == "" {
		o.filtered = o.items
		o.clampSel()
		return
	}
	// Two tiers: prefix matches first, then subsequence matches. Ranking
	// prefixes above scattered matches is what stops "/check" from being
	// outranked by an unrelated command that happens to contain the letters.
	var prefix, sub []Item
	for _, it := range o.items {
		label := strings.ToLower(it.Label)
		switch {
		case strings.HasPrefix(label, q):
			prefix = append(prefix, it)
		case subsequence(label, q) || strings.Contains(strings.ToLower(it.Detail), q):
			sub = append(sub, it)
		}
	}
	o.filtered = append(prefix, sub...)
	o.clampSel()
}

// subsequence reports whether pattern's characters appear in text in order.
//
// Both are walked as runes. Indexing the pattern by byte while comparing runes
// is the version that compiles and passes an ASCII test, then fails to match
// anything the moment a query contains a multi-byte character.
func subsequence(text, pattern string) bool {
	want := []rune(pattern)
	i := 0
	for _, r := range text {
		if i < len(want) && want[i] == r {
			i++
		}
	}
	return i == len(want)
}

func (o *Overlay) clampSel() {
	if o.sel >= len(o.filtered) {
		o.sel = len(o.filtered) - 1
	}
	if o.sel < 0 {
		o.sel = 0
	}
}

// Move changes the highlighted row.
func (o *Overlay) Move(delta int) {
	if len(o.filtered) == 0 {
		return
	}
	o.sel = (o.sel + delta + len(o.filtered)) % len(o.filtered)
	o.navigated = true
}

// MovePage moves the highlight by a window of rows, for pgup/pgdn in a long
// list. The window is the list's own height as the last frame drew it — the
// same record the pointer hit-test reads — so a page key moves exactly one
// screenful of what is visible. Before a frame has been drawn it falls back
// to a fixed step rather than doing nothing.
func (o *Overlay) MovePage(delta int) {
	page := o.listRect.H
	if page < 1 {
		page = 8
	}
	o.Move(delta * page)
}

// MoveTo puts the highlight on a specific row, for a pointer click.
func (o *Overlay) MoveTo(i int) {
	if i < 0 || i >= len(o.filtered) {
		return
	}
	o.sel = i
	o.navigated = true
}

// EnterChoice is the row Enter accepts in the inline slash-command dropdown, or
// false when the typed text does not name one.
//
// The filter also matches a command's usage and summary, so "/use" lists /pull
// (whose summary says it "refuses a dirty tree") first, and taking the first
// row on Enter ran a mutating command the operator never named. Enter now takes
// the highlighted row only when the operator moved to it, or the row whose name
// is exactly what they typed, or the one command whose name starts with it
// (an ambiguous start such as "/pu" names none). An exact name wins over a longer one that
// sorts ahead of it, so "/tool" is not "/tools". Tab does not come here: it
// only completes text.
func (o *Overlay) EnterChoice() (Item, bool) {
	item, ok := o.Selected()
	if !ok {
		return Item{}, false
	}
	if o.navigated {
		return item, true
	}
	q := strings.ToLower(o.Trigger.Query)
	if q == "" {
		// A bare "/" names nothing, and every row's name starts with "".
		return Item{}, false
	}
	for _, it := range o.filtered {
		if strings.ToLower(it.Value) == q {
			return it, true
		}
	}
	// A prefix names a command only when one name starts with it: /pu could
	// be /pull or /push, and taking whichever is highlighted guesses.
	if m := o.PrefixMatches(); len(m) == 1 {
		return m[0], true
	}
	return Item{}, false
}

// PrefixMatches are the listed rows whose name starts with the typed text.
func (o *Overlay) PrefixMatches() []Item {
	q := strings.ToLower(o.Trigger.Query)
	var m []Item
	for _, it := range o.filtered {
		if strings.HasPrefix(strings.ToLower(it.Value), q) {
			m = append(m, it)
		}
	}
	return m
}

// Sel is the highlighted row's index.
func (o *Overlay) Sel() int { return o.sel }

// ItemAt maps a screen point to a filtered item's index, or -1 when the point
// is not on an item row — the border, the title, the query field.
func (o *Overlay) ItemAt(x, y int) int {
	if o.listRect.Empty() || !o.listRect.Contains(x, y) {
		return -1
	}
	idx := o.listTop + (y - o.listRect.Y)
	if idx < 0 || idx >= len(o.filtered) {
		return -1
	}
	return idx
}

// HoverAt moves the pointer highlight to the item under (x,y), reporting
// whether it moved. The caller repaints only on a true return, so a pointer
// crossing cells within one row costs no frame.
func (o *Overlay) HoverAt(x, y int) bool {
	idx := o.ItemAt(x, y)
	if idx == o.hover {
		return false
	}
	o.hover = idx
	return true
}

// Selected returns the highlighted item.
func (o *Overlay) Selected() (Item, bool) {
	if o.sel < 0 || o.sel >= len(o.filtered) {
		return Item{}, false
	}
	return o.filtered[o.sel], true
}

// Empty reports whether anything matched.
func (o *Overlay) Empty() bool { return len(o.filtered) == 0 }

// Height is the rows the overlay wants, bounded by max.
func (o *Overlay) Height(max int) int {
	h := len(o.filtered) + 2 // frame
	if o.Searchable {
		h += 2
	}
	if len(o.filtered) == 0 {
		h += 1
	}
	if h > max {
		h = max
	}
	if h < 3 {
		h = 3
	}
	return h
}

// Draw paints the overlay, returning the caret position when it is searchable.
func (o *Overlay) Draw(b *render.Buffer, r render.Rect, th Theme) render.Rect {
	fill := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	box := render.Box{
		Border: borderFor(th),
		Style:  render.Style{Fg: th.BorderFocus, Bg: th.BgOverlay},
		Title:  render.Styled(" "+o.Title+" ", render.Style{Fg: th.Accent, Bg: th.BgOverlay, Attrs: render.Bold}),
		Fill:   &fill,
	}
	inner := box.Draw(b, r)
	if inner.Empty() {
		return render.Rect{}
	}

	var caret render.Rect
	if o.Searchable && o.query != nil {
		field := render.Rect{X: inner.X + 1, Y: inner.Y, W: inner.W - 2, H: 1}
		b.Fill(field, ' ', render.Style{Fg: th.Fg, Bg: th.BgInset})
		caret = o.query.Draw(b, field, th, true)
		inner = inner.Pad(2, 0, 0, 0)
	}

	if len(o.filtered) == 0 {
		render.Styled("  no match", render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}).
			DrawIn(b, render.Rect{X: inner.X, Y: inner.Y, W: inner.W, H: 1})
		return caret
	}

	// The window follows the selection, so a long list stays navigable.
	top := 0
	if o.sel >= inner.H {
		top = o.sel - inner.H + 1
	}
	// Recorded for the pointer: a click is tested against the rows as they
	// were drawn, window offset included.
	o.listRect, o.listTop = inner, top
	for i := 0; i < inner.H && top+i < len(o.filtered); i++ {
		it := o.filtered[top+i]
		y := inner.Y + i
		selected := top+i == o.sel
		hovered := top+i == o.hover

		labelStyle := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
		detailStyle := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
		if it.Status != StatusNeutral {
			labelStyle.Fg = th.Status(it.Status).Fg
		}
		if selected {
			labelStyle.Bg, detailStyle.Bg = th.Selection, th.Selection
			labelStyle.Attrs |= render.Bold
		} else if hovered {
			labelStyle.Bg, detailStyle.Bg = th.BgInset, th.BgInset
		}

		row := render.Rect{X: inner.X, Y: y, W: inner.W, H: 1}
		if selected {
			b.Fill(row, ' ', render.Style{Bg: th.Selection})
		} else if hovered {
			b.Fill(row, ' ', render.Style{Bg: th.BgInset})
		}
		line := render.Styled("  ", labelStyle).Append(it.Label, labelStyle)
		if it.Detail != "" {
			line = line.Append("  "+it.Detail, detailStyle)
		}
		line.Truncate(inner.W).Draw(b, inner.X, y)
	}
	return caret
}

// HelpOverlay renders the binding table, grouped by context.
//
// It is generated from the same table the dispatcher resolves against, so it
// cannot document a key the UI does not implement.
func HelpOverlay() *Overlay {
	var items []Item
	seen := map[Context]bool{}
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxScrollback, CtxDashboard, CtxApproval, CtxOverlay} {
		for _, b := range allBindings() {
			if b.Ctx != ctx || b.Label == "" {
				continue
			}
			if !seen[ctx] {
				items = append(items, Item{Label: "── " + ctxName(ctx) + " ──", Status: StatusInfo})
				seen[ctx] = true
			}
			items = append(items, Item{
				Label:  strings.Join(b.Keys, " / "),
				Detail: b.Label,
			})
		}
	}
	return NewOverlay(OverlayHelp, "keyboard shortcuts", items, true)
}

// SessionsOverlay renders the active sessions list for quick switching.
func SessionsOverlay(views []*AgentView, active int) *Overlay {
	var items []Item
	now := time.Now()
	for i, v := range views {
		status := StatusPass
		chip := "ready"
		switch {
		case v.Approval() != nil:
			status = StatusWarn
			chip = "approval needed"
		case v.Error() != "":
			status = StatusBlock
			chip = "error: " + v.Error()
		case v.Status.Busy:
			status = StatusInfo
			chip = "working: " + v.Status.BusyLabel
		}
		detail := chip
		if v.Status.Model != "" {
			detail += " • " + v.Status.Model
		}
		if v.Status.TaskID != "" {
			detail += " • task: " + v.Status.TaskID
		}
		if !v.Activity().IsZero() {
			detail += " • " + shortDuration(now.Sub(v.Activity())) + " ago"
		}
		marker := ""
		if i == active {
			marker = " (active)"
		}
		items = append(items, Item{
			Label:  fmt.Sprintf("[%d] %s%s", i+1, v.Title, marker),
			Detail: detail,
			Value:  v.ID,
			Status: status,
		})
	}
	return NewOverlay(OverlaySessions, "switch session", items, true)
}

// ThemeOverlay lists available color palettes.
func ThemeOverlay(current string) *Overlay {
	items := []Item{
		{Label: "Dark", Detail: "GitHub Dark palette with Fold M crimson accent (default)", Value: "dark", Status: StatusPass},
		{Label: "Light", Detail: "High-contrast light background theme", Value: "light", Status: StatusInfo},
		{Label: "Plain", Detail: "Monochrome / NO_COLOR attribute-only fallback", Value: "plain", Status: StatusNeutral},
		{Label: "Terminal", Detail: "Adaptive transparent background blending into host terminal", Value: "terminal", Status: StatusInfo},
	}
	for i := range items {
		if strings.EqualFold(items[i].Value, current) {
			items[i].Label += " (active)"
		}
	}
	return NewOverlay(OverlayTheme, "color theme", items, true)
}

// SettingsOverlay renders every harness setting for browsing.
//
// This is the surface the flag report only looked like. `manvi flags` prints a
// table with a column headed by who may move each setting, and for as long as
// that table has existed there was no way to move one — the rows were text, the
// arrow keys moved between transcript entries rather than between rows, and the
// column said "human" to an operator with no human-authority path to reach.
//
// Choosing a row does not change anything. It writes `/flags set KEY ` into the
// composer with the legal values on the shortcut bar, so every move still goes
// through the one command that validates it, reports which direction a safety
// flag moved, and says how far the change reaches. A picker that flipped a
// safety flag on a single keypress would be a second way to change a setting,
// and the second way is always the one with no audit trail.
func SettingsOverlay(specs []SettingSpec) *Overlay {
	items := make([]Item, 0, len(specs))
	for _, s := range specs {
		status := StatusNeutral
		switch {
		case s.Safety && !s.AtSafest:
			// The one row an operator scanning this list must not miss.
			status = StatusWarn
		case s.Safety:
			status = StatusPass
		case s.Origin != "default":
			status = StatusInfo
		}

		label := s.Key
		if s.Safety {
			label = "! " + s.Key
		}
		detail := s.Value + "  (" + s.Origin + ")"
		if s.Mutable != "human" {
			// Said on the row rather than discovered by being refused. A
			// startup setting is not movable from here at all, and a picker
			// that armed a command certain to fail is a picker that wastes the
			// operator's keystroke and their trust in the list.
			detail += "  " + s.Mutable + "-only"
		}
		if s.Summary != "" {
			detail += "  — " + s.Summary
		}
		items = append(items, Item{Label: label, Detail: detail, Value: s.Key, Status: status})
	}
	return NewOverlay(OverlaySettings, "settings", items, true)
}

// SearchOverlay builds the transcript search prompt.
func SearchOverlay(initial string) *Overlay {
	o := NewOverlay(OverlaySearch, "search transcript", nil, true)
	if o.query != nil {
		o.query.Placeholder = "type query • enter jumps • n/N moves • esc closes"
		if initial != "" {
			o.query.SetValue(initial)
		}
	}
	return o
}

// RenameOverlay builds the session rename prompt.
func RenameOverlay(current string) *Overlay {
	o := NewOverlay(OverlayRename, "rename session", nil, true)
	if o.query != nil {
		o.query.Placeholder = "new session title"
		if current != "" {
			o.query.SetValue(current)
		}
	}
	return o
}

// CopyOverlay builds a contextual smart-copy menu for a session: drag
// selection, selected entry, last reply, every fenced code block in the last
// reply, last edit diff, and latest thinking trace.
func CopyOverlay(v *AgentView) *Overlay {
	if v == nil {
		return nil
	}
	var items []Item
	add := func(label, detail, val string) {
		if strings.TrimSpace(val) == "" {
			return
		}
		items = append(items, Item{
			Label:  label,
			Detail: detail + " (" + sizeLabel(len(val)) + ")",
			Value:  val,
			Status: StatusInfo,
		})
	}
	if drag := v.Scroll.DragSelectedText(); drag != "" {
		add("Selection", "active drag highlight", drag)
	}
	if sel := v.Scroll.SelectedText(); sel != "" {
		add("Selected entry", "currently highlighted row", sel)
	}
	entries := v.Scroll.Entries()
	// Last assistant reply + every fenced code block inside it.
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Event.Kind == ui.KindText && strings.TrimSpace(entries[i].text()) != "" {
			reply := entries[i].text()
			add("Last reply", "full assistant markdown", reply)
			for _, cb := range extractCodeBlocks(reply) {
				lang := cb.Lang
				if lang == "" {
					lang = "code"
				}
				lines := strings.Count(cb.Code, "\n") + 1
				add(fmt.Sprintf("Code block #%d (%s)", cb.Index, lang), fmt.Sprintf("%d lines", lines), cb.Code)
			}
			break
		}
	}
	if eds := editsOf(entries); len(eds) > 0 {
		last := eds[len(eds)-1]
		add("Last edit diff", last.Path, formatUnifiedDiffText(last))
	}
	if ts := thoughtsOf(entries); len(ts) > 0 {
		last := ts[len(ts)-1]
		add("Latest thinking", last.thoughtLabel(), last.text())
	}
	if len(items) == 0 {
		return nil
	}
	return NewOverlay(OverlayCopy, "copy to clipboard", items, true)
}

// HistoryOverlay builds a searchable list of past prompt submissions (Ctrl+R).
func HistoryOverlay(history []string) *Overlay {
	if len(history) == 0 {
		return nil
	}
	items := make([]Item, 0, len(history))
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		label := render.TruncateWidth(oneLine(h), 72, "…")
		detail := fmt.Sprintf("%d chars", len(h))
		if lines := strings.Count(h, "\n") + 1; lines > 1 {
			detail = fmt.Sprintf("%d lines · %s", lines, detail)
		}
		items = append(items, Item{Label: label, Detail: detail, Value: h, Status: StatusNeutral})
	}
	return NewOverlay(OverlayHistory, "prompt history", items, true)
}

func (a *App) acceptOverlay() []Effect {
	o := a.overlay
	if o == nil {
		return nil
	}
	if o.Kind == OverlaySearch {
		query := ""
		if o.Query() != nil {
			query = o.Query().Value()
		}
		a.overlay = nil
		if v := a.Current(); v != nil {
			v.Focus = CtxScrollback
			if query != "" {
				v.Scroll.SetSearch(query, a.Theme)
				if v.Scroll.MatchCount() > 0 {
					a.setNotice(v.Scroll.SearchStatus()+" (n/N jumps)", StatusInfo)
				} else {
					a.setNotice("no matches for: "+query, StatusWarn)
				}
			} else {
				v.Scroll.ClearSearch()
			}
		}
		return nil
	}
	if o.Kind == OverlayRename {
		newTitle := ""
		if o.Query() != nil {
			newTitle = strings.TrimSpace(o.Query().Value())
		}
		a.overlay = nil
		if newTitle != "" {
			if a.mode == ModeDashboard && len(a.views) > 0 {
				idx := a.dashboard.Selected()
				if idx >= 0 && idx < len(a.views) {
					a.views[idx].SetTitle(newTitle)
				}
			} else if v := a.Current(); v != nil {
				v.SetTitle(newTitle)
			}
			a.setNotice("session renamed to "+newTitle, StatusInfo)
		}
		return nil
	}
	item, ok := o.Selected()
	if !ok {
		return nil
	}
	switch o.Kind {
	case OverlayComplete:
		if v := a.Current(); v != nil {
			v.Prompt.ApplyCompletion(o.Trigger, item.Value)
		}
		a.overlay = nil
		return nil
	case OverlayPalette:
		a.overlay = nil
		if a.takesArgs(item.Value) {
			return a.armCommand(item.Value)
		}
		return a.runCommand(item.Value, "")
	case OverlaySettings:
		a.overlay = nil
		return a.armSetting(item.Value)
	case OverlaySessions:
		a.overlay = nil
		for i, v := range a.views {
			if v.ID == item.Value {
				a.showSession(i)
			}
		}
		return nil
	case OverlayTheme:
		a.overlay = nil
		// Resolved against the terminal's capability, not the outgoing theme's.
		a.Theme = PickThemeByNameUnchecked(item.Value, a.Profile, a.Unicode)
		return nil
	case OverlayCopy:
		a.overlay = nil
		a.setNotice("copied "+item.Label+" ("+sizeLabel(len(item.Value))+")", StatusInfo)
		return []Effect{EffectCopy{Text: item.Value}}
	case OverlayHistory:
		a.overlay = nil
		if v := a.Current(); v != nil {
			v.Focus = CtxPrompt
			v.Prompt.SetValue(item.Value)
		}
		return nil
	case OverlayHelp:
		return nil
	}
	return nil
}
