package tui

import (
	"fmt"
	"slices"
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
	OverlaySuggestions
	// OverlayCommands is the unified searchable session shell command drawer.
	OverlayCommands
	// OverlayHistory is the fuzzy prompt history picker (Ctrl+R).
	OverlayHistory
	// OverlayFileView is the modal workspace file and artifact viewer.
	OverlayFileView

	// overlayKinds counts the kinds above. Keep it last.
	overlayKinds
)

// String names the kind, as State reports it. A kind without a name says so,
// which stage_test.go refuses.
func (k OverlayKind) String() string {
	switch k {
	case OverlayNone:
		return ""
	case OverlayComplete:
		return "complete"
	case OverlayPalette:
		return "palette"
	case OverlayHelp:
		return "help"
	case OverlaySessions:
		return "sessions"
	case OverlayTheme:
		return "theme"
	case OverlaySettings:
		return "settings"
	case OverlaySearch:
		return "search"
	case OverlayRename:
		return "rename"
	case OverlayCopy:
		return "copy"
	case OverlaySuggestions:
		return "suggestions"
	case OverlayCommands:
		return "commands"
	case OverlayHistory:
		return "history"
	case OverlayFileView:
		return "file"
	}
	return "overlay(" + itoa(int(k)) + ")"
}

// Item is one row in an overlay.
type Item struct {
	Label  string
	Detail string
	// DetailParts, when non-empty, is joined with the active theme's bullet
	// glyph at draw time so overlays respect ASCII-only terminals.
	DetailParts []string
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
	// list records where the last frame drew the item rows and its scroll
	// offset, so a click or hover is tested against the geometry on screen
	// rather than a recomputed guess at it.
	list viewport
	// The note and list have independent scroll positions.
	preview     viewport
	previewText string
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
	// fileView holds state when Kind == OverlayFileView.
	fileView *FileViewState
}

// noteRows bounds the preview below the list. Command previews can use less.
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
	if o.Kind == OverlayFileView {
		if o.fileView != nil && o.fileView.mode != fileViewNormal {
			return o.fileView.input
		}
		return nil
	}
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
		// Rows from before the filter changed are no longer click targets.
		o.list.Reset()
		o.preview.Reset()
		o.hover = -1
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
	nameOnly := o.Kind == OverlayComplete && o.Trigger.Kind == '/'
	var exact, prefix, sub []Item
	for _, it := range o.items {
		if it.Header {
			continue
		}
		label := strings.ToLower(it.Label)
		// Long commands share enough flags and paths to match almost any
		// subsequence. Keep literal matches in the order the reply gave them.
		if o.Kind == OverlaySuggestions {
			if strings.Contains(label, q) || strings.Contains(strings.ToLower(it.Value), q) {
				sub = append(sub, it)
			}
			continue
		}
		if o.Kind == OverlayCommands {
			if strings.Contains(label, q) ||
				strings.Contains(strings.ToLower(it.Detail), q) ||
				strings.Contains(strings.ToLower(it.Value), q) {
				sub = append(sub, it)
			}
			continue
		}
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
		case !nameOnly && (strings.Contains(strings.ToLower(it.Detail), q) ||
			strings.Contains(strings.ToLower(it.Note), q)):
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
	page := o.list.Capacity()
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
	idx := o.list.HitTest(x, y)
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
	return o.heightFor(len(o.filtered), max, noteRows)
}

// listsCommands reports an overlay whose rows are shell commands of one session.
func (o *Overlay) listsCommands() bool {
	return o.Kind == OverlaySuggestions || o.Kind == OverlayCommands
}

func (o *Overlay) fieldOnly() bool { return o.Kind == OverlaySearch || o.Kind == OverlayRename }

func (o *Overlay) heightFor(count, max, previewRows int) int {
	if o.fieldOnly() {
		return 3
	}
	h := count + 2 // frame
	if o.Searchable {
		h++
	}
	if count == 0 {
		h++
	}
	if o.notes && count > 0 && previewRows > 0 {
		h += previewRows + 1
	}
	if h > max {
		h = max
	}
	if h < 3 {
		h = 3
	}
	return h
}

// noteHeight returns the number of body rows the selected item's note needs at
// outer modal width, bounded by noteRows, or 0 when no note should be shown.
func (o *Overlay) noteHeight(width int) int {
	if !o.notes {
		return 0
	}
	if o.listsCommands() {
		return o.commandPreviewHeight(width)
	}
	item, ok := o.Selected()
	if !ok || item.Note == "" {
		return 0
	}
	return min(noteRows, len(render.WrapText(item.Note, max(width-4, 8), render.Style{})))
}

// Draw paints the overlay, returning the caret position when it is searchable.
func (o *Overlay) Draw(b *render.Buffer, r render.Rect, th Theme) render.Rect {
	if o.Kind == OverlayFileView {
		return o.drawFileView(b, r, th)
	}
	o.list.Reset()
	if o.query != nil {
		o.query.ResetViewport()
	}
	fill := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	box := render.Box{
		Border: borderFor(th),
		Style:  render.Style{Fg: th.BorderFocus, Bg: th.BgOverlay},
		Title:  render.Styled(" "+o.Title+" ", render.Style{Fg: th.Accent, Bg: th.BgOverlay, Attrs: render.Bold}),
		Fill:   &fill,
	}
	inner := box.Draw(b, r)
	if inner.Empty() {
		o.preview.Reset()
		return render.Rect{}
	}

	var caret render.Rect
	if o.Searchable && o.query != nil {
		field := render.Rect{X: inner.X + 1, Y: inner.Y, W: inner.W - 2, H: 1}
		b.Fill(field, ' ', render.Style{Fg: th.Fg, Bg: th.BgInset})
		caret = o.query.Draw(b, field, th, true)
		if o.fieldOnly() {
			return caret
		}
		inner = inner.Pad(1, 0, 0, 0)
	}

	// Keep the list usable before spending rows on a preview. A short
	// terminal can still show a few rows of a long command.
	want := o.noteHeight(r.W)
	room := inner.H - 1 - min(3, len(o.filtered))
	rows := min(room, want)
	tooShort := !o.listsCommands() && (b.H < 10 || (r.H < 10 && len(o.filtered) > inner.H-(rows+1)))
	drewNote := want > 0 && len(o.filtered) > 0 && rows > 0 && !tooShort
	if drewNote {
		var strip render.Rect
		inner, strip = inner.SplitBottom(rows + 1)
		o.drawNote(b, strip, th)
	} else {
		o.preview.Reset()
	}
	if inner.Empty() {
		return caret
	}

	overflow := len(o.filtered) > inner.H
	filterActive := o.query != nil && o.query.Value() != ""
	if !drewNote && (overflow || filterActive) && r.H >= 2 {
		if pos := o.position(); pos != "" && render.StringWidth(pos)+4 <= r.W {
			label := " " + pos + " "
			quiet := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
			render.Styled(label, quiet).Draw(b, r.Right()-1-render.StringWidth(label)-1, r.Bottom()-1)
		}
	}

	if len(o.filtered) == 0 {
		msg := "  no match"
		if o.notes && b.H >= 10 {
			msg = "  nothing matches · Ctrl+U clears"
		}
		render.Styled(msg, render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}).
			DrawIn(b, render.Rect{X: inner.X, Y: inner.Y, W: inner.W, H: 1})
		return caret
	}

	listRect := inner
	showBar := overflow && inner.W > 1
	if showBar {
		listRect.W--
	}

	// The window follows the selection, so a long list stays navigable.
	// Recorded for the pointer: a click is tested against the rows as they
	// were drawn, window offset included.
	top := o.list.Update(listRect, 1, len(o.filtered), o.sel)
	for i := 0; i < listRect.H && top+i < len(o.filtered); i++ {
		it := o.filtered[top+i]
		y := listRect.Y + i
		if it.Header {
			heading := render.Style{Fg: th.Accent, Bg: th.BgOverlay, Attrs: render.Bold}
			render.Styled(" "+it.Label, heading).Truncate(listRect.W).Draw(b, listRect.X, y)
			continue
		}
		selected := top+i == o.sel
		hovered := top+i == o.hover
		g := th.Glyphs()

		labelStyle := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
		detailStyle := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
		if it.Status != StatusNeutral {
			st := th.Status(it.Status)
			labelStyle.Fg = st.Fg
			labelStyle.Attrs |= st.Attrs
			if th.monochrome() && (it.Status == StatusGranted || it.Status == StatusDegraded) {
				labelStyle.Attrs |= render.Underline
			}
		}
		if selected {
			labelStyle = th.SelectionStyle(labelStyle).With(render.Bold)
			detailStyle = th.SelectionStyle(detailStyle)
		} else if hovered {
			labelStyle = th.HoverStyle(labelStyle)
			detailStyle = th.HoverStyle(detailStyle)
		}

		row := render.Rect{X: listRect.X, Y: y, W: listRect.W, H: 1}
		if selected {
			b.Fill(row, ' ', th.SelectionStyle(render.Style{Bg: th.BgOverlay}))
		} else if hovered {
			b.Fill(row, ' ', th.HoverStyle(render.Style{Bg: th.BgOverlay}))
		}
		prefix := "  "
		if selected {
			prefix = g.Prompt + " "
		}
		label := it.Label
		if o.Kind == OverlaySuggestions && drewNote {
			label = o.suggestionLabel(top+i, listRect.W-2, g.Ellipsis)
		}
		line := render.Styled(prefix, labelStyle).Append(label, labelStyle)
		detail := it.Detail
		if len(it.DetailParts) > 0 {
			detail = strings.Join(it.DetailParts, " "+g.Bullet+" ")
		}
		if detail != "" {
			// Padded to the column only while a detail still has room beside
			// it: on a narrow box the label keeps its width and the detail is
			// what gets cut.
			if pad := min(o.Align, listRect.W/2) + 2; line.Width() < pad {
				line = line.Pad(pad, labelStyle)
			}
			line = line.Append("  "+detail, detailStyle)
		}
		line.Truncate(listRect.W).Draw(b, listRect.X, y)
	}
	if showBar {
		drawScrollbarOn(b, render.Rect{X: inner.Right() - 1, Y: inner.Y, W: 1, H: inner.H}, top, inner.H, len(o.filtered), th, th.BgOverlay)
	}
	return caret
}

// Scroll the selected item's preview without moving the highlight.
func (o *Overlay) scrollPreview(delta int) {
	p := &o.preview
	if p.Count() > 0 {
		p.Set(p.Rect(), 1, p.Count(), p.Top()+delta)
	}
}

func (o *Overlay) drawNote(b *render.Buffer, r render.Rect, th Theme) {
	quiet := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
	text := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	render.Styled(strings.Repeat(th.Glyphs().HBar, r.W), quiet).Draw(b, r.X, r.Y)
	// Where the highlight is, set into the rule's right end: a list cut off
	// at the box's edge otherwise gives no sign of how much is below it, and
	// a filter none of how much it kept.
	if pos := o.position(); pos != "" && render.StringWidth(pos)+4 <= r.W {
		label := " " + pos + " "
		render.Styled(label, quiet).Draw(b, r.X+r.W-render.StringWidth(label)-1, r.Y)
	}

	item, ok := o.Selected()
	if !ok || item.Note == "" {
		o.preview.Reset()
		return
	}
	var rows []render.Line
	for i, para := range strings.Split(item.Note, "\n") {
		s := quiet
		if i == 0 || o.Kind == OverlayCommands {
			s = text
		}
		rows = append(rows, render.WrapText(para, max(r.W-2, 8), s)...)
	}
	body := r.Pad(1, 0, 0, 0)
	top := o.preview.Top()
	if item.Note != o.previewText || o.preview.Rect().W != body.W {
		top = 0
	}
	o.previewText = item.Note
	o.preview.Set(body, 1, len(rows), top)
	top = o.preview.Top()
	if len(rows) > body.H {
		hint := fmt.Sprintf(" %d-%d/%d ", top+1, top+body.H, len(rows))
		if r.W >= 44 {
			hint = " Shift+Up/Down" + hint
		}
		if render.StringWidth(hint)+render.StringWidth(o.position())+6 <= r.W {
			render.Styled(hint, quiet).Draw(b, r.X+1, r.Y)
		}
	}
	for i, l := range rows[top:min(top+body.H, len(rows))] {
		render.Styled(" ", quiet).Concat(l).Truncate(r.W).Draw(b, r.X, body.Y+i)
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

// HelpOverlay renders the binding table, grouped by context, followed by
// available slash commands.
//
// It is generated from the same table the dispatcher resolves against, so it
// cannot document a key the UI does not implement.
func HelpOverlay(cmds ...CommandSpec) *Overlay {
	var items []Item
	seen := map[Context]bool{}
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxTextEdit, CtxScrollback, CtxInspector, CtxDashboard, CtxApproval, CtxOverlay} {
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
	if len(cmds) == 0 {
		cmds = uiCommands
	}
	if len(cmds) > 0 {
		items = append(items, Item{Label: "── Slash Commands ──", Status: StatusInfo, Header: true})
		for _, spec := range cmds {
			lbl := "/" + spec.Name
			if spec.Args != "" {
				lbl += " " + spec.Args
			}
			items = append(items, Item{
				Label:  lbl,
				Detail: spec.Summary,
			})
		}
	}
	labelW := 0
	for _, it := range items {
		if !it.Header {
			labelW = max(labelW, render.StringWidth(it.Label))
		}
	}
	o := NewOverlay(OverlayHelp, "keyboard shortcuts", items, true)
	o.Align = min(labelW, 28)
	return o
}

// SessionsOverlay renders the active sessions list for quick switching.
func SessionsOverlay(views []*AgentView, active int) *Overlay {
	return SessionsOverlayWithDaemon(views, active, nil)
}

// SessionsOverlayWithDaemon renders open sessions alongside scheduled, running,
// completed, and approval-parked sessions managed by the local manvi serve daemon.
func SessionsOverlayWithDaemon(views []*AgentView, active int, daemon []DaemonSessionSummary) *Overlay {
	return sessionsOverlayAt(views, active, daemon, clockOr(nil))
}

// sessionsOverlay is the session picker for this app, its ages and countdowns
// measured on the app's clock.
func (a *App) sessionsOverlay() *Overlay {
	return sessionsOverlayAt(a.views, a.active, a.daemonSessions, a.clock())
}

func sessionsOverlayAt(views []*AgentView, active int, daemon []DaemonSessionSummary, now time.Time) *Overlay {
	var items []Item
	openByViewID := make(map[string]bool, len(views))
	// Only a session's newest schedule describes it: an older failure would
	// otherwise mark an open tab for good.
	newest := make(map[string]DaemonSessionSummary, len(views))
	for _, ds := range daemon {
		if cur, ok := newest[ds.ViewID]; ds.ViewID != "" && (!ok || ds.RunAt.After(cur.RunAt)) {
			newest[ds.ViewID] = ds
		}
	}
	daemonDown := false
	for i, v := range views {
		openByViewID[v.ID] = true
		daemonDown = daemonDown || v.Status.DaemonDown
		status := StatusPass
		chip := "ready"
		switch {
		case v.Closing():
			status = StatusWarn
			chip = "closing"
		case v.Approval() != nil || v.scheduledState == "approval_waiting":
			status = StatusWarn
			chip = "approval needed"
		case v.Error() != "":
			status = StatusBlock
			chip = "error: " + v.Error()
		case v.Status.Busy:
			status = StatusInfo
			chip = "working: " + v.Status.BusyLabel
		case v.scheduledState == "running":
			status = StatusInfo
			chip = "daemon running"
		case v.scheduledState == "pending" && !v.scheduledUntil.IsZero():
			status = StatusInfo
			if rem := v.scheduledUntil.Sub(now); rem > 0 {
				chip = "scheduled in " + formatCountdownShort(rem)
			} else {
				chip = "scheduled due"
			}
		case v.Status.DaemonDown && scheduleActive(newest[v.ID].Status):
			status = StatusWarn
			chip = "scheduled, daemon off"
		case newest[v.ID].Status == "failed":
			status = StatusBlock
			chip = "scheduled failed"
			if why := flatLine(newest[v.ID].LastError); why != "" {
				chip += ": " + why
			}
		}
		parts := []string{chip}
		if v.Status.Model != "" {
			parts = append(parts, v.Status.Model)
		}
		if v.Status.TaskID != "" {
			parts = append(parts, "task: "+v.Status.TaskID)
		}
		if !v.Activity().IsZero() {
			parts = append(parts, shortDuration(now.Sub(v.Activity()))+" ago")
		}
		marker := ""
		if i == active {
			marker = " (active)"
		}
		items = append(items, Item{
			Label:       fmt.Sprintf("[%d] %s%s", i+1, v.Title, marker),
			Detail:      strings.Join(parts, " "),
			DetailParts: parts,
			Value:       v.ID,
			Status:      status,
		})
	}
	for _, ds := range daemon {
		if ds.ViewID != "" && openByViewID[ds.ViewID] {
			continue
		}
		status := StatusInfo
		chip := ds.Status
		switch ds.Status {
		case "pending":
			if !ds.RunAt.IsZero() {
				if rem := ds.RunAt.Sub(now); rem > 0 {
					chip = "scheduled in " + formatCountdownShort(rem)
				} else {
					chip = "scheduled due"
				}
			} else {
				chip = "scheduled"
			}
		case "running":
			chip = "daemon running"
		case "approval_waiting":
			status = StatusWarn
			chip = "approval parked"
		case "completed":
			status = StatusPass
			chip = "scheduled done"
		case "failed":
			status = StatusBlock
			chip = "scheduled failed"
		case "cancelled":
			status = StatusNeutral
			chip = "cancelled"
		}
		if daemonDown && scheduleActive(ds.Status) {
			status = StatusWarn
			chip = "scheduled, daemon off"
		}
		parts := []string{chip}
		if p := strings.TrimSpace(ds.Prompt); p != "" {
			if len(p) > 40 {
				p = p[:37] + "..."
			}
			parts = append(parts, p)
		}
		if why := flatLine(ds.LastError); why != "" && ds.Status == "failed" {
			parts = append(parts, why)
		}
		labelID := ds.SessionID
		if len(labelID) > 12 {
			labelID = labelID[:12]
		}
		items = append(items, Item{
			Label:       fmt.Sprintf("[daemon] %s", labelID),
			Detail:      strings.Join(parts, " "),
			DetailParts: parts,
			Value:       "resume:" + ds.SessionID,
			Status:      status,
		})
	}
	return NewOverlay(OverlaySessions, "switch session", items, true)
}

// ThemeOverlay lists available color palettes.
func ThemeOverlay(current string) *Overlay {
	items := []Item{
		{Label: "Dark", Detail: "dark with crimson accent (default)", Value: "dark", Status: StatusPass},
		{Label: "Light", Detail: "high-contrast light background", Value: "light", Status: StatusInfo},
		{Label: "Plain", Detail: "monochrome / NO_COLOR fallback", Value: "plain", Status: StatusNeutral},
		{Label: "Terminal", Detail: "uses host terminal colors", Value: "terminal", Status: StatusInfo},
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
		o.query.Placeholder = "filter, or: changed, safety, startup"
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

	// The note answers what the row does not already show: what the setting
	// does, any untruncated value or error diagnostic, posture provenance,
	// legal choices, safety status, and what Enter will do with it.
	// Each paragraph is one line of its own: a newline inside a value or a
	// description would otherwise start a paragraph and push the last one,
	// what Enter does, out of the strip.
	summary := ui.OneLine(s.Summary)
	if summary == "" {
		summary = s.Key + " has no description"
	}
	var meta []string
	switch {
	case s.Origin == settingOriginError:
		// The value is the lookup's failure, and says so itself.
		meta = append(meta, ui.OneLine(s.Value))
	case render.StringWidth(s.Value) > valueW:
		meta = append(meta, "value: "+ui.OneLine(s.Value))
	}
	if strings.HasPrefix(s.Origin, postureKey) {
		if !changed {
			meta = append(meta, "default, from "+s.Origin)
		} else {
			meta = append(meta, "from "+s.Origin)
		}
	}
	if len(s.Choices) > 0 {
		meta = append(meta, "one of: "+ui.OneLine(strings.Join(s.Choices, ", ")))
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
	if s.Mutable == "human" {
		how = append(how, "enter fills in /flags set "+s.Key)
	}
	noteParts := []string{summary}
	if len(meta) > 0 {
		noteParts = append(noteParts, strings.Join(meta, "; "))
	}
	if len(how) > 0 {
		noteParts = append(noteParts, strings.Join(how, "; "))
	}
	return Item{
		Label: settingLabel(s), Detail: detail, Value: s.Key, Status: status,
		Note: strings.Join(noteParts, "\n"),
		Tags: tags,
	}
}

// SearchOverlay builds the transcript search prompt.
func SearchOverlay(initial string) *Overlay {
	o := NewOverlay(OverlaySearch, "search transcript", nil, true)
	if o.query != nil {
		o.query.Placeholder = "Enter to jump"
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
			blocks := extractCodeBlocks(reply)
			var standalone []codeBlock
			for _, cb := range blocks {
				if cb.Index == 0 {
					standalone = append(standalone, cb)
					continue
				}
				lang := cb.Lang
				if lang == "" {
					lang = "code"
				}
				detail := fmt.Sprintf("%d lines", strings.Count(cb.Code, "\n")+1)
				if cb.Open {
					detail += " · unfinished"
				}
				add(fmt.Sprintf("Code block #%d (%s)", cb.Index, lang), detail, cb.Code)
			}
			for _, it := range commandsFromBlocks(standalone) {
				add("SSH", it.Label, it.Value)
				items[len(items)-1].Note = it.Value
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
					a.emitNotice(TopicSearchMatch, v.Scroll.SearchStatus()+" (n/N jumps)", StatusInfo)
				} else {
					a.emitNotice(TopicDiagnostic, "no matches for: "+query, StatusWarn)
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
			v := a.targetView()
			if v == nil || v.Closing() {
				return nil
			}
			v.SetTitle(newTitle)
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
		if storeID, ok := strings.CutPrefix(item.Value, "resume:"); ok && storeID != "" {
			return []Effect{EffectResumeSession{StoreID: storeID}}
		}
		for i, v := range a.views {
			if v.ID == item.Value {
				a.showSession(i)
			}
		}
		return nil
	case OverlayTheme:
		a.overlay = nil
		a.setTheme(item.Value)
		return nil
	case OverlaySuggestions:
		a.overlay = nil
		a.draftSuggestion(item.Value)
		return nil
	case OverlayCommands:
		a.overlay = nil
		return []Effect{EffectCopy{Text: item.Value, Label: "command"}}
	case OverlayCopy:
		a.overlay = nil
		return []Effect{EffectCopy{Text: item.Value, Label: item.Label}}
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
