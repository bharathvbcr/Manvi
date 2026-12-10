package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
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
	// OverlayQueue manages queued follow-up prompts for the active session.
	OverlayQueue
)

// Item is one row in an overlay.
type Item struct {
	Label  string
	Detail string
	// Value is what is inserted or acted on when the item is chosen.
	Value  string
	Status StatusKind
	// Header marks a section heading. It is drawn and never selectable: the
	// highlight steps over it, a click on it is swallowed, and a filter drops
	// it, since a ranked match list is not grouped. A heading the highlight
	// could land on was a row that Enter answered by doing nothing.
	Header bool
	// Note is the longer account of the item, drawn in a strip under the list
	// for the highlighted row only. One line per paragraph; a filter matches
	// it as it matches Detail.
	Note string
	// Tags are the overlay's view words this item belongs to. A query that is
	// one of the overlay's views keeps exactly the items tagged with it, so a
	// word offered as a view ("changed") is not also a substring search that
	// catches a description using the word in passing.
	Tags []string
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
	// Align is the width labels are padded to, so the details of every row
	// start in one column; 0 leaves each detail straight after its label.
	Align int
	// notes is set when any item carries a Note, and reserves the strip that
	// shows the highlighted one.
	notes bool
	// lastQuery is the query the list was last filtered by. A changed query
	// puts the highlight on the best match; a highlight left at the index it
	// had in the old list sat on whatever now happened to be there.
	lastQuery string
	// views are the query words that select by Item.Tags instead of by text.
	views []string
}

// noteRows is the height of the note strip, below the rule that opens it. It
// is fixed rather than fitted to the highlighted note so that the list does not
// change height as the highlight moves.
const noteRows = 4

// NewOverlay builds a list overlay.
func NewOverlay(kind OverlayKind, title string, items []Item, searchable bool) *Overlay {
	o := &Overlay{Kind: kind, Title: title, items: items, Searchable: searchable, hover: -1}
	for _, it := range items {
		if it.Note != "" {
			o.notes = true
			break
		}
	}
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
	if q != o.lastQuery {
		o.sel, o.lastQuery = 0, q
	}
	if q == "" {
		o.filtered = o.items
		o.clampSel()
		return
	}
	if slices.Contains(o.views, q) {
		// A view keeps what it names and nothing else, even when that is
		// nothing: falling through to the text search would answer "changed"
		// with every row whose description says "changed".
		o.filtered = nil
		for _, it := range o.items {
			if !it.Header && slices.Contains(it.Tags, q) {
				o.filtered = append(o.filtered, it)
			}
		}
		o.clampSel()
		return
	}
	// Three tiers: exact matches first, then prefix matches, then subsequence
	// (and, outside inline slash-command completion, Detail/Note) matches.
	// Exact matches ahead of prefixes stop "/tool" from selecting "tools" and
	// "/lease" from selecting "leases". Inline slash completion matches command
	// names only so an unknown command like "/use" never hijacks to "/pull" via
	// a substring in its description.
	var exact, prefix, sub []Item
	for _, it := range o.items {
		if it.Header {
			continue
		}
		label := strings.ToLower(it.Label)
		// A settings row's marker is not part of its name: "policy" is a
		// prefix of "! policy.file.mode" to anyone typing it. Tried as well
		// as the label rather than instead of it, so a history entry "!ls"
		// still matches "!ls".
		bare := strings.TrimLeft(label, "!+ ")
		switch {
		case label == q || bare == q:
			exact = append(exact, it)
		case strings.HasPrefix(label, q) || strings.HasPrefix(bare, q):
			prefix = append(prefix, it)
		case subsequence(label, q):
			sub = append(sub, it)
		case strings.Contains(strings.ToLower(it.Detail), q) ||
			strings.Contains(strings.ToLower(it.Note), q):
			sub = append(sub, it)
		}
	}
	o.filtered = append(append(exact, prefix...), sub...)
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
	// Off a heading: forward to the first row under it, or back to the last
	// row above it when nothing follows.
	if o.sel < len(o.filtered) && o.filtered[o.sel].Header {
		if i := o.selectable(o.sel, 1); i >= 0 {
			o.sel = i
		} else if i := o.selectable(o.sel, -1); i >= 0 {
			o.sel = i
		}
	}
}

// selectable is the first row at or after from, stepping by step and wrapping,
// that is not a heading, or -1 when every row is one.
func (o *Overlay) selectable(from, step int) int {
	n := len(o.filtered)
	for k, i := 0, from; k < n; k, i = k+1, wrap(i+step, n) {
		if !o.filtered[i].Header {
			return i
		}
	}
	return -1
}

// wrap is i modulo n into [0, n). Go's % keeps the sign of i, so a page up
// further than the list is long gave a negative index — a highlight on no row,
// which Enter then answered with nothing.
func wrap(i, n int) int {
	return ((i % n) + n) % n
}

// Move changes the highlighted row, stepping over headings in the direction of
// travel.
func (o *Overlay) Move(delta int) {
	if len(o.filtered) == 0 || delta == 0 {
		return
	}
	step := 1
	if delta < 0 {
		step = -1
	}
	if i := o.selectable(wrap(o.sel+delta, len(o.filtered)), step); i >= 0 {
		o.sel = i
	}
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
	if i < 0 || i >= len(o.filtered) || o.filtered[i].Header {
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
	if idx < 0 || idx >= len(o.filtered) || o.filtered[idx].Header {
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
	if o.sel < 0 || o.sel >= len(o.filtered) || o.filtered[o.sel].Header {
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
	if o.notes {
		h += noteRows + 1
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
		padTop := 2
		if inner.H <= 4 {
			padTop = 1
		}
		inner = inner.Pad(padTop, 0, 0, 0)
	}

	// The note strip takes the bottom of the box when there is room for it
	// and still three rows of list above (or the whole list, when it is
	// shorter); on a terminal too short for both, the list wins, because a row
	// that cannot be reached cannot be described.
	if o.notes && inner.H >= noteRows+1+min(3, max(len(o.filtered), 1)) {
		strip := render.Rect{X: inner.X, Y: inner.Bottom() - noteRows - 1, W: inner.W, H: noteRows + 1}
		inner.H -= noteRows + 1
		o.drawNote(b, strip, th)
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
	g := th.Glyphs()
	asciiItem := func(s string) string {
		if th.Unicode {
			return s
		}
		repl := strings.NewReplacer(
			"•", g.Bullet,
			"·", g.Dot,
			"─", g.HBar,
			"…", g.Ellipsis,
			"—", g.Dash,
		)
		return repl.Replace(s)
	}
	o.listRect, o.listTop = inner, top
	for i := 0; i < inner.H && top+i < len(o.filtered); i++ {
		it := o.filtered[top+i]
		y := inner.Y + i
		if it.Header {
			heading := render.Style{Fg: th.Accent, Bg: th.BgOverlay, Attrs: render.Bold}
			render.Styled(" "+asciiItem(it.Label), heading).Truncate(inner.W).Draw(b, inner.X, y)
			continue
		}
		selected := top+i == o.sel
		hovered := top+i == o.hover

		labelStyle := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
		detailStyle := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
		if it.Status != StatusNeutral {
			st := th.Status(it.Status)
			labelStyle.Fg = st.Fg
			labelStyle.Attrs |= st.Attrs
		}
		if selected {
			labelStyle.Bg, detailStyle.Bg = th.Selection, th.Selection
			labelStyle.Attrs |= render.Bold
			if th.monochrome() {
				labelStyle.Attrs |= render.Reverse
				detailStyle.Attrs |= render.Reverse
			}
		} else if hovered {
			labelStyle.Bg, detailStyle.Bg = th.BgInset, th.BgInset
		}

		row := render.Rect{X: inner.X, Y: y, W: inner.W, H: 1}
		if selected {
			fillStyle := render.Style{Bg: th.Selection}
			if th.monochrome() {
				fillStyle.Attrs |= render.Reverse
			}
			b.Fill(row, ' ', fillStyle)
		} else if hovered {
			b.Fill(row, ' ', render.Style{Bg: th.BgInset})
		}
		prefix := "  "
		if selected {
			prefix = g.Prompt + " "
		}
		line := render.Styled(prefix, labelStyle).Append(asciiItem(it.Label), labelStyle)
		if it.Detail != "" {
			// Padded to the column only while a detail still has room beside
			// it: on a narrow box the label keeps its width and the detail is
			// what gets cut.
			if pad := min(o.Align, inner.W/2) + 2; line.Width() < pad {
				line = line.Pad(pad, labelStyle)
			}
			line = line.Append("  "+asciiItem(it.Detail), detailStyle)
		}
		line.Truncate(inner.W).Draw(b, inner.X, y)
	}
	return caret
}

// drawNote paints the highlighted item's Note under a rule: its first
// paragraph in the text colour, the rest a step quieter, cut to the strip with
// a marker rather than overrunning it.
func (o *Overlay) drawNote(b *render.Buffer, r render.Rect, th Theme) {
	quiet := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
	text := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	rule := "-"
	if th.Unicode {
		rule = "─"
	}
	render.Styled(strings.Repeat(rule, r.W), quiet).Draw(b, r.X, r.Y)
	// Where the highlight is, set into the rule's right end: a list cut off
	// at the box's edge otherwise gives no sign of how much is below it, and
	// a filter none of how much it kept.
	if pos := o.position(); pos != "" && render.StringWidth(pos)+4 <= r.W {
		label := " " + pos + " "
		render.Styled(label, quiet).Draw(b, r.X+r.W-render.StringWidth(label)-1, r.Y)
	}

	item, ok := o.Selected()
	if !ok && o.Empty() && o.query != nil && o.query.Value() != "" {
		render.Styled(" nothing matches; backspace or ctrl+u to widen the filter", quiet).
			Truncate(r.W).Draw(b, r.X, r.Y+1)
		return
	}
	if !ok || item.Note == "" {
		return
	}
	var rows []render.Line
	for i, para := range strings.Split(item.Note, "\n") {
		s := quiet
		if i == 0 {
			s = text
		}
		rows = append(rows, render.WrapText(para, max(r.W-2, 8), s)...)
	}
	if len(rows) > noteRows {
		more := "..."
		if th.Unicode {
			more = "…"
		}
		rows = rows[:noteRows]
		last := rows[noteRows-1]
		if last.Width()+render.StringWidth(more) <= r.W-2 {
			last = last.Append(more, quiet)
		} else {
			// Cut by a column, which Truncate marks with its own ellipsis.
			last = last.Truncate(max(last.Width()-1, 1))
		}
		rows[noteRows-1] = last
	}
	for i, l := range rows {
		render.Styled(" ", quiet).Concat(l).Truncate(r.W).Draw(b, r.X, r.Y+1+i)
	}
}

// position is the highlighted row's place among the rows that can be chosen,
// and, under a filter, how many of all of them it kept: "12/37", "2/5 of 37".
// Headings are not counted; they are not rows anyone chooses.
func (o *Overlay) position() string {
	total := 0
	for _, it := range o.items {
		if !it.Header {
			total++
		}
	}
	shown, at := 0, 0
	for i, it := range o.filtered {
		if it.Header {
			continue
		}
		shown++
		if i == o.sel {
			at = shown
		}
	}
	if shown == 0 {
		return "0 of " + itoa(total)
	}
	pos := itoa(at) + "/" + itoa(shown)
	if shown != total {
		pos += " of " + itoa(total)
	}
	return pos
}

// HelpOverlay renders the binding table, grouped by context.
//
// It is generated from the same table the dispatcher resolves against, so it
// cannot document a key the UI does not implement.
func HelpOverlay() *Overlay {
	var items []Item
	seen := map[Context]bool{}
	for _, ctx := range helpContexts {
		for _, b := range allBindings() {
			if b.Ctx != ctx || b.Label == "" {
				continue
			}
			if !seen[ctx] {
				items = append(items, Item{Label: "── " + ctxName(ctx) + " ──", Status: StatusInfo, Header: true})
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
	return SessionsOverlayFor(views, active, Theme{Unicode: true})
}

// SessionsOverlayFor renders the active sessions list using the theme's glyphs.
func SessionsOverlayFor(views []*AgentView, active int, th Theme) *Overlay {
	g := th.Glyphs()
	sep := " " + g.Bullet + " "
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
			detail += sep + v.Status.Model
		}
		if v.Status.TaskID != "" {
			detail += sep + "task: " + v.Status.TaskID
		}
		if !v.Activity().IsZero() {
			detail += sep + shortDuration(now.Sub(v.Activity())) + " ago"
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
	// Grouped by namespace, in the order the host reported the namespaces in,
	// with a heading per group: fifty keys in one run was a list read by
	// scanning every row for the prefix wanted.
	var order []string
	groups := map[string][]SettingSpec{}
	labelW, valueW, changed, relaxed := 0, 0, 0, 0
	postureMoved := postureChanged(specs)
	for _, s := range specs {
		ns := settingNamespace(s.Key)
		if _, seen := groups[ns]; !seen {
			order = append(order, ns)
		}
		groups[ns] = append(groups[ns], s)
		labelW = max(labelW, render.StringWidth(settingLabel(s)))
		valueW = max(valueW, render.StringWidth(s.Value))
		if settingChanged(s, postureMoved) {
			changed++
		}
		if s.Safety && !s.AtSafest {
			relaxed++
		}
	}
	// A value column wider than this is set by one long path, and pads every
	// other row out to it.
	valueW = min(valueW, 18)

	items := make([]Item, 0, len(specs)+len(order))
	for _, ns := range order {
		n := 0
		for _, s := range groups[ns] {
			if settingChanged(s, postureMoved) {
				n++
			}
		}
		items = append(items, Item{Label: groupHeading(ns, len(groups[ns]), n), Header: true})
		for _, s := range groups[ns] {
			items = append(items, settingItem(s, valueW, settingChanged(s, postureMoved)))
		}
	}

	title := "settings: " + itoa(len(specs))
	if changed > 0 {
		title += ", " + itoa(changed) + " changed"
	}
	if relaxed > 0 {
		title += ", " + itoa(relaxed) + " safety relaxed"
	}
	o := NewOverlay(OverlaySettings, title, items, true)
	o.Align = min(labelW, 40)
	// Views selected by typing their word, so they need no key of their own;
	// each row is tagged with the ones it belongs to in settingItem.
	o.views = []string{settingViewChanged, settingViewSafety, settingViewStartup}
	if o.query != nil {
		o.query.Placeholder = "type to filter, or try: changed, safety, startup"
	}
	return o
}

// groupHeading names a namespace with its size and, when any of its settings
// are off their defaults, how many: a heading is what an operator scans to
// find where the changes are.
func groupHeading(ns string, size, changed int) string {
	if changed == 0 {
		return ns + " (" + itoa(size) + ")"
	}
	return ns + " (" + itoa(size) + ", " + itoa(changed) + " changed)"
}

// The settings picker's views: the words that, typed alone, keep exactly the
// rows they name.
const (
	settingViewChanged = "changed"
	settingViewSafety  = "safety"
	settingViewStartup = "startup"
)

// settingChanged reports whether someone moved a setting off its default.
//
// A value the posture decided — origin "harness.posture=dev/default" — was
// moved only if the posture was: under the default posture nobody changed
// policy.file.mode, and counting it said the operator had. An unreadable
// value ("error") is not known to be either, so it is not counted a change;
// its row says it could not be read.
func settingChanged(s SettingSpec, postureMoved bool) bool {
	switch {
	case s.Origin == string(flags.OriginDefault), s.Origin == settingOriginError:
		return false
	case strings.HasPrefix(s.Origin, postureKey):
		return postureMoved
	}
	return true
}

// settingOriginError is the origin the host reports for a value it could not
// read.
const settingOriginError = "error"

// postureChanged reports whether the posture itself is off its default, which
// decides whether the values it derives count as changed. A list without the
// posture in it counts them changed: over-reporting a change is the direction
// an operator can check.
func postureChanged(specs []SettingSpec) bool {
	for _, s := range specs {
		if s.Key == flags.HarnessPosture {
			return settingChanged(s, true)
		}
	}
	return true
}

// settingNamespace is the part of a key before its first dot, or the whole key.
func settingNamespace(key string) string {
	if ns, _, ok := strings.Cut(key, "."); ok {
		return ns
	}
	return key
}

// settingLabel is the row's label: the key, marked when it is a safety setting
// sitting off its safest value.
//
// Both safety states carry a mark that is not a colour, because under the
// plain theme or NO_COLOR the colour says nothing: "!" relaxed from its safest
// value, "+" at it. The note strip spells out which.
func settingLabel(s SettingSpec) string {
	switch {
	case s.Safety && !s.AtSafest:
		return "! " + s.Key
	case s.Safety:
		return "+ " + s.Key
	}
	return "  " + s.Key
}

// settingItem is one setting's row: the key, its value and where the value came
// from in aligned columns, and the full account in the note strip.
func settingItem(s SettingSpec, valueW int, changed bool) Item {
	status := StatusNeutral
	switch {
	case s.Safety && !s.AtSafest:
		// The one row an operator scanning this list must not miss.
		status = StatusWarn
	case s.Safety:
		status = StatusPass
	case changed:
		status = StatusInfo
	}

	// Cut to the column, so one long path does not push its own origin out
	// of line with every other row's; the note strip has it whole.
	value := render.TruncateWidth(s.Value, valueW, "…")
	if w := render.StringWidth(value); w < valueW {
		value += strings.Repeat(" ", valueW-w)
	}
	detail := value + "  (" + s.Origin + ")"
	if s.Mutable != "human" {
		// Said on the row rather than discovered by being refused. A
		// startup setting is not movable from here at all, and a picker
		// that armed a command certain to fail is a picker that wastes the
		// operator's keystroke and their trust in the list.
		detail += "  " + s.Mutable + "-only"
	}

	// The note answers what the row is cut too short to: what the setting
	// does, what it may be set to, how far it is from safe, and what Enter
	// will do with it.
	// Each paragraph is one line of its own: a newline inside a value or a
	// description would otherwise start a paragraph and push the last one,
	// what Enter does, out of the strip.
	summary := ui.OneLine(s.Summary)
	if summary == "" {
		summary = s.Key + " has no description"
	}
	// Three paragraphs, each its own row where it fits: what it does; what it
	// is now and may be; how safe it is and what Enter does. One run of facts
	// joined by semicolons was cut off at the end of the strip, and the end
	// was what Enter would do — so that part is kept short enough to fit.
	now := "now " + ui.OneLine(s.Value)
	switch {
	case s.Origin == settingOriginError:
		// The value is the lookup's failure, and says so itself.
		now = ui.OneLine(s.Value)
	case changed:
		now += ", changed from default by " + s.Origin
	case s.Origin == string(flags.OriginDefault):
		now += " (default)"
	default:
		// Derived from a posture nobody moved: the default, and which
		// setting decided it.
		now += " (default, from " + s.Origin + ")"
	}
	if len(s.Choices) > 0 {
		now += "; one of: " + ui.OneLine(strings.Join(s.Choices, ", "))
	}
	var tags []string
	if changed {
		tags = append(tags, settingViewChanged)
	}
	if s.Safety {
		tags = append(tags, settingViewSafety)
	}
	if s.Mutable == "startup" {
		tags = append(tags, settingViewStartup)
	}
	var how []string
	switch {
	case s.Safety && !s.AtSafest:
		how = append(how, "relaxed safety setting")
	case s.Safety:
		how = append(how, "safety setting at its safest value")
	}
	if s.Mutable == "startup" {
		how = append(how, "set at startup, cannot be moved from here")
	} else {
		how = append(how, "enter fills in /flags set "+s.Key)
	}
	return Item{
		Label: settingLabel(s), Detail: detail, Value: s.Key, Status: status,
		Note: summary + "\n" + now + "\n" + strings.Join(how, "; "),
		Tags: tags,
	}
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

const (
	queueActionResume = "resume"
	queueItemPrefix   = "item:"
)

func queueItemIndex(val string) (int, bool) {
	s, ok := strings.CutPrefix(val, queueItemPrefix)
	if !ok {
		return -1, false
	}
	idx, err := strconv.Atoi(s)
	if err != nil || idx < 0 {
		return -1, false
	}
	return idx, true
}

// QueueOverlay builds a non-searchable list of all queued follow-up prompts.
// Keeping it non-searchable ensures Delete/Backspace remove highlighted items
// directly without conflicting with a filter editor.
func QueueOverlay(items []string, paused bool) *Overlay {
	rows := make([]Item, 0, len(items)+1)
	if paused && len(items) > 0 {
		rows = append(rows, Item{
			Label:  "Resume queue",
			Detail: fmt.Sprintf("send next of %d paused prompt(s)", len(items)),
			Value:  queueActionResume,
			Status: StatusPass,
			Note:   "Resume the paused queue and submit the next prompt if the session is idle.\nEnter resumes · Esc closes",
		})
	}
	for i, q := range items {
		preview := render.TruncateWidth(oneLine(q), 64, "…")
		detail := fmt.Sprintf("%d chars", len(q))
		if lines := strings.Count(q, "\n") + 1; lines > 1 {
			detail = fmt.Sprintf("%d lines · %s", lines, detail)
		}
		rows = append(rows, Item{
			Label:  fmt.Sprintf("[%d] %s", i+1, preview),
			Detail: detail,
			Value:  queueItemPrefix + itoa(i),
			Status: StatusInfo,
			Note:   q + "\nEnter edits in composer · Del/Backspace removes · Alt+↑/↓ reorders · Esc closes",
		})
	}
	title := "queued prompts (" + itoa(len(items)) + ")"
	if paused && len(items) > 0 {
		title = "queued prompts (" + itoa(len(items)) + ", paused)"
	}
	return NewOverlay(OverlayQueue, title, rows, false)
}

func (a *App) rebuildQueueOverlay(v *AgentView, selQueueIdx int) {
	if v == nil || len(v.Queued()) == 0 {
		a.overlay = nil
		return
	}
	ov := QueueOverlay(v.Queued(), v.QueuePaused())
	if selQueueIdx >= 0 {
		if selQueueIdx >= len(v.Queued()) {
			selQueueIdx = len(v.Queued()) - 1
		}
		row := selQueueIdx
		if v.QueuePaused() {
			row++
		}
		ov.MoveTo(row)
	}
	a.overlay = ov
}

// syncQueueOverlay keeps an open OverlayQueue consistent with v's queue after
// turn completion or background mutations.
func (a *App) syncQueueOverlay(v *AgentView, dequeuedHead bool) {
	if a.overlay == nil || a.overlay.Kind != OverlayQueue || a.Current() != v {
		return
	}
	if len(v.Queued()) == 0 {
		a.overlay = nil
		return
	}
	selIdx := -1
	if it, ok := a.overlay.Selected(); ok {
		if idx, isItem := queueItemIndex(it.Value); isItem {
			selIdx = idx
			if dequeuedHead && selIdx > 0 {
				selIdx--
			}
		}
	}
	a.rebuildQueueOverlay(v, selIdx)
}

func (a *App) queueOverlayDelete() {
	if a.overlay == nil || a.overlay.Kind != OverlayQueue || a.overlay.Query() != nil {
		return
	}
	v := a.Current()
	if v == nil {
		a.overlay = nil
		return
	}
	it, ok := a.overlay.Selected()
	if !ok {
		return
	}
	idx, isItem := queueItemIndex(it.Value)
	if !isItem {
		return
	}
	if _, removed := v.RemoveQueued(idx); !removed {
		return
	}
	a.setNotice("removed queued prompt #"+itoa(idx+1), StatusInfo)
	a.rebuildQueueOverlay(v, idx)
}

func (a *App) queueOverlayMove(delta int) {
	if a.overlay == nil || a.overlay.Kind != OverlayQueue {
		return
	}
	v := a.Current()
	if v == nil {
		return
	}
	it, ok := a.overlay.Selected()
	if !ok {
		return
	}
	idx, isItem := queueItemIndex(it.Value)
	if !isItem {
		return
	}
	to := idx + delta
	if !v.MoveQueued(idx, to) {
		return
	}
	a.rebuildQueueOverlay(v, to)
}

func (a *App) resumeQueue(v *AgentView) []Effect {
	if v == nil {
		return nil
	}
	if len(v.Queued()) == 0 {
		v.SetQueuePaused(false)
		if a.overlay != nil && a.overlay.Kind == OverlayQueue {
			a.overlay = nil
		}
		a.setNotice("no queued prompts to send", StatusInfo)
		return nil
	}
	v.SetQueuePaused(false)
	if v.Status.Busy {
		a.setNotice("queue resumed — sends when this turn ends", StatusInfo)
		a.syncQueueOverlay(v, false)
		return nil
	}
	next, ok := v.Dequeue()
	if !ok {
		return nil
	}
	if a.overlay != nil && a.overlay.Kind == OverlayQueue {
		a.overlay = nil
	}
	a.setNotice("sending next queued prompt", StatusInfo)
	return []Effect{EffectSubmit{SessionID: v.ID, Text: next}}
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
		if th, ok := PickThemeByNameFor(item.Value, a.Profile, a.Unicode, a.HostBg, a.HostLightKnown, a.HostLight); ok {
			a.Theme = th
		}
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
	case OverlayQueue:
		v := a.Current()
		if v == nil {
			a.overlay = nil
			return nil
		}
		if item.Value == queueActionResume {
			a.overlay = nil
			return a.resumeQueue(v)
		}
		idx, isItem := queueItemIndex(item.Value)
		if !isItem {
			return nil
		}
		if !v.Prompt.Empty() {
			a.overlay = nil
			a.setNotice("the composer has a draft, so it was not replaced; clear it with esc and try again", StatusWarn)
			return nil
		}
		text, removed := v.RemoveQueued(idx)
		a.overlay = nil
		if removed {
			v.Focus = CtxPrompt
			v.Prompt.SetValue(text)
			a.setNotice("moved queued prompt to composer", StatusInfo)
		}
		return nil
	case OverlayHelp:
		return nil
	}
	return nil
}
