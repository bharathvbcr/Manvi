package tui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Entry is one item in a scrollback: an event, plus the view state that belongs
// to the terminal rather than to the event — whether it is folded, and the
// wrapped lines cached for the width it was last drawn at.
type Entry struct {
	Event ui.Event
	// Body accumulates streamed assistant text, which arrives as many events
	// and is one entry.
	Body strings.Builder
	// secrets is the transcript's scrubber; see scrub.go.
	secrets *credentials.Scrubber
	// Folded hides the entry's detail, keeping its summary line.
	Folded bool
	// Foldable is false for entries with nothing to hide.
	Foldable bool

	// live marks a thought still arriving. It is drawn as its last few rows
	// under a heading, and settle folds it to the heading alone.
	live bool
	// discarded marks an abandoned partial thought from a failed stream attempt
	// that was retried; it is excluded from completed step counts in TabThink
	// and work capsules.
	discarded bool
	// until is when the last piece of a streamed entry arrived, which with the
	// event's own time is how long a thought took.
	until time.Time
	// foldSet records that the operator chose this entry's fold state, so
	// settle does not undo an entry opened on purpose.
	foldSet      bool
	lowerCommand *string
	progress     bool // long paragraph followed by a model tool call

	// call is the tool call a result answers. When under is false (the result
	// came straight after the call), the result's row names the call and the
	// call's own row is absorbed. When under is true, the call keeps its own
	// row above the intervening decision entries while the result retains the
	// link for diff rendering and slash-command detection.
	call *Entry
	// absorbed marks an entry that draws no rows because another row says what
	// it would: a call whose result took its row, or a result that only
	// repeats the decision above it or confirms the call above it.
	absorbed bool
	// quietHidden marks a routine non-degraded entry (healthy index report or
	// repeated same-target stateless-reasoning notice) that is hidden in
	// VerbosityQuiet mode while retained in Scrollback.entries for Verbose mode.
	quietHidden bool
	// result is the result a call was paired with, absorbed or not. A call that
	// keeps its own row is worded by how that came out.
	result *Entry
	// under marks a result whose call is still drawn above it, with a decision
	// on the call between them. It does not name the call a second time.
	under bool
	// operator marks a command the operator typed (a call whose tool name starts
	// with "/") and the result that answers it. It is held here rather than on
	// ui.Event, which is a wire contract. Such an entry opens unfolded and is
	// never gathered into a work capsule: it is what the operator asked to see,
	// not intermediate agent work to summarise.
	operator bool

	cacheWidth     int
	cacheFolded    bool
	cacheTheme     string
	cacheGraphics  render.GraphicsProtocol
	cacheWorkspace string
	cacheLines     []render.Line
	imageSpans     []entryImageSpan
	cacheMeta      []rowMeta

	// stream keeps a growing reply's finished rows, so a delta re-renders the
	// line it extended rather than the whole reply. Two slots, because a frame
	// over a transcript shorter than the pane lays the entry out at two widths;
	// see streamRows.
	stream     [2]streamSlot
	streamLast int

	// fences is where a thought's code blocks open and close, for the parts of
	// it that are drawn from the middle while it is live.
	fences fenceTrack
	// late marks a thought that arrived after its turn was force-stopped. More
	// of it joins it, though it is not live.
	late bool

	// lower is the text lowercased for search, and lowerOf the text it was
	// made from. Comparing against the text rather than clearing on every
	// delta keeps the copy correct whatever changed the text; the comparison
	// costs nothing in the usual case, as an unchanged body is the same
	// string and a grown one is a longer one.
	lowerOf, lower string

	// whole renders a reply in one pass, without the stream slots. Only tests
	// set it: it is the reference the slots are checked against, and a
	// reference that went through the slots' code would share their bugs.
	whole bool

	// editStatsDone memoizes the added/removed line counts extracted from a
	// patch_file or write_file tool call's JSON arguments so repeated work
	// capsule rebuilds do not re-parse Arguments or re-split content.
	editStatsDone bool
	editAdded     int
	editRemoved   int
}

// streamSlot is a reply's finished rows at one body width and theme.
type streamSlot struct {
	body  int
	theme string
	used  bool
	// src is the prefix of the text that rows describes. It ends just past a
	// line break, or is empty: text after the last break is the line still
	// arriving, and is never cached.
	src string
	// rows are src's rows in their final form, gutter and attribution
	// applied, so a delta copies them rather than rebuilding each. The marker
	// and attribution come from the event, which an entry never changes once
	// appended; only its body grows.
	rows []render.Line
	meta []rowMeta
	// md is the markdown state at the end of src.
	md mdState
	// open holds the finished rows of the line after src, for a line that is a
	// plain paragraph and long; see openLine.
	open openLine
}

// openLine is the rows of a reply's open line that can no longer change.
//
// A reply that is one long paragraph — a base64 blob, minified JSON, a table
// row, or a long formatted paragraph — never reaches a line break, so the
// finished-line cache above holds nothing of it, and every frame wrapped the
// whole line from its first byte and put every row through finishRow: the
// square of its length over the stream. Wrapping is greedy, and a row's width
// is the sum of its runes', so a row followed by openKeep more rows and
// strictly before any unresolved inline delimiter cannot change when text is
// added after them, and parsing and wrapping from the start of a clean raw
// byte boundary reproduces it and every row after. openLine keeps those
// finished rows in their final form, and the raw byte prefix they describe; a
// frame parses and wraps only from there.
//
// It exists only for a line that settled says is a paragraph for good. A
// width change (a slot is one width), a line break, an unmodeled space rune,
// or text that is not an extension of what the rows describe drops it, and
// the line is laid out whole.
type openLine struct {
	// base is the number of the slot's rows ahead of the line; the rows here are
	// numbered from it, which finishRow needs to tell the first row of the
	// reply from the others.
	base int
	// prefix is the raw text of the open line the rows describe. A frame's open
	// line must begin with it. An unchanged prefix of a builder's buffer is the
	// same memory, which the comparison notices before reading a byte.
	prefix string
	rows   []render.Line
	meta   []rowMeta
	// next is how the row after those was wrapped, which the text left cannot
	// tell: the blanks dropped ahead of it may be inside a styled span.
	next rowMeta
	// drawn is the end of the text those rows were wrapped from, in which a
	// credential that a later piece completes may begin.
	drawn string
}

const (
	// openKeep is how many of the last rows of the open line are laid out
	// again every frame rather than kept. A delta changes the last row, and
	// can move a word from it to a new one; the row before is the margin for a
	// width that was only provisional — a multi-byte rune cut between deltas is
	// counted as invalid bytes, one column each, until its last byte arrives.
	// Such a rune is at most three bytes in the open and so spans at most
	// two rows once a row is at least two columns wide (openMinWidth).
	openKeep     = 2
	openMinWidth = 4
)

// text is the entry's body: streamed text if it accumulated any, otherwise the
// event's own.
func (e *Entry) text() string {
	if e.Body.Len() > 0 {
		return e.Body.String()
	}
	return e.Event.Text
}

// editStats returns the memoized added and removed line counts for a succeeded
// patch_file or write_file tool call, parsing JSON arguments at most once per
// entry.
func (e *Entry) editStats(name string) (added, removed int) {
	if e.editStatsDone {
		return e.editAdded, e.editRemoved
	}
	e.editStatsDone = true
	if name != "patch_file" && name != "write_file" {
		return 0, 0
	}
	fields := callArgs(e.Event)
	switch name {
	case "patch_file":
		if a, r, ok := editSize(fields); ok {
			e.editAdded = a
			e.editRemoved = r
		}
	case "write_file":
		if content, _ := fields["content"].(string); content != "" {
			e.editAdded = strings.Count(strings.TrimRight(content, "\n"), "\n") + 1
		}
	}
	return e.editAdded, e.editRemoved
}

// Status classifies the entry for colouring.
//
// The order of the checks is the whole point. A tool result that succeeded but
// was allowed by a grant is reported as granted, not as a pass, and one reached
// with a check that could not run is reported as degraded. Only an outcome with
// no qualification at all is allowed to be StatusPass — that is the rendering
// half of the invariant the policy layer enforces.
func (e *Entry) Status() StatusKind {
	ev := e.Event
	if len(ev.Degraded) > 0 {
		return StatusDegraded
	}
	if len(ev.Weakened) > 0 {
		return StatusWarn
	}
	if ev.GrantID != "" || ev.EarlierGrants > 0 || ev.Demoted != "" {
		return StatusGranted
	}

	switch ev.Kind {
	case ui.KindError:
		return StatusBlock
	case ui.KindPolicy:
		if ui.IsHardRule(ev.Severity) {
			return StatusBlock
		}
		return StatusWarn
	case ui.KindApproval:
		return StatusWarn
	case ui.KindToolResult:
		if ev.IsError {
			return StatusBlock
		}
		return StatusPass
	case ui.KindLease:
		return StatusInfo
	case ui.KindNotice, ui.KindUsage, ui.KindReasoning:
		return StatusNeutral
	}
	return StatusNeutral
}

// marker is the gutter glyph.
func (e *Entry) marker(g Glyphs) string {
	switch e.Event.Kind {
	case ui.KindToolStart:
		return g.Tool
	case ui.KindLease:
		return g.Lease
	case ui.KindTurnStart:
		return g.Prompt
	case ui.KindHarnessMessage:
		return g.VBar
	case ui.KindReasoning:
		return g.Thought
	case ui.KindText, ui.KindSessionStart, ui.KindUsage:
		return " "
	}
	switch e.Status() {
	case StatusPass:
		return g.Pass
	case StatusBlock:
		return g.Block
	case StatusWarn:
		return g.Warn
	case StatusGranted:
		return g.Granted
	case StatusDegraded:
		return g.Degraded
	}
	return g.Bullet
}

// neverGrantable tells the operator that no override can clear a hard denial.
const hardDenyLabel = "this rule is never grantable"
const neverGrantable = hardDenyLabel + "; change the approach"

// Summary is the single line an entry collapses to.
func (e *Entry) Summary(th Theme, width int) render.Line {
	g := th.Glyphs()
	st := th.Status(e.Status())
	ev := e.Event

	var head string
	switch ev.Kind {
	case ui.KindToolStart:
		head = ev.Tool
	case ui.KindToolResult:
		head = "result"
	case ui.KindPolicy:
		head = ev.Rule
		if head == "" {
			head = "policy"
			if len(ev.Degraded) > 0 {
				head = "degraded"
			}
		}
	case ui.KindText:
		head = "assistant"
	case ui.KindReasoning:
		head = e.thoughtLabel()
	case ui.KindTurnStart:
		head = "you"
	default:
		head = string(ev.Kind)
	}

	line := render.Line{}
	if ev.Kind == ui.KindReasoning {
		// A finished thought is its heading and nothing else. The gutter mark
		// already says what the row is, and the first words of the thinking
		// beside it were a second line of reply nobody asked to read.
		if ev.Agent != "" {
			line = line.Append("["+ev.Agent+"] ", th.Subtle())
		}
		return line.Append(head, th.Muted()).Truncate(width)
	}
	if e.Foldable {
		line = line.Append(g.Collapsed+" ", th.Subtle())
	}
	// A sub-agent's evidence is forwarded into this session's transcript, so
	// each such line has to say which child it came from. Set and rendered
	// nowhere was the condition ui.Event.Agent's own doc rules out: two agents'
	// evidence in one stream is only readable if each line says whose it is.
	if ev.Agent != "" {
		line = line.Append("["+ev.Agent+"] ", th.Subtle())
	}
	line = line.Append(head+"  ", st)
	text := e.text()
	if ev.Kind == ui.KindPolicy && strings.TrimSpace(text) == "" {
		// A decision with no reason still says what it is about: a rule-less
		// one drew a blank row.
		switch deg := visibleDegraded(ev); {
		case len(deg) == 1:
			text = deg[0]
		case len(deg) > 1:
			text = fmt.Sprintf("%d caveats", len(deg))
		case ev.Demoted != "":
			text = "allowed by " + ev.Demoted
		}
	}
	line = line.Append(summaryBody(text, width), th.Muted())
	return line.Truncate(width)
}

// summaryBody is the folded entry's text: its first line, trimmed, tabs as
// spaces, marked when more follows.
//
// Only as much is built as a summary width columns wide can show. Built whole,
// a folded multi-megabyte result copied its entire first line — and for a
// single-line result that is all of it — to keep a few dozen columns. Cutting
// early is exact because a width is a sum over runes, so once a prefix is
// wider than the summary the rest cannot change what Truncate keeps; the one
// thing beyond the cut that can is trailing whitespace the trim would have
// removed, so the long form is kept whenever only whitespace follows.
func summaryBody(text string, width int) string {
	whole := func() string { return strings.ReplaceAll(strings.TrimSpace(firstLine(text)), "\t", " ") }
	line, more := text, false
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		line, more = text[:i], true
	}
	line = strings.TrimLeftFunc(line, unicode.IsSpace)
	used := 0
	for pos := 0; pos < len(line); {
		cluster, _ := render.NextGrapheme(line[pos:])
		cw := 1
		if cluster != "\t" {
			cw = render.StringWidth(cluster)
		}
		end := pos + len(cluster)
		pos = end
		if used += cw; used <= width {
			continue
		}
		rest := line[end:]
		if !more && strings.IndexFunc(rest, func(r rune) bool { return !unicode.IsSpace(r) }) < 0 {
			return whole()
		}
		return strings.ReplaceAll(line[:end], "\t", " ")
	}
	return whole()
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

// Lines renders the entry to a width, caching the result.
//
// The cache is keyed on everything that changes the output. Keying it on width
// alone is the obvious version and it is wrong: folding an entry or switching
// theme leaves the stale lines on screen, and the bug looks like a rendering
// glitch rather than a cache miss.
func (e *Entry) Lines(th Theme, width int) []render.Line {
	lines, _ := e.linesAndMeta(th, width)
	return lines
}

// linesAndMeta renders the entry to a width, returning both rendered lines and
// per-row selection metadata, cached together.
func (e *Entry) linesAndMeta(th Theme, width int) ([]render.Line, []rowMeta) {
	if width <= 0 || e.absorbed {
		// An absorbed call has no rows of its own: its result's row names it.
		return []render.Line{}, []rowMeta{}
	}
	if e.cacheLines != nil && e.cacheWidth == width &&
		e.cacheFolded == e.Folded && e.cacheTheme == th.Name &&
		e.cacheGraphics == th.Graphics && e.cacheWorkspace == th.WorkspaceRoot {
		return e.cacheLines, e.cacheMeta
	}
	lines, meta := e.buildWithMeta(th, width)
	e.cacheLines, e.cacheMeta, e.cacheWidth, e.cacheFolded = lines, meta, width, e.Folded
	e.cacheTheme, e.cacheGraphics, e.cacheWorkspace = th.Name, th.Graphics, th.WorkspaceRoot
	return lines, meta
}

// linesAt renders the entry to a width without overwriting its cache slot.
// Secondary surfaces (such as the dashboard preview pane) use this so they
// do not evict the main scrollback's cached lines.
func (e *Entry) linesAt(th Theme, width int) []render.Line {
	if width <= 0 || e.absorbed {
		return []render.Line{}
	}
	if e.cacheLines != nil && e.cacheWidth == width &&
		e.cacheFolded == e.Folded && e.cacheTheme == th.Name &&
		e.cacheGraphics == th.Graphics && e.cacheWorkspace == th.WorkspaceRoot {
		return e.cacheLines
	}
	// The placements belong with the lines in the cache slot.
	spans := e.imageSpans
	lines, _ := e.buildWithMeta(th, width)
	e.imageSpans = spans
	return lines
}

// Invalidate drops the cached rendering, for an entry whose body grew.
//
// The stream slots survive it. They are checked against the text itself on
// every use, and keeping them across a delta is their entire purpose.
func (e *Entry) Invalidate() {
	e.cacheLines = nil
	e.cacheMeta = nil
}

// settle releases the stream slots, for a reply that has stopped growing. They
// only pay for themselves while deltas arrive; afterwards they would hold a
// second index of the reply's rows, and a slot at a width the pane has left,
// for nothing — a later fold or resize renders the whole reply once either way.
//
// A thought that has stopped is also folded to its heading, unless the operator
// has set its fold themselves. It reports whether that changed what the entry
// draws, so the caller can lay it out again.
func (e *Entry) settle() bool {
	e.stream = [2]streamSlot{}
	if !e.live {
		return false
	}
	e.live = false
	e.fences = fenceTrack{}
	if !e.foldSet {
		e.Folded = true
	}
	e.Invalidate()
	return true
}

// thoughtLabel heads a model's thinking: that it is under way, or how long it
// took. The time comes from the events' own clocks, so it is the same on a
// resumed session as it was live, and is left out when they carry none.
func (e *Entry) thoughtLabel() string {
	if e.discarded {
		return "Thought (discarded)"
	}
	if e.live {
		return "Thinking"
	}
	if d := e.until.Sub(e.Event.At); !e.Event.At.IsZero() && d >= time.Second {
		return "Thought for " + shortDuration(d)
	}
	return "Thought"
}

// lowerText is the text lowercased, as search compares it.
func (e *Entry) lowerText() string {
	if t := e.text(); t != e.lowerOf {
		e.lowerOf, e.lower = t, strings.ToLower(t)
	}
	return e.lower
}

const gutter = 3

// Keep short roots intact. Long paths are available on expansion.
const compactRootWidth = 48

// gutterPad indents a continuation row under the marker.
var gutterPad = strings.Repeat(" ", gutter)

func (e *Entry) build(th Theme, width int) []render.Line {
	lines, _ := e.buildWithMeta(th, width)
	return lines
}

func (e *Entry) buildWithMeta(th Theme, width int) ([]render.Line, []rowMeta) {
	e.imageSpans = nil
	th.secrets = e.secrets
	g := th.Glyphs()
	ev := e.Event
	body := width - gutter
	if body < 8 {
		body = 8
	}

	if e.summarized() {
		// The summary, and under it whatever qualifies the outcome. A fold hides
		// detail; that a grant cleared this, or that a check did not run, is not
		// detail, and is said whether the entry is open or not.
		out, meta := e.qualifyWithMeta([]render.Line{e.Summary(th, body)}, []rowMeta{{}}, th, body)
		for i := range out {
			out[i] = e.finishRow(th, g, body, i, out[i])
			meta[i].chromeCols += gutter
		}
		return out, meta
	}

	out := []render.Line{}
	meta := []rowMeta{}
	// ready counts the leading rows of out already in their final form, which
	// only a streamed reply's cached rows are.
	ready := 0
	add := func(l render.Line) {
		out = append(out, l)
		meta = append(meta, rowMeta{})
	}
	addWithMeta := func(lines []render.Line, rm []rowMeta) {
		out = append(out, lines...)
		meta = append(meta, rm...)
	}
	addWrapped := func(text string, s render.Style) {
		lines, rm := wrapTextMeta(text, body, s)
		addWithMeta(lines, rm)
	}
	// addCapped is addWrapped for text of unbounded length — an error carrying
	// a command's whole stderr, a harness message quoting a payload — under the
	// cap tool results and reasoning take; see capRendered.
	addCapped := func(text string, s render.Style) {
		shown, rest := capRendered(text)
		addWrapped(shown, s)
		if rest != "" {
			addWrapped(omittedMarker(rest), th.Subtle())
		}
	}
	addDetailMarker := func() {
		marker := render.Styled(g.Collapsed+" details", th.Subtle())
		if n := len(out); n > ready && out[n-1].Width()+2+marker.Width() <= body {
			out[n-1] = out[n-1].Append("  ", th.Subtle()).Concat(marker)
		} else {
			add(marker)
		}
	}
	// addDetail draws a notice's secondary text a step quieter than its
	// headline, a paragraph per line of it. It was set by the producers and
	// drawn by nothing, so "open a new session to use the rebuilt graph" never
	// reached the one operator it was written for.
	addDetail := func(detail string) {
		if strings.TrimSpace(detail) == "" {
			return
		}
		if e.Folded {
			// Folded, the detail is a marker on the headline's last row, or a
			// row of its own when that row is full: still there, a keypress
			// away, and said to be there.
			addDetailMarker()
			return
		}
		for para := range strings.SplitSeq(detail, "\n") {
			if para = strings.TrimSpace(para); para != "" {
				shown, rest := capRendered(para)
				addWrapped(shown, th.Subtle())
				if rest != "" {
					addWrapped(omittedMarker(rest), th.Subtle())
				}
			}
		}
	}

	switch ev.Kind {
	case ui.KindSessionStart:
		// The mark opens every session, at its one-line rung: the transcript
		// is the wrong place for a splash, but the wrong place for an
		// unbranded first line too.
		title := render.Styled(logo.Name, th.AccentStyle())
		if th.LogoBlocks() {
			// The compact mark is one row, and a row narrower than it is none:
			// the plain name above stands in for it then.
			if mark := logo.Lines(logo.SizeCompact, th.Logo(), true, "", body); len(mark) > 0 {
				title = mark[0]
			}
		}
		title = title.Append("  "+orDash(ev.Posture), th.Muted()).
			Append("  "+g.Dot+"  ", th.Subtle()).
			Append(orDash(ev.Model), th.Muted())
		add(title.Truncate(body))

		if ev.WorkspaceRoot != "" || ev.GitBranch != "" {
			var parts []string
			if ws := compactStatusText(ev.WorkspaceRoot); ws != "" {
				if e.Folded && render.StringWidth(ws) > compactRootWidth {
					ws = g.Ellipsis + "/" + compactWorkspaceName(ws)
				}
				parts = append(parts, ws)
			}
			if br := compactStatusText(ev.GitBranch); br != "" {
				parts = append(parts, br)
			}
			if len(parts) > 0 {
				addWrapped(strings.Join(parts, "  "+g.Dot+"  "), th.Subtle())
			}
		}

		if effect := flags.DescribePosture(ev.Posture); effect.Relaxed {
			// Restated every session rather than once. The posture changes what
			// a clean run means, and an operator who has not seen it will read
			// a green result as an enforced one.
			if e.Folded && ev.Posture == flags.PostureYolo {
				addWrapped(effect.Short, th.Status(StatusWarn))
			} else {
				addWrapped(effect.Notice, th.Status(StatusWarn))
			}
		}
		if e.Folded {
			addDetailMarker()
		}

	case ui.KindTurnStart:
		// What was asked, wrapped in full. It was one row cut at the pane's
		// edge, which showed the start of a long question and an ellipsis where
		// the rest of it was. It is set apart by its weight and the prompt mark
		// in front of it, on the same ground as everything else: a filled band
		// behind it was a box around the one thing on screen the operator
		// already knows.
		asked := render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold}
		shown, rest := capRendered(ev.Text)
		rows, rm := wrapTextMeta(shown, body, asked)
		if n := len(rows); n > 0 {
			rows[n-1] = stamped(rows[n-1], e.clock(), body, th.Base(), th.Subtle())
		}
		addWithMeta(rows, rm)
		if rest != "" {
			addWrapped(omittedMarker(rest), th.Subtle())
		}
		for _, img := range ev.Images {
			baseRow := len(out)
			imgLines, span := renderImageAttachment(img, th, body, e.Folded)
			for _, l := range imgLines {
				add(l)
			}
			if span != nil {
				span.StartRow += baseRow
				e.imageSpans = append(e.imageSpans, *span)
			}
		}

	case ui.KindHarnessMessage:
		// Prefixed rather than merely styled. Colour alone is not a label: it
		// is invisible in a copied transcript, and a copied transcript is
		// exactly where a harness message attributed to the operator does its
		// damage.
		addCapped("harness: "+ev.Text, th.Status(StatusWarn))

	case ui.KindText:
		if e.whole {
			out, meta = renderMarkdownWithMeta(e.text(), th, body, false)
		} else {
			out, meta, ready = e.streamRowsWithMeta(th, body, g)
		}

	case ui.KindReasoning:
		quiet := th.Subtle().With(render.Italic)
		if e.live {
			// Still arriving: the heading and the last few rows, so a long
			// thought scrolls in place instead of pushing the transcript away.
			add(render.Styled(e.thoughtLabel()+"…", th.Muted().With(render.Italic)))
			tl, tm := e.tailReasoningRows(th, body, quiet, thoughtTail)
			addWithMeta(tl, tm)
			break
		}
		add(render.Styled(e.thoughtLabel(), th.Muted()))
		// Capped as a tool result is, and for the same reason: a model's
		// thinking can run to megabytes, and unfolding it rendered every byte.
		if placeholder := thoughtPlaceholder(e); placeholder != "" {
			add(render.Styled(placeholder, quiet))
		} else {
			shown, rest := capRendered(e.text())
			rl, rm := renderReasoningMarkdownWithMeta(shown, th, body, quiet)
			addWithMeta(rl, rm)
			if rest != "" {
				addWrapped(omittedMarker(rest), th.Subtle())
			}
		}

	case ui.KindToolStart:
		// A call still running. Once its result arrives this row is the
		// result's; see Entry.call. One that keeps its own row, because a
		// decision sits between it and its result, is in the past tense once
		// that result is in.
		switch {
		case e.result == nil:
			add(callLine(ev, th, callRunning).Truncate(body))
		case e.result.Event.IsError:
			add(failedCall(callLine(ev, th, callFailed), th, body, ""))
		default:
			add(callLine(ev, th, callDone).Truncate(body))
			if e.Foldable && !e.Folded {
				if ed, ok := extractFileEdit(ev, 0); ok {
					dl, dm := renderEditDiffWithOptsMeta(ed, th, body, diffChromeOpts{
						SuppressHeader: true,
						MaxLines:       renderedMaxLines,
					})
					addWithMeta(dl, dm)
				}
			}
		}

	case ui.KindToolResult:
		// What a tool printed, drawn as it printed it and a step quieter than
		// the reply around it.
		// On a terminal of sixteen colours the secondary text colour is the
		// one dark grey, which is fine for a label and not for forty lines of
		// output; there a result keeps the text colour.
		plain := th.Muted()
		if th.reducedPalette() {
			plain = th.Base()
		}
		head := e.resultHead(th)
		text := e.text()
		// What a failed call printed is set in from the calls around it behind
		// a rule in the failure colour. Flush with them and in the text colour,
		// each line of it read as one more row of the transcript: a "FAIL" under
		// "Ran go test" was in the same column and the same white as "Ran".
		quote, inner, quoteChrome := func(l render.Line) render.Line { return l }, body, 0
		if ev.IsError {
			rule := render.Styled(g.VBar+" ", render.Style{Fg: th.Danger, Bg: th.Bg})
			if w := body - rule.Width(); w >= 8 {
				quote, inner, quoteChrome = func(l render.Line) render.Line { return rule.Concat(l) }, w, rule.Width()
			}
		}
		// One line of error is said on the call's row, as one line of output
		// is: "Editing a.go · target not found". More than that is the block.
		said := ""
		if ev.IsError && e.Folded && len(head) > 0 {
			if one := strings.TrimSpace(text); one != "" && !strings.Contains(one, "\n") && len(one) <= body*4 {
				said = expandTabs(one)
			}
		}
		oneRow := false
		if ev.IsError && len(head) > 0 {
			bare := head.Width()
			head = failedCall(head, th, body, said)
			oneRow = said != "" && head.Width() > bare && strings.HasSuffix(head.Text(), said)
		}
		switch {
		case e.Folded && !ev.IsError, strings.TrimSpace(text) == "" && len(ev.Images) == 0:
			// A call that worked is one row: what was called and how much it
			// printed. The output is a keypress away, and a transcript that
			// showed the head of every file read had no room for the reply.
			add(e.outcomeRow(head, text, th, body, plain))
			if e.Folded && len(ev.Images) > 0 {
				for _, img := range ev.Images {
					add(formatImageHeader(img, th, true).Truncate(body))
				}
			}
		case oneRow:
			add(head)
		case e.Folded:
			// One that failed keeps the head of what it printed: that is the
			// part of a turn a reader came for.
			if len(head) > 0 {
				add(head.Truncate(body))
			}
			rows, rm, hidden := e.previewWithMeta(th, inner, plain)
			addChromeMeta(rm, quoteChrome)
			for i, l := range rows {
				out = append(out, quote(l))
				meta = append(meta, rm[i])
			}
			if hidden != "" {
				out = append(out, quote(render.Styled(hidden, th.Subtle())))
				meta = append(meta, rowMeta{chromeCols: quoteChrome})
			}
			for _, img := range ev.Images {
				out = append(out, quote(formatImageHeader(img, th, true).Truncate(inner)))
				meta = append(meta, rowMeta{chromeCols: quoteChrome})
			}
		default:
			if len(head) > 0 {
				add(head.Truncate(body))
			}
			// When unfolding a successful file edit, render the synthesized
			// unified/side-by-side diff above what the tool said (including any
			// appended navigator impact notes or reuse notes).
			if !ev.IsError && e.call != nil {
				if ed, ok := extractFileEdit(e.call.Event, 0); ok {
					dl, dm := renderEditDiffWithOptsMeta(ed, th, inner, diffChromeOpts{
						SuppressHeader: true,
						MaxLines:       renderedMaxLines,
					})
					addChromeMeta(dm, quoteChrome)
					for i, l := range dl {
						out = append(out, quote(l))
						meta = append(meta, dm[i])
					}
				}
			}
			if strings.TrimSpace(text) != "" {
				shown, rest := capRendered(text)
				if rest == "" {
					// The line break a command's output ends with is not a row.
					shown = strings.TrimRight(shown, "\n")
				}
				pl, pm := renderPreWithMeta(shown, th, inner, plain)
				addChromeMeta(pm, quoteChrome)
				for i, l := range pl {
					out = append(out, quote(l))
					meta = append(meta, pm[i])
				}
				if rest != "" {
					addWrapped(omittedMarker(rest), th.Subtle())
				}
			}
			for _, img := range ev.Images {
				baseRow := len(out)
				imgLines, span := renderImageAttachment(img, th, inner, false)
				for _, l := range imgLines {
					out = append(out, quote(l))
					meta = append(meta, rowMeta{chromeCols: quoteChrome})
				}
				if span != nil {
					span.StartRow += baseRow
					span.Col = quoteChrome
					e.imageSpans = append(e.imageSpans, *span)
				}
			}
		}

	case ui.KindPolicy:
		// The decision, and the rule that made it beside it where it fits.
		note := ev.Rule
		if ev.Rule != "" && ev.Severity != "" {
			note += " (" + ev.Severity + ")"
		}
		if strings.TrimSpace(ev.Text) != "" || note != "" {
			shown, rest := capRendered(ev.Text)
			wl, wm := wrapTextMeta(shown, body, th.Status(e.Status()))
			tl, tm := trailedWithMeta(wl, wm, note, th, body)
			addWithMeta(tl, tm)
			if rest != "" {
				addWrapped(omittedMarker(rest), th.Subtle())
			}
		}
		if ui.IsHardRule(ev.Severity) {
			label := neverGrantable
			if ev.Demoted != "" {
				// It ran, so there is no approach left to change.
				label = hardDenyLabel
			}
			addWrapped(label, th.Subtle())
		}

	case ui.KindApproval:
		// A question raised through this same seam has no blocked path. The
		// rule is then left out rather than printed with an empty subject, which
		// reads as a rule that fired on nothing.
		note := ""
		if ev.Path != "" {
			note = ev.Rule
		}
		wl, wm := wrapTextMeta(ev.Text, body, th.Status(StatusWarn).With(render.Bold))
		tl, tm := trailedWithMeta(wl, wm, note, th, body)
		addWithMeta(tl, tm)
		if ev.Path != "" {
			// The subject is shown whole, wrapped, and called what it is — the
			// same rows the approval card draws.
			srows := ui.DecisionRows(ev.Subject, ev.Path, body)
			slines := subjectLines(srows, th.Subtle(), th.Muted())
			for i, l := range slines {
				m := rowMeta{}
				if i > 0 && !srows[i].Footer {
					m.softWrapped = true
					m.chromeCols = ui.SubjectLabelWidth
				}
				out = append(out, l)
				meta = append(meta, m)
			}
		}

	case ui.KindApprovalDone:
		add(render.Styled(g.Arrow+" "+ev.Text, th.Muted()))

	case ui.KindLease:
		add(render.Styled(ev.Text, th.Status(StatusInfo)))

	case ui.KindUsage:
		tokens := groupDigits(ev.InputTokens) + " in / " + groupDigits(ev.OutputTokens) + " out"
		// The cost and the split by model, composed by whoever priced the
		// usage; see ui.ModelUsage. One model's cost sits beside the count, as
		// the turn's closing line; a split by model keeps a row for each.
		var priced []string
		for _, line := range strings.Split(ev.Text, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				priced = append(priced, line)
			}
		}
		if len(priced) == 1 {
			addWrapped(tokens+" "+g.Dot+" "+priced[0], th.Subtle())
			break
		}
		add(render.Styled(tokens, th.Subtle()))
		for _, line := range priced {
			addWrapped("  "+line, th.Subtle())
		}

	case ui.KindReport:
		add(render.Styled(ev.Text, th.Strong()))
		addDetail(ev.Detail)

	case ui.KindError:
		addCapped(ev.Text, th.Status(StatusBlock))
		addDetail(ev.Detail)

	case ui.KindNotice:
		addCapped(e.text(), th.Muted())
		addDetail(ev.Detail)

	default:
		addCapped(e.text(), th.Muted())
	}

	out, meta = e.qualifyWithMeta(out, meta, th, body)

	if len(out) == 0 {
		out = append(out, render.Line{})
		meta = append(meta, rowMeta{})
	}
	for i := ready; i < len(out); i++ {
		out[i] = e.finishRow(th, g, body, i, out[i])
		meta[i].chromeCols += gutter
	}
	if th.Graphics != render.GraphicsNone {
		for i, m := range meta {
			if m.image != nil {
				span := *m.image
				span.StartRow, span.Col = i, m.chromeCols-gutter
				e.imageSpans = append(e.imageSpans, span)
			}
		}
	}
	return out, meta
}

func (e *Entry) qualify(out []render.Line, th Theme, body int) []render.Line {
	lines, _ := e.qualifyWithMeta(out, make([]rowMeta, len(out)), th, body)
	return lines
}

// qualifyWithMeta appends the qualification block along with row metadata.
func (e *Entry) qualifyWithMeta(out []render.Line, meta []rowMeta, th Theme, body int) ([]render.Line, []rowMeta) {
	return e.qualifyCounted(out, meta, th, body, "")
}

// qualifyCounted is qualifyWithMeta with suffix after each list of checks: how
// many calls one row stands for.
func (e *Entry) qualifyCounted(out []render.Line, meta []rowMeta, th Theme, body int, suffix string) ([]render.Line, []rowMeta) {
	ev := e.Event
	addWrapped := func(text string, s render.Style) {
		lines, rm := wrapTextMeta(text, body, s)
		out = append(out, lines...)
		meta = append(meta, rm...)
	}
	if ev.Demoted != "" {
		addWrapped(fmt.Sprintf("%s would have blocked this — allowed by %s", ev.Rule, ev.Demoted),
			th.Status(StatusGranted))
	}
	if ev.GrantID != "" {
		addWrapped(fmt.Sprintf("cleared by %s (%s) — not a clean pass", ev.GrantID, ev.GrantedBy),
			th.Status(StatusGranted))
	}
	if deg := visibleDegraded(ev); len(deg) > 0 {
		// Printing nothing here is what would make an unexamined result look
		// examined, so it is never hidden. A folded notice, report, policy
		// decision, or tool result states how many checks did not run;
		// unfolding names each.
		folds := ev.Kind == ui.KindNotice || ev.Kind == ui.KindReport || ev.Kind == ui.KindPolicy || ev.Kind == ui.KindToolResult
		unrun, outcomes := ui.SplitDegraded(deg)
		for _, part := range []struct {
			label string
			items []string
		}{{ui.UnrunLabel, unrun}, {ui.NotCleanLabel, outcomes}} {
			if len(part.items) == 0 {
				continue
			}
			if folds && e.Folded && verboseDegraded(deg) {
				unit := "caveats"
				if len(part.items) == 1 {
					unit = "caveat"
				}
				addWrapped(fmt.Sprintf("%s: %d %s (%s details)%s", part.label, len(part.items), unit, th.Glyphs().Collapsed, suffix),
					th.Status(StatusDegraded))
				continue
			}
			label, items := part.label, part.items
			if len(items) == 1 {
				items = []string{items[0] + suffix}
			} else {
				label += suffix
			}
			ql, qm := qualListWithMeta(label, items, th, body, th.Status(StatusDegraded))
			out = append(out, ql...)
			meta = append(meta, qm...)
		}
	}
	weak := ev.Weakened
	if ev.Kind == ui.KindSessionStart {
		// The banner states the posture in a sentence of its own, so the
		// posture's own entry is not said a second time beneath it.
		weak = beyondPosture(ev.Posture, weak)
	}
	if len(weak) > 0 {
		ql, qm := qualListWithMeta("safety settings off default", weak, th, body, th.Status(StatusWarn))
		out = append(out, ql...)
		meta = append(meta, qm...)
	}
	return out, meta
}

func qualListWithMeta(label string, items []string, th Theme, body int, s render.Style) ([]render.Line, []rowMeta) {
	if len(items) == 1 {
		return wrapTextMeta(label+": "+ui.OneLine(items[0]), body, s)
	}
	out, meta := wrapTextMeta(label+":", body, s)
	bullet := "  " + th.Glyphs().Bullet + " "
	hangW := render.StringWidth(bullet)
	hang := strings.Repeat(" ", hangW)
	inner := max(body-len(hang), 8)
	for _, item := range items {
		lines, rm := wrapTextMeta(ui.OneLine(item), inner, s)
		for i, l := range lines {
			lead := hang
			if i == 0 {
				lead = bullet
			} else {
				rm[i].chromeCols += hangW
			}
			out = append(out, render.Styled(lead, s).Concat(l))
			meta = append(meta, rm[i])
		}
	}
	return out, meta
}

// postureKey is the prefix a weakened entry for the posture flag carries.
var postureKey = flags.HarnessPosture + "="

// beyondPosture drops the weakened entry for the posture in force when that
// posture is relaxed, because then whatever draws the posture has already said
// it. It matches on the value as well as the key: an entry for any other
// posture is a record that a turn ran under that one — yolo before the
// operator moved to dev, or dev before strict — and nothing else says so.
func beyondPosture(posture string, weak []string) []string {
	if !flags.DescribePosture(posture).Relaxed {
		return weak
	}
	current := postureKey + posture
	out := make([]string, 0, len(weak))
	for _, w := range weak {
		if w == current || strings.HasPrefix(w, current+" ") {
			continue
		}
		out = append(out, w)
	}
	return out
}

// summarized reports whether the entry is drawn as its one-line summary. A
// folded tool result is not: it has a row of its own that names the call and
// what came back, and one that failed keeps the head of what it printed.
func (e *Entry) summarized() bool {
	switch e.Event.Kind {
	case ui.KindSessionStart, ui.KindToolStart, ui.KindToolResult, ui.KindNotice, ui.KindReport, ui.KindPolicy:
		// A notice, report, or foldable tool call folds its detail alone; see build.
		return false
	}
	return e.Folded
}

// routine reports whether the entry is a row of the work log with nothing to
// flag: a call, a thought, or a result that passed with no qualification.
func (e *Entry) routine() bool {
	switch e.Event.Kind {
	case ui.KindReasoning:
		return true
	case ui.KindToolStart:
		// One with no result yet keeps the tool mark. It is running, or it
		// never came back, and under the routine mark it differed from the
		// passes around it by the tense of its verb alone.
		return e.result != nil
	case ui.KindToolResult:
		return e.Status() == StatusPass
	}
	return false
}

// clock is the event's time of day, or empty when it carries none.
func (e *Entry) clock() string {
	if e.Event.At.IsZero() {
		return ""
	}
	return e.Event.At.Local().Format("15:04")
}

// stamped puts a time at the right edge of a row when there is room for both,
// and leaves the row alone when there is not: the time is the part to lose.
func stamped(l render.Line, stamp string, width int, fill, quiet render.Style) render.Line {
	w := render.StringWidth(stamp)
	if stamp == "" || width < 30 || l.Width()+2+w > width {
		return l.Truncate(width)
	}
	return l.Pad(width-w, fill).Append(stamp, quiet)
}

// resultHead names the call a result answers: nothing when the result sits
// directly under its call (only same-agent decisions between them), otherwise
// the paired call itself (adjacent or separated by other agents' entries), or
// the tool the result says it is from.
func (e *Entry) resultHead(th Theme) render.Line {
	state := callDone
	if e.Event.IsError {
		state = callFailed
	}
	switch {
	case e.under:
		return nil
	case e.call != nil:
		return callLine(e.call.Event, th, state)
	case e.Event.Tool != "":
		return callLine(ui.Event{Tool: e.Event.Tool}, th, state)
	}
	return nil
}

// outcomeRow is a result on one row: the call, and what came back.
//
// One line of output is shown whole beside the call when the row has room for
// it. Anything longer is counted, never sampled into the row as if it were all
// of it: a result that names no call shows its first line with the count of the
// lines after it, and one that names its call shows the count alone.
func (e *Entry) outcomeRow(head render.Line, text string, th Theme, body int, plain render.Style) render.Line {
	g := th.Glyphs()
	text = strings.TrimSpace(text)
	lines := 0
	if text != "" {
		lines = strings.Count(text, "\n") + 1
	}
	first := text
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		first = text[:i]
	}
	// Measured only when it could fit: a first line of megabytes is not walked
	// to learn that it does not.
	fits := func(room int) bool {
		return room > 0 && len(first) <= room*4 && render.StringWidth(expandTabs(first)) <= room
	}
	counted := func(n int) string {
		if n == 1 {
			return "1 line"
		}
		return groupDigits(n) + " lines"
	}
	sep := "  " + g.Dot + " "
	foldCue := ""
	if e.Folded && e.Foldable && lines > 1 && (isSlashCommand(e) || len(head) == 0) {
		foldCue = g.Collapsed + " "
	}

	if len(head) == 0 {
		switch {
		case lines == 0:
			return render.Styled("(no output)", th.Subtle())
		case lines == 1 && fits(body):
			return render.Styled(expandTabs(first), plain)
		case lines == 1:
			return render.Styled(counted(1), th.Subtle())
		}
		more := sep + foldCue + "+" + counted(lines-1)
		room := body - render.StringWidth(more)
		if !fits(room) {
			return render.Styled(foldCue+counted(lines), th.Subtle())
		}
		return render.Styled(expandTabs(first), plain).Append(more, th.Subtle())
	}

	if !e.under && e.call != nil && confirms(e.call.Event, text) {
		// "Edited a.go" followed by the tool saying it patched a.go is the
		// same thing twice. The line is still there when the row is opened.
		return head.Truncate(body)
	}
	note, noteStyle := foldCue+counted(lines), th.Subtle()
	switch {
	case lines == 0:
		note = "no output"
	case lines == 1 && fits(body-head.Width()-render.StringWidth(sep)):
		note, noteStyle = expandTabs(first), plain
	}
	// The call gives way to the count, not the other way round: a long command
	// is cut, and how much it printed is still said.
	room := body - render.StringWidth(sep) - render.StringWidth(note)
	if room < 8 {
		return head.Truncate(body)
	}
	return head.Truncate(room).Append(sep, th.Subtle()).Append(note, noteStyle)
}

// trailed puts a short note after the last of some rows, on the same row when
// there is room and on one of its own when there is not.
func trailedWithMeta(rows []render.Line, meta []rowMeta, note string, th Theme, body int) ([]render.Line, []rowMeta) {
	if note == "" {
		return rows, meta
	}
	lead := "  " + th.Glyphs().Dot + " "
	if n := len(rows); n > 0 && rows[n-1].Width()+render.StringWidth(lead+note) <= body {
		rows[n-1] = rows[n-1].Append(lead+note, th.Subtle())
		return rows, meta
	}
	nl, nm := wrapTextMeta(note, body, th.Subtle())
	return append(rows, nl...), append(meta, nm...)
}

// How much of an entry is drawn before it is asked for.
const (
	// previewErrLines is the head of a folded tool result that failed, which is
	// the result a reader came for. One that worked folds to a single row.
	previewErrLines = 8
	// thoughtTail is the rows of a thought shown while it arrives.
	thoughtTail = 6
	// tailSpan bounds the text a live thought lays out each frame. A thought has
	// no row cache, so without a bound every delta wrapped it from its first
	// byte; see tailRows.
	tailSpan = 8 << 10
)

// preview is a folded tool result that failed: its first lines, and a row saying
// how much follows, or "" when nothing does.
//
// Only the head is laid out. The text handed to the wrapper is bounded by what
// the preview can show, so a result that is one line of several megabytes costs
// a few rows' worth of work rather than all of it.
func (e *Entry) previewWithMeta(th Theme, body int, plain render.Style) (rows []render.Line, meta []rowMeta, hidden string) {
	limit := previewErrLines
	head, more, clipped := previewHead(e.text(), limit, body)
	rows, meta = renderPreWithMeta(head, th, body, plain)
	if len(rows) > limit {
		rows, meta, clipped = rows[:limit], meta[:limit], true
	}
	switch {
	case more == 1:
		hidden = "… +1 line"
	case more > 1:
		hidden = "… +" + groupDigits(more) + " lines"
	case clipped:
		hidden = "… continues"
	}
	return rows, meta, hidden
}

// previewHead is the text a preview of limit rows, body columns wide, lays out:
// the first limit lines, cut short when they are longer than the rows could
// show. more is how many lines follow the head, and clipped whether the head
// itself was cut.
func previewHead(text string, limit, body int) (head string, more int, clipped bool) {
	text = strings.TrimRight(text, "\n")
	head = text
	for i, n := 0, 0; i < len(text); i++ {
		j := strings.IndexByte(text[i:], '\n')
		if j < 0 {
			break
		}
		i += j
		if n++; n == limit {
			head, more = text[:i], strings.Count(text[i+1:], "\n")+1
			break
		}
	}
	// A column holds at least one byte of any text that has width, so limit rows
	// are never more than limit*body bytes; four times that is room for runes
	// that are several bytes to the column.
	if budget := limit * body * 4; len(head) > budget {
		cut := budget
		for cut > 0 && !utf8.RuneStart(head[cut]) {
			cut--
		}
		head, clipped = head[:cut], true
	}
	return head, more, clipped
}

// tailSlice returns the bounded suffix of a live thought covering at most the
// last n raw lines and at most tailSpan bytes, and where in text it starts.
//
// The slice starts at a line break, never partway into a line, so the rows
// above the newest do not shift as text is added. A thought that is one long
// paragraph has no break to start at; it starts at a fixed multiple of half the
// span, which moves once per that much text instead of with every delta.
func tailSlice(text string, n int) (slice string, start int) {
	text = strings.TrimRight(text, " \t\n")
	for i, seen := len(text), 0; i > 0; {
		j := strings.LastIndexByte(text[:i], '\n')
		if j < 0 {
			break
		}
		if seen++; seen == n {
			start = j + 1
			break
		}
		i = j
	}
	if len(text)-start > tailSpan {
		start = (len(text) - tailSpan/2) / (tailSpan / 2) * (tailSpan / 2)
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
	}
	return text[start:], start
}

// tailRows is the last n rows of a thought still arriving, wrapped as plain text.
func tailRows(text string, width int, s render.Style, n int) []render.Line {
	slice, _ := tailSlice(text, n)
	rows := render.WrapText(slice, width, s)
	if len(rows) > n {
		rows = rows[len(rows)-n:]
	}
	return rows
}

// tailReasoningRows is the last n rows of a live thought rendered through the
// muted-italic Markdown pipeline within the bounded tailSlice window, which is
// read as code where it starts inside a block opened above it.
func (e *Entry) tailReasoningRows(th Theme, width int, s render.Style, n int) ([]render.Line, []rowMeta) {
	slice, start := tailSlice(e.text(), n)
	if slice == "" {
		return nil, nil
	}
	st := e.fences.at(e.text(), start)
	st.thought, st.plain = true, s
	rows, meta, _ := st.blocksWithMeta([]render.Line{}, []rowMeta{}, slice, th, width, false)
	if len(rows) > n {
		rows = rows[len(rows)-n:]
		meta = meta[len(meta)-n:]
	}
	return rows, meta
}

// finishRow puts row i of an entry's body into its final form.
func (e *Entry) finishRow(th Theme, g Glyphs, body, i int, l render.Line) render.Line {
	// Continuation rows are indented to line up under the marker.
	if i > 0 {
		return render.Styled(gutterPad, th.Base()).Concat(l)
	}
	// The same attribution the folded summary carries. Expanding a child's
	// entry is how a reader looks at what the child did, so the expanded form
	// is the last place it can be dropped. The summary names the child itself.
	if e.Event.Agent != "" && !e.summarized() {
		l = render.Styled("["+e.Event.Agent+"] ", th.Subtle()).Concat(l).Truncate(body)
	}
	// The gutter marker goes on the first row.
	return e.gutterLine(th, l, g)
}

// streamRows renders an assistant reply as renderMarkdown would, reusing the
// completed blocks. A table can change width until its last row arrives,
// so keep its source open alongside the current line. Plain paragraphs
// still reuse their wrapped prefix via openRows.
//
// The returned rows are final up to ready, unfinished after it.
func (e *Entry) streamRows(th Theme, body int, g Glyphs) (out []render.Line, ready int) {
	out, _, ready = e.streamRowsWithMeta(th, body, g)
	return out, ready
}

func (e *Entry) streamRowsWithMeta(th Theme, body int, g Glyphs) (out []render.Line, meta []rowMeta, ready int) {
	text := e.text()
	if text == "" {
		return []render.Line{}, []rowMeta{}, 0
	}
	sl := e.streamSlot(th.Name, body)
	// The rows describe src; text that does not still begin with it is not
	// the text they were made from. An unchanged prefix of a builder's buffer
	// is the same memory, which the comparison notices before reading a byte.
	if !strings.HasPrefix(text, sl.src) {
		*sl = streamSlot{body: body, theme: th.Name, used: true}
	}
	if done := strings.LastIndexByte(text, '\n') + 1; done > len(sl.src) {
		rows, rm, consumed := sl.md.blocksWithMeta([]render.Line{}, []rowMeta{}, text[len(sl.src):done-1], th, body, true)
		for i, l := range rows {
			sl.rows = append(sl.rows, e.finishRow(th, g, body, len(sl.rows), l))
			m := rm[i]
			m.chromeCols += gutter
			sl.meta = append(sl.meta, m)
		}
		sl.src = text[:len(sl.src)+consumed]
		sl.open = openLine{}
	}
	open := text[len(sl.src):]
	if body >= openMinWidth && !strings.Contains(open, "\n") && !strings.Contains(open, "<br") &&
		(th.WorkspaceRoot == "" || !namesImage(open)) && sl.md.settled(strings.TrimLeft(open, " \t")) {
		if out, meta, ready, ok := e.openRowsWithMeta(sl, th, body, g, open); ok {
			return out, meta, ready
		}
	}
	sl.open = openLine{}
	// A copy, because build appends to what it returns and the entry's cache
	// keeps it; sl.rows grows in place on the next delta.
	out = make([]render.Line, len(sl.rows), len(sl.rows)+4)
	copy(out, sl.rows)
	meta = make([]rowMeta, len(sl.meta), len(sl.meta)+4)
	copy(meta, sl.meta)
	md := sl.md
	out, meta, _ = md.blocksWithMeta(out, meta, open, th, body, false)
	return out, meta, len(sl.rows)
}

// namesImage reports whether raw may name an image, whose preview goes under
// the rows of its line.
func namesImage(raw string) bool {
	_, rest, ok := strings.Cut(raw, "![")
	return ok && strings.Contains(rest, "](")
}

func (e *Entry) openRowsWithMeta(sl *streamSlot, th Theme, body int, g Glyphs, open string) (out []render.Line, meta []rowMeta, ready int, ok bool) {
	code := sl.md.indentedCode(open)
	pad, open := hang(open, body)
	oc := &sl.open
	if oc.base != len(sl.rows) || !strings.HasPrefix(open, oc.prefix) {
		*oc = openLine{base: len(sl.rows)}
	}
	tail := open[len(oc.prefix):]
	// The cache models a break as the blanks ' ' and '\t' and nothing else.
	// Wrap treats any word of unicode.IsSpace runes as a break too — a no-break
	// space, an ideographic one, U+2028, a carriage return — but trims and
	// splits only on the two, so a row can end or be empty in ways the kept
	// rows do not model. The kept prefix has none, as each tail is checked
	// before it is kept; a line that has one is laid out whole.
	if strings.IndexFunc(tail, otherSpace) >= 0 {
		return nil, nil, 0, false
	}
	// Code is drawn as written, but for its tabs.
	if code && strings.Contains(tail, "\t") {
		return nil, nil, 0, false
	}
	scan := func(text string, track bool) (render.Line, []rawSpan, int) {
		if code {
			return render.Styled(text, th.Base()), nil, len(text)
		}
		return scanInlineAfter(oc.prefix, text, th, th.Base(), track)
	}
	parsed, spans, unresolved := scan(tail, true)
	// A line that spells a credential is scrubbed and laid out whole, as rows
	// kept from it may hold the start of one.
	if th.spells(oc.drawn + parsed.Text()) {
		return nil, nil, 0, false
	}
	rows, rm := wrapLineMeta(parsed, body-pad)
	// A wrap that returns no rows has nothing to vouch for. A tail narrower
	// than the pane is not trimmed, so its trailing blanks stay; after kept
	// rows it can only be that if they end where they should not.
	if len(rows) == 0 || len(oc.prefix) > 0 && len(rows) < openKeep {
		return nil, nil, 0, false
	}
	if len(oc.prefix) > 0 {
		rm[0] = oc.next
	}
	wrapped, wm := rows, rm
	rows, rm = setIn([]render.Line{}, []rowMeta{}, wrapped, rm, pad, th)
	if rows == nil || len(rm) == 0 {
		return nil, nil, 0, false
	}
	if len(oc.prefix) == 0 {
		rm[0].chromeCols = 0 // the first row's blanks were written
	}
	// Rows are kept only while the text ends on a whole rune. The tail of a
	// multi-byte rune cut between deltas is counted as invalid bytes, a column
	// each, and the rune may complete to a width of zero — a tag character, a
	// variation selector — which no row-count margin covers: the rows laid out
	// around it would be rows a whole render does not have.
	if maxCommit := len(rows) - openKeep; maxCommit > 1 && !endsInPartialRune(tail) {
		commitRows, cutRawPos, matched := findOpenCommit(tail, parsed, spans, wrapped, maxCommit, unresolved)
		if !matched {
			return nil, nil, 0, false
		}
		if commitRows > 1 {
			for i, r := range rows[:commitRows] {
				oc.rows = append(oc.rows, e.finishRow(th, g, body, oc.base+len(oc.rows), r))
				m := rm[i]
				m.chromeCols += gutter
				oc.meta = append(oc.meta, m)
			}
			oc.next = wm[commitRows]
			if th.secrets != nil {
				kept, _, _ := scan(tail[:cutRawPos], false)
				oc.drawn = strings.Clone(th.lastDrawn(oc.drawn + kept.Text()))
			}
			oc.prefix = open[:len(oc.prefix)+cutRawPos]
			rows = rows[commitRows:]
			rm = rm[commitRows:]
		}
	}
	out = make([]render.Line, 0, len(sl.rows)+len(oc.rows)+len(rows)+4)
	out = append(out, sl.rows...)
	out = append(out, oc.rows...)
	meta = make([]rowMeta, 0, len(sl.meta)+len(oc.meta)+len(rm)+4)
	meta = append(meta, sl.meta...)
	meta = append(meta, oc.meta...)
	ready = len(out)
	return append(out, rows...), append(meta, rm...), ready, true
}

// findOpenCommit maps wrapped rows back to raw source byte offsets in tail and
// returns the largest number of leading rows (up to maxCommit) that can be
// safely committed, together with the raw byte offset where the remaining tail
// begins. ok is false if any examined row does not match the expected wrap
// layout (signalling openRows to fall back to a full render).
//
// A commit boundary r (committing rows[:r], leaving rows[r] as the start of
// the new tail) is valid only when:
//  1. rows[r] begins at a clean raw byte offset (not inside a styled span, nor
//     inside a flag, whose rest would wrap as another word), and
//  2. all of rows[r] lies at or before unresolved (endRaw(r) <= unresolved),
//     so at least one full resolved row buffers rows[:r] from any future
//     delimiter closure that could shrink display width and pull text upward.
func findOpenCommit(tail string, parsed render.Line, spans []rawSpan, rows []render.Line, maxCommit, unresolved int) (commitRows, cutRawPos int, ok bool) {
	if spans == nil {
		// Fast path: no styled spans matched, so parsed is a single literal
		// span covering tail[0:len(tail)] 1-to-1.
		pos := 0
		for i := 0; i <= maxCommit; i++ {
			t := rows[i].Text()
			if t == "" || !strings.HasPrefix(tail[pos:], t) {
				return 0, 0, false
			}
			rowStart := pos
			rowEnd := pos + len(t)
			if i > 0 && rowEnd < unresolved && cleanCut(tail, rowStart) && !render.CutsFlag(tail, rowStart) {
				commitRows = i
				cutRawPos = rowStart
			}
			if rowEnd > unresolved {
				break
			}
			pos = rowEnd
			if i < maxCommit {
				for pos < len(tail) && (tail[pos] == ' ' || tail[pos] == '\t') {
					pos++
				}
			}
		}
		return commitRows, cutRawPos, true
	}

	matchRow := func(si, bi int, row render.Line) (nextSI, nextBI, endRaw int, matched bool) {
		if len(row) == 0 {
			return 0, 0, 0, false
		}
		anyText := false
		for _, rs := range row {
			if rs.Text == "" {
				continue
			}
			anyText = true
			if si >= len(parsed) {
				return 0, 0, 0, false
			}
			ps := parsed[si]
			if ps.Style != rs.Style || ps.Link != rs.Link || !strings.HasPrefix(ps.Text[bi:], rs.Text) {
				return 0, 0, 0, false
			}
			bi += len(rs.Text)
			if spans[si].styled {
				endRaw = spans[si].rawEnd
			} else {
				endRaw = spans[si].rawStart + bi
			}
			if bi == len(ps.Text) {
				si++
				bi = 0
			}
		}
		if !anyText {
			return 0, 0, 0, false
		}
		return si, bi, endRaw, true
	}

	advanceToNextRow := func(si, bi int, nextRow render.Line) (nextSI, nextBI int, matched bool) {
		if len(nextRow) == 0 || nextRow[0].Text == "" {
			return 0, 0, false
		}
		first := nextRow[0].Text[0]
		if first != ' ' && first != '\t' {
			for si < len(parsed) {
				s := parsed[si].Text
				for bi < len(s) && (s[bi] == ' ' || s[bi] == '\t') {
					bi++
				}
				if bi < len(s) {
					return si, bi, true
				}
				si++
				bi = 0
			}
			return 0, 0, false
		}
		// Rare case: nextRow itself starts with leading space from a separate
		// span (e.g. around an empty code span). Skip one dropped space run at
		// a time until nextRow matches verbatim.
		for si < len(parsed) {
			if _, _, _, m := matchRow(si, bi, nextRow); m {
				return si, bi, true
			}
			s := parsed[si].Text
			if s[bi] != ' ' && s[bi] != '\t' {
				return 0, 0, false
			}
			for bi < len(s) && (s[bi] == ' ' || s[bi] == '\t') {
				bi++
			}
			if bi == len(s) {
				si++
				bi = 0
			}
		}
		return 0, 0, false
	}

	si, bi := 0, 0
	for i := 0; i <= maxCommit; i++ {
		clean := false
		cutPos := 0
		if si < len(parsed) && !spans[si].inner && (bi == 0 || !spans[si].styled) {
			cutPos = spans[si].rawStart + bi
			clean = cleanCut(tail, cutPos) && !render.CutsFlag(parsed[si].Text, bi)
		}
		nextSI, nextBI, endRaw, matched := matchRow(si, bi, rows[i])
		if !matched {
			return 0, 0, false
		}
		if i > 0 && clean && endRaw < unresolved {
			commitRows = i
			cutRawPos = cutPos
		}
		if endRaw > unresolved {
			break
		}
		if i < maxCommit {
			si, bi, matched = advanceToNextRow(nextSI, nextBI, rows[i+1])
			if !matched {
				return 0, 0, false
			}
		}
	}
	return commitRows, cutRawPos, true
}

// otherSpace is a rune Wrap's strings.TrimSpace calls blank that is not one of
// the two blanks it splits and trims on.
func otherSpace(r rune) bool { return r != ' ' && r != '\t' && unicode.IsSpace(r) }

// endsInPartialRune reports whether s ends partway through a multi-byte rune,
// one whose remaining bytes may still arrive.
func endsInPartialRune(s string) bool {
	for i := 1; i <= utf8.UTFMax-1 && i <= len(s); i++ {
		if c := s[len(s)-i]; utf8.RuneStart(c) {
			return c >= utf8.RuneSelf && !utf8.FullRuneInString(s[len(s)-i:])
		}
	}
	return false
}

// streamSlot finds the stream slot for a body width and theme, replacing the
// one not used last when neither matches.
func (e *Entry) streamSlot(theme string, body int) *streamSlot {
	for i := range e.stream {
		if sl := &e.stream[i]; sl.used && sl.body == body && sl.theme == theme {
			e.streamLast = i
			return sl
		}
	}
	i := 1 - e.streamLast
	e.stream[i] = streamSlot{body: body, theme: theme, used: true}
	e.streamLast = i
	return &e.stream[i]
}

// The share of a tool result, or of a model's reasoning, the transcript
// renders.
//
// A read_file of a large file or a chatty exec hands back megabytes, and every
// byte of it used to be split, highlighted and wrapped — tens of thousands of
// rows, rebuilt again on each resize, fold and theme switch, for a result
// nobody scrolls through in a terminal pane. The cut is applied to what is
// drawn and nothing else: the entry keeps the whole text, so search still
// finds a match past the cut, and a copy is taken from the result rather than
// from the rows that happened to be drawn.
const (
	renderedMaxLines = 2000
	renderedMaxBytes = 64 << 10
)

// capRendered splits a tool result or reasoning into the part rendered and the
// part not. rest is empty when the whole text fits, and shown is then the text
// itself, so text under the cap renders exactly as it always did.
//
// The cut falls at a line break where there is one inside the budget, so the
// last row drawn is a whole line rather than half of one; only a single line
// longer than the entire budget is cut mid-line, and then on a rune boundary,
// never through a multi-byte character.
func capRendered(text string) (shown, rest string) {
	limit := len(text)
	if limit > renderedMaxBytes {
		limit = renderedMaxBytes
	}
	cut := -1
	for i, n := 0, 0; i < limit; i++ {
		j := strings.IndexByte(text[i:limit], '\n')
		if j < 0 {
			break
		}
		i += j
		if n++; n == renderedMaxLines {
			cut = i
			break
		}
	}
	if cut < 0 {
		if len(text) <= renderedMaxBytes {
			return text, ""
		}
		cut = strings.LastIndexByte(text[:limit], '\n')
	}
	if cut >= 0 {
		// A break that is the result's last byte leaves nothing behind it, and
		// a marker announcing one empty line would be noise.
		if cut == len(text)-1 {
			return text, ""
		}
		return text[:cut], text[cut+1:]
	}
	cut = limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut], text[cut:]
}

// liveWindowStart is where the drawn part of a live thought over the cap
// begins. The newest text is what a live view is for, so its head is what goes.
//
// start is the last answer, and stands until the text after it is over the cap
// too. It then moves to leave about half a cap, so that the rows kept for the
// text are thrown away once in that much text and not with every line.
func liveWindowStart(text string, start int) int {
	if start > len(text) || start < len(text) && !utf8.RuneStart(text[start]) {
		start = 0
	}
	if _, rest := capRendered(text[start:]); rest == "" {
		return start
	}
	cut := max(start, len(text)-renderedMaxBytes/2)
	at, n := len(text), 0
	for ; n < renderedMaxLines/2; n++ {
		j := strings.LastIndexByte(text[cut:at], '\n')
		if j < 0 {
			break
		}
		at = cut + j
	}
	// A break far down the text would leave little of it to draw; a line that
	// long is cut inside instead.
	if n == renderedMaxLines/2 || len(text)-at > renderedMaxBytes/4 {
		return at + 1
	}
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	return cut
}

// earlierMarker is omittedMarker for the head of a live thought.
func earlierMarker(head string) string {
	return strings.Replace(omittedMarker(head), " more line", " earlier line", 1)
}

// omittedMarker is the row that stands where the rest of a capped result
// would have been. It says how much is missing, because a cut that does not
// announce itself reads as the tool having said less than it did.
//
// It does not point at y. That copies the selected entry, but through OSC 52,
// which is bounded well below what a result this size can hold, and a result
// holding one fenced block has only that block copied — so "copy for the
// rest" would be a promise the key does not keep.
func omittedMarker(rest string) string {
	lines := strings.Count(rest, "\n")
	if !strings.HasSuffix(rest, "\n") {
		lines++
	}
	unit := " more lines"
	if lines == 1 {
		unit = " more line"
	}
	return "… " + groupDigits(lines) + unit + " (" + sizeLabel(len(rest)) + ") not rendered"
}

// groupDigits writes a count with thousands separators, so 12345 lines reads
// at a glance.
func groupDigits(n int) string {
	s := itoa(n)
	if n < 0 || len(s) <= 3 {
		return s
	}
	var b strings.Builder
	head := len(s) % 3
	if head == 0 {
		head = 3
	}
	b.WriteString(s[:head])
	for i := head; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// sizeLabel renders a byte count in the unit a person would use for it.
func sizeLabel(n int) string {
	switch {
	case n < 1<<10:
		return itoa(n) + " B"
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// gutterLine prefixes a line with its status marker.
func (e *Entry) gutterLine(th Theme, l render.Line, g Glyphs) render.Line {
	marker := e.marker(g)
	st, fill := th.Status(e.Status()), th.Base()
	switch e.Event.Kind {
	case ui.KindTurnStart:
		// The prompt mark, in the brand colour.
		st = render.Style{Fg: th.Accent, Bg: th.Bg, Attrs: render.Bold}
	case ui.KindReasoning:
		st = th.Subtle()
	}
	if th.Unicode && e.routine() {
		// One quiet mark for a row with nothing to flag: a call that has
		// returned, a result that passed, a thought. A column of ticks, gears and stars made every row
		// look like it had something to say, and the rows that do — a failure, a
		// grant, a caution — were six shapes among six. Without Unicode the
		// marks are words ("ok", ">>") and stay as they are: there a running
		// call and a finished one would otherwise differ by tense alone.
		marker, st = g.Bullet, th.Subtle()
	}
	pad := gutter - render.StringWidth(marker)
	if pad < 1 {
		pad = 1
	}
	return render.Styled(marker, st).
		Append(strings.Repeat(" ", pad), fill).
		Concat(l)
}

// toolDetail renders a tool call's arguments as a compact one-liner.
//
// Arguments are model-authored, so they are formatted from parsed JSON rather
// than echoed. Echoing the raw string would put whatever the model wrote —
// including newlines and escape sequences — straight into the frame.
func toolDetail(ev ui.Event) string {
	if ev.Detail != "" {
		return ev.Detail
	}
	if len(ev.Arguments) == 0 {
		return ""
	}
	var fields map[string]any
	if err := json.Unmarshal(ev.Arguments, &fields); err != nil {
		return ""
	}
	// A stable order: map iteration is random, and a tool banner that reorders
	// its own arguments between frames reads as the call changing.
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// The argument a call is about — the command it runs, the path it reads —
	// leads, and stands without its key: "jira_search  paste" says what
	// "exec  command=go test ./..." says. The first of these the call carries
	// is the one; the order is fixed, so it does not vary between frames.
	var parts []string
	subject := ""
	for _, k := range subjectKeys {
		if s, ok := fields[k].(string); ok && strings.TrimSpace(s) != "" {
			subject = k
			parts = append(parts, render.TruncateWidth(oneLine(s), 96, "…"))
			break
		}
	}
	for _, k := range keys {
		if k == subject {
			continue
		}
		v := fields[k]
		var s string
		switch t := v.(type) {
		case string:
			s = t
		case float64:
			s = fmt.Sprintf("%g", t)
		case bool:
			s = fmt.Sprintf("%t", t)
		default:
			continue
		}
		parts = append(parts, k+"="+render.TruncateWidth(oneLine(s), 48, "…"))
		if len(parts) == 3 {
			break
		}
	}
	return strings.Join(parts, "  ")
}

// subjectKeys are the argument names that say what a tool call is about, in
// the order they are looked for.
var subjectKeys = []string{"command", "cmd", "path", "file_path", "file", "pattern", "query", "url"}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", "⏎")
	return strings.ReplaceAll(s, "\t", " ")
}

// Timestamp renders the event's clock time for the metadata column.
func (e *Entry) Timestamp() string {
	if e.Event.At.IsZero() {
		return ""
	}
	return e.Event.At.Local().Format("15:04:05")
}

// Age is how long ago the entry arrived.
func (e *Entry) Age(now time.Time) time.Duration {
	if e.Event.At.IsZero() {
		return 0
	}
	return now.Sub(e.Event.At)
}

func renderMarkdown(text string, th Theme, width int, isToolResult bool) []render.Line {
	lines, _ := renderMarkdownWithMeta(text, th, width, isToolResult)
	return lines
}

func renderMarkdownWithMeta(text string, th Theme, width int, isToolResult bool) ([]render.Line, []rowMeta) {
	if text == "" {
		return []render.Line{}, []rowMeta{}
	}
	if isToolResult {
		return renderPreWithMeta(text, th, width, th.Base())
	}
	var st mdState
	out, meta, _ := st.blocksWithMeta([]render.Line{}, []rowMeta{}, text, th, width, false)
	return out, meta
}

// renderReasoningMarkdown lays out model thinking through mdState using a
// muted italic base style so headings, emphasis, inline code, and lists format
// cleanly without raw Markdown syntax markers.
func renderReasoningMarkdown(text string, th Theme, width int, style render.Style) []render.Line {
	out, _ := renderReasoningMarkdownWithMeta(text, th, width, style)
	return out
}

func renderReasoningMarkdownWithMeta(text string, th Theme, width int, style render.Style) ([]render.Line, []rowMeta) {
	if text == "" {
		return []render.Line{}, []rowMeta{}
	}
	st := mdState{thought: true, plain: style}
	out, meta, _ := st.blocksWithMeta([]render.Line{}, []rowMeta{}, text, th, width, false)
	return out, meta
}

// renderPre lays out text a tool printed: every line as it was written, in the
// plain style, with a diff coloured once it has shown itself to be one. Nothing
// in it is read as markdown. A "#" opening a shell comment is not a heading and
// a "*" opening a line of a listing is not a bullet, and drawing them as such
// rewrote what the tool said.
func renderPre(text string, th Theme, width int, plain render.Style) []render.Line {
	lines, _ := renderPreWithMeta(text, th, width, plain)
	return lines
}

func renderPreWithMeta(text string, th Theme, width int, plain render.Style) ([]render.Line, []rowMeta) {
	if text == "" {
		return []render.Line{}, []rowMeta{}
	}
	out := []render.Line{}
	meta := []rowMeta{}
	st := mdState{pre: true, plain: plain}
	for _, raw := range strings.Split(text, "\n") {
		out, meta = st.lineWithMeta(out, meta, raw, th, width)
	}
	return out, meta
}

// expandTabs writes a line's tabs as the blanks to the next four-column stop.
// The buffer drops a tab as it drops every control character, so a line drawn
// with its tabs lost its indentation: every Go file a tool read arrived
// flush left.
func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	col := 0
	for rest := s; rest != ""; {
		var cluster string
		cluster, rest = render.NextGrapheme(rest)
		if cluster == "\t" {
			n := 4 - col%4
			b.WriteString("    "[:n])
			col += n
			continue
		}
		b.WriteString(cluster)
		col += render.StringWidth(cluster)
	}
	return b.String()
}

// mdState carries fence state across completed blocks, and what an indented
// line needs of the lines ahead of it. The block scanner keeps a possible table
// header pending until it can see the divider.
//
// The two fields after those are set only for text a tool printed (renderPre),
// which no stream cache is kept for: pre turns markdown off, and diff records
// that a hunk header has gone by, which is carried exactly because it is the
// one thing here a later line's kind depends on.
type mdState struct {
	inCode bool
	lang   string
	// The fence that opened the block: its character and length, which its
	// close must match, the bytes it was indented by, and how many fences of a
	// Markdown example are open inside it.
	mark   byte
	run    int
	indent int
	nest   int
	// strip is how many blanks of indentation a line of the block loses, and
	// beside that the fence opened beside a list marker and no code has come
	// yet, which decides strip.
	strip  int
	beside bool

	// inList is whether a list item is open. blank and code are whether the
	// line before was blank, or was drawn as indented code. See note.
	inList, blank, code bool

	// lex carries value-type tokenizer state across lines inside a code fence.
	lex lexState

	// quote is the state inside a block quote while a fence is open there. It
	// is replaced and never written through, as copies of a state share it.
	quote *mdState
	// quoteDepth is how many ">" the lines of that block carry, and quiet draws
	// text as a quote's. thought renders Markdown in muted italic style for
	// KindReasoning using plain as the base text style.
	quoteDepth int
	quiet      bool
	thought    bool

	pre   bool
	diff  bool
	plain render.Style
}

// mdKind is what a raw line is, decided by mdState.kind.
type mdKind uint8

const (
	mdParagraph mdKind = iota
	mdFence
	mdCode
	mdDiffHeader
	mdHunk
	mdAdded
	mdRemoved
	mdHeading1
	mdHeading2
	mdHeading3
	mdHeading4
	mdBullet
	mdOrdered
	mdQuote
	mdRule
	mdTable
	mdHTML
)

// mdPrefixSpan is how much of a line kind reads: the longest literal it tests
// for is "diff --git ". Once a line's trimmed text is this long, no further
// byte can change what kind says about it, which is what lets a long open line
// be treated as a paragraph for good (see settled).
const mdPrefixSpan = len("diff --git ")

// kind classifies one raw line. It is the single place the constructs are told
// apart, and the order of the cases is the precedence: a fence line is a fence
// whether or not a fence is open, and nothing inside one is anything else.
//
// A diff is recognised in two places only: a fence that says it is one, and
// text a tool printed once a hunk header has appeared in it. It used to be
// recognised anywhere, ahead of the list test, so every "- item" a reply wrote
// was drawn as a removed line — red, on the code surface, with its inline
// markup left as backticks and asterisks.
func (st *mdState) kind(raw string) mdKind {
	if st.pre {
		switch {
		case strings.HasPrefix(raw, "diff --git "), strings.HasPrefix(raw, "@@ -"), strings.HasPrefix(raw, "@@@ -"):
			return diffKind(raw)
		case st.diff:
			return diffKind(raw)
		}
		return mdParagraph
	}
	trimmed := strings.TrimSpace(raw)
	switch {
	case st.fence(trimmed) == fenceOpen || st.fence(trimmed) == fenceClose:
		return mdFence
	case st.inCode:
		if st.lang == "diff" || st.lang == "patch" {
			if k := diffKind(st.dedent(raw)); k != mdParagraph {
				return k
			}
		}
		return mdCode
	case strings.HasPrefix(raw, "# "):
		return mdHeading1
	case strings.HasPrefix(raw, "## "):
		return mdHeading2
	case strings.HasPrefix(raw, "### "):
		return mdHeading3
	case strings.HasPrefix(raw, "#### "), strings.HasPrefix(raw, "##### "), strings.HasPrefix(raw, "###### "):
		return mdHeading4
	case isRule(trimmed):
		return mdRule
	case strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "- "):
		return mdBullet
	case isQuote(trimmed):
		return mdQuote
	case isDetails(trimmed):
		return mdHTML
	case len(trimmed) >= 3 && strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|"):
		return mdTable
	case orderedMarker(trimmed) > 0:
		return mdOrdered
	}
	return mdParagraph
}

// isQuote reports a line of a block quote. A comparison and a Python prompt are
// not one.
func isQuote(trimmed string) bool {
	return strings.HasPrefix(trimmed, ">") && !strings.HasPrefix(trimmed, ">=") && !strings.HasPrefix(trimmed, ">>>")
}

// isRule reports a thematic break: three or more of one of -, * and _, with or
// without blanks between them.
func isRule(trimmed string) bool {
	if trimmed == "" || strings.IndexByte("-*_", trimmed[0]) < 0 {
		return false
	}
	return strings.Count(trimmed, trimmed[:1]) >= 3 && strings.Trim(trimmed, trimmed[:1]+" ") == ""
}

// isDetails reports a line that is only the tags of a collapsible section.
func isDetails(trimmed string) bool {
	rest := strings.TrimPrefix(strings.TrimPrefix(trimmed, "<details>"), "<details open>")
	return trimmed != "" && rest == "" || trimmed == "</details>" ||
		strings.HasPrefix(rest, "<summary>") && strings.HasSuffix(rest, "</summary>")
}

// opensDetails reports whether raw, a line still arriving, could be one.
func opensDetails(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "<details") || strings.HasPrefix(s, "<summary") || strings.HasPrefix(s, "</details")
}

// alertLabels are the callouts a quote can open with: [!NOTE].
var alertLabels = map[string]struct {
	name   string
	status StatusKind
}{
	"[!NOTE]": {"Note", StatusInfo}, "[!TIP]": {"Tip", StatusPass}, "[!IMPORTANT]": {"Important", StatusInfo},
	"[!WARNING]": {"Warning", StatusWarn}, "[!CAUTION]": {"Caution", StatusBlock},
}

// text is the style of running text in this state.
func (st *mdState) text(th Theme) render.Style {
	if st.thought {
		if st.plain != (render.Style{}) {
			return st.plain
		}
		return th.Muted().With(render.Italic)
	}
	if st.quiet {
		return th.Muted()
	}
	return th.Base()
}

// quoted renders a line of a block quote: a bar for each level, then whatever
// block the rest of the line is. Every mark is taken here, with whatever blanks
// kind would look past, so that the rest is never a quote again: a level of
// recursion for each would copy the rows once a level.
func (st *mdState) quotedWithMeta(out []render.Line, meta []rowMeta, trimmed string, th Theme, width int) ([]render.Line, []rowMeta) {
	inner := mdState{quiet: true, thought: st.thought, plain: st.plain}
	limit := len(trimmed)
	if st.quote != nil {
		inner = *st.quote
		limit = inner.quoteDepth
	}
	depth := 0
	for next := trimmed; depth < limit && (isQuote(next) || inner.inCode && strings.HasPrefix(next, ">")); {
		trimmed = next[1:]
		if trimmed != "" && (trimmed[0] == ' ' || trimmed[0] == '\t') {
			trimmed = trimmed[1:]
		}
		depth++
		next = strings.TrimLeftFunc(trimmed, unicode.IsSpace)
	}
	// A pane has room for only so many bars.
	shown := min(depth, max((width-8)/2, 0), 6)
	bars := render.Styled(strings.Repeat(th.Glyphs().VBar+" ", shown), render.Style{Fg: th.ruleColor(), Bg: th.Bg})
	barsW := 0
	if shown == 0 {
		bars = nil
	} else {
		barsW = bars.Width()
	}
	inner.quoteDepth = depth
	var rows []render.Line
	var rm []rowMeta
	if a, ok := alertLabels[strings.TrimSpace(trimmed)]; ok && !inner.inCode {
		mark := ""
		if a.status == StatusWarn || a.status == StatusBlock {
			mark = th.Glyphs().Warn + " "
		}
		rows, rm = wrapLineMeta(render.Styled(mark+a.name, th.Status(a.status).With(render.Bold)), width-2*shown)
	} else {
		rows, rm = inner.lineWithMeta([]render.Line{}, []rowMeta{}, trimmed, th, width-2*shown)
	}
	st.quote = nil
	if inner.inCode {
		st.quote = &inner
	}
	addChromeMeta(rm, barsW)
	for i, r := range rows {
		out = append(out, bars.Concat(r))
		meta = append(meta, rm[i])
	}
	return out, meta
}

// diffKind classifies a line of a unified diff, and answers mdParagraph for a
// context line.
func diffKind(raw string) mdKind {
	switch {
	case strings.HasPrefix(raw, "diff --git "), strings.HasPrefix(raw, "index "),
		strings.HasPrefix(raw, "--- "), strings.HasPrefix(raw, "+++ "):
		return mdDiffHeader
	case strings.HasPrefix(raw, "@@"):
		return mdHunk
	case strings.HasPrefix(raw, "+"):
		return mdAdded
	case strings.HasPrefix(raw, "-"):
		return mdRemoved
	}
	return mdParagraph
}

// orderedMarker is the length of a numbered-list marker opening s — "1. ",
// "12) " — or 0. At most three digits, which keeps the test inside the span
// settled relies on.
func orderedMarker(s string) int {
	n := 0
	for n < len(s) && n < 3 && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	if n == 0 || n+1 >= len(s) || (s[n] != '.' && s[n] != ')') || s[n+1] != ' ' {
		return 0
	}
	return n + 2
}

// settled reports whether raw, a line still arriving, is a paragraph at the
// block level that no text added to it can turn into another block construct.
//
// Two block-level conditions are checked. The kind: every test in kind is a
// prefix test on raw or on its trimmed form, so it is decided once trimmed
// holds mdPrefixSpan bytes — trimmed, not raw, because a "-" followed only by
// blanks is not yet a list item and a delta carrying text makes it one — and a
// leading "|" could still become a table row when a closing "|" arrives, and a
// leading "\[", "$$" or "<details" a block when its close does. A
// fence, which is a state and not a kind, is excluded by inCode. Inline markup
// is handled incrementally inside openRows via span checkpointing.
//
// An indented line is not settled as it stands: openRows sets its rows in, so
// it asks for the line without its indentation.
func (st *mdState) settled(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return !st.inCode &&
		raw != "" && raw[0] != ' ' && raw[0] != '\t' &&
		len(trimmed) >= mdPrefixSpan &&
		!strings.HasPrefix(trimmed, "|") &&
		!opensMath(raw) &&
		!opensDetails(raw) &&
		st.kind(raw) == mdParagraph
}

// indentCols is how many columns of blanks a line starts with.
func indentCols(raw string) int {
	return render.StringWidth(expandTabs(raw[:len(raw)-len(strings.TrimLeft(raw, " \t"))]))
}

// hangCols is how far the rows of an indented line are set in, up to a point a
// narrow pane can afford: none when that would leave fewer than room columns.
func hangCols(raw string, width, room int) int {
	if pad := min(indentCols(raw), 8); pad+room <= width {
		return pad
	}
	return 0
}

// hang is how a paragraph or a line of code is set in: the columns ahead of
// each of its rows, and its text without them. The blanks past those columns
// stay with the text. It is a part of raw where it can be, not a copy.
func hang(raw string, width int) (pad int, text string) {
	rest := strings.TrimLeft(raw, " \t")
	if rest == "" || len(rest) == len(raw) {
		return 0, raw
	}
	pad = hangCols(raw, width, 8)
	over := strings.Repeat(" ", indentCols(raw)-pad)
	if at := len(raw) - len(rest); strings.HasSuffix(raw[:at], over) {
		return pad, raw[at-len(over):]
	}
	return pad, over + rest
}

// setIn appends rows set in by pad columns, which a copy leaves out.
func setIn(out []render.Line, meta []rowMeta, rows []render.Line, rm []rowMeta, pad int, th Theme) ([]render.Line, []rowMeta) {
	if pad == 0 {
		return append(out, rows...), append(meta, rm...)
	}
	lead := render.Styled(strings.Repeat(" ", pad), th.Base())
	for i, r := range rows {
		m := rm[i]
		if len(r) > 0 {
			r = lead.Concat(r)
			m.chromeCols += pad
		}
		out, meta = append(out, r), append(meta, m)
	}
	return out, meta
}

// indentedCode reports whether a line kind calls text is a line of a code block
// made by indentation alone. In a list such a line is the item's own text. A
// thought is excluded, as its preview starts partway in and cannot tell.
func (st *mdState) indentedCode(raw string) bool {
	return !st.pre && !st.thought && !st.inCode && !st.inList && (st.blank || st.code) &&
		strings.TrimSpace(raw) != "" && indentCols(raw) >= 4
}

// note records what a line of kind k leaves for the ones after it. It is called
// ahead of the line's own change to the fence state.
func (st *mdState) note(raw string, k mdKind, code bool) {
	if st.inCode || st.pre {
		return
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		st.blank, st.code = true, false
		return
	}
	indented := raw[0] == ' ' || raw[0] == '\t'
	switch {
	case st.code && !st.inList && indented && indentCols(raw) >= 4:
		// A line of the code above, whatever it looks like.
		code = true
	case k == mdBullet, k == mdOrdered, k == mdFence && markerLen(trimmed) > 0,
		k == mdParagraph && !code && strings.HasPrefix(trimmed, "+ "):
		// "+ " is drawn as written, but what is under it is an item's.
		st.inList = true
	case !indented && (k != mdParagraph || st.blank):
		// Text right under an item, with no blank line between, is still its.
		st.inList = false
	}
	st.blank, st.code = false, code
}

// dropBreak is a line that has ended without the backslash that says it breaks
// there. One after a blank continues a shell command, and one in a word with
// another, or after a drive, is part of a path.
func (st *mdState) dropBreak(raw string) string {
	if !strings.HasSuffix(raw, "\\") {
		return raw
	}
	if k := st.kind(raw); k != mdParagraph && k != mdBullet && k != mdOrdered || st.indentedCode(raw) {
		return raw
	}
	cut := raw[:len(raw)-1]
	word := cut[strings.LastIndexAny(cut, " \t")+1:]
	if word == "" || strings.Contains(word, "\\") || strings.HasSuffix(word, ":") {
		return raw
	}
	return cut
}

// line renders one raw line, without its break, appending its rows to out.
func (st *mdState) line(out []render.Line, raw string, th Theme, width int) []render.Line {
	lines, _ := st.lineWithMeta(out, []rowMeta{}, raw, th, width)
	return lines
}

// lineWithMeta renders one raw line, without its break, appending its rows and
// selection metadata to out and meta.
func (st *mdState) lineWithMeta(out []render.Line, meta []rowMeta, raw string, th Theme, width int) ([]render.Line, []rowMeta) {
	trimmed := strings.TrimSpace(raw)

	k := st.kind(raw)
	if k != mdQuote {
		st.quote = nil
	}
	code := (k == mdParagraph || k == mdTable) && st.indentedCode(raw)
	if code {
		k = mdParagraph
	}
	st.note(raw, k, code)
	switch k {
	case mdFence:
		// A labeled opening fence renders a compact language header aligned
		// with the block's left rule; unlabeled fences and closing fences emit
		// no extra chrome.
		step := st.stepFence(raw)
		if step == fenceOpen {
			if label := normalizeLang(st.lang); label != "" || st.beside {
				return st.codeHeaderRowWithMeta(out, meta, label, raw, th, width)
			}
		}
		return out, meta

	case mdCode:
		st.stepFence(raw)
		return st.codeRowsWithMeta(out, meta, highlightCodeLineState(expandTabs(st.dedent(raw)), th, st.lang, &st.lex), th, width)

	case mdDiffHeader, mdHunk, mdAdded, mdRemoved:
		if st.inCode {
			st.stepFence(raw)
			return st.codeRowsWithMeta(out, meta, diffLine(k, expandTabs(st.dedent(raw)), th, th.Bg), th, width)
		}
		st.diff = true
		rows, rm := wrapLineMeta(diffLine(k, expandTabs(raw), th, th.Bg), width)
		return append(out, rows...), append(meta, rm...)

	case mdHeading1:
		style := render.Style{Fg: th.Accent, Bg: th.Bg, Attrs: render.Bold}
		if st.thought {
			style = st.text(th).With(render.Bold)
		}
		rows, rm := wrapInlineMeta(headingText(raw), th, style, width)
		return append(out, rows...), append(meta, rm...)
	case mdHeading2:
		style := th.Strong()
		if st.thought {
			style = st.text(th).With(render.Bold)
		}
		rows, rm := wrapInlineMeta(headingText(raw), th, style, width)
		return append(out, rows...), append(meta, rm...)
	case mdHeading3:
		style := render.Style{Fg: th.FgMuted, Bg: th.Bg, Attrs: render.Bold}
		if st.thought {
			style = st.text(th).With(render.Bold)
		}
		rows, rm := wrapInlineMeta(headingText(raw), th, style, width)
		return append(out, rows...), append(meta, rm...)

	case mdHeading4:
		style := render.Style{Fg: th.FgMuted, Bg: th.Bg, Attrs: render.Italic}
		if st.thought {
			style = st.text(th)
		}
		rows, rm := wrapInlineMeta(headingText(raw), th, style, width)
		return append(out, rows...), append(meta, rm...)

	case mdHTML:
		_, summary, ok := strings.Cut(trimmed, "<summary>")
		if !ok {
			return out, meta
		}
		text := th.Glyphs().Expanded + " " + strings.TrimSuffix(summary, "</summary>")
		rows, rm := wrapInlineMeta(text, th, th.Strong(), width)
		return append(out, rows...), append(meta, rm...)

	case mdRule:
		glyph := "─"
		if !th.Unicode {
			glyph = "-"
		}
		n := width
		if n > 32 {
			n = 32
		}
		return append(out, render.Styled(strings.Repeat(glyph, n), render.Style{Fg: th.Border, Bg: th.Bg})), append(meta, rowMeta{})

	case mdBullet, mdOrdered:
		// The marker, then the item wrapped beside it rather than under it: a
		// second row that returned to the margin read as a new paragraph. A
		// nested item keeps its depth, up to a point a narrow pane can afford.
		mark, rest := th.Glyphs().Bullet, trimmed[2:]
		if k == mdOrdered {
			n := orderedMarker(trimmed)
			mark, rest = trimmed[:n-1], trimmed[n:]
		}
		depth := render.StringWidth(expandTabs(raw[:len(raw)-len(strings.TrimLeft(raw, " \t"))]))
		if depth > 8 {
			depth = 8
		}
		rest = strings.TrimSpace(rest)
		if box, text, ok := taskBox(rest, th); ok {
			rest = text
			if k == mdBullet {
				mark = box
			} else {
				mark += " " + box
			}
		}
		lead := strings.Repeat(" ", depth) + mark + " "
		leadW := render.StringWidth(lead)
		if leadW+8 > width {
			lead, leadW = mark+" ", render.StringWidth(mark)+1
		}
		if leadW+2 > width {
			lead, leadW = "", 0
		}
		rows, rm := wrapInlineMeta(rest, th, st.text(th), width-leadW)
		for i, r := range rows {
			if i == 0 {
				out = append(out, render.Styled(lead, th.Muted()).Concat(r))
				meta = append(meta, rm[i])
				continue
			}
			m := rm[i]
			m.chromeCols += leadW
			out = append(out, render.Styled(strings.Repeat(" ", leadW), th.Base()).Concat(r))
			meta = append(meta, m)
		}
		return out, meta

	case mdQuote:
		pad := hangCols(raw, width, 16)
		rows, rm := st.quotedWithMeta([]render.Line{}, []rowMeta{}, trimmed, th, width-pad)
		return setIn(out, meta, rows, rm, pad, th)

	case mdTable:
		pad := hangCols(raw, width, 16)
		rows := renderTableRow(trimmed, th, width-pad, st.text(th))
		return setIn(out, meta, rows, make([]rowMeta, len(rows)), pad, th)
	}

	if st.pre {
		rows, rm := wrapLineMeta(render.Styled(expandTabs(raw), st.plain), width)
		return append(out, rows...), append(meta, rm...)
	}
	// The rows after the first stand under it. The first keeps all its blanks,
	// as they are what was written; only those of the others are left out of a
	// copy.
	pad, text := hang(raw, width)
	var wrapped []render.Line
	var rm []rowMeta
	if code {
		literal, _ := th.scrub(render.Styled(expandTabs(text), st.text(th)))
		wrapped, rm = wrapLineMeta(literal, width-pad)
	} else {
		wrapped, rm = wrapInlineMeta(text, th, st.text(th), width-pad)
	}
	from := len(meta)
	out, meta = setIn(out, meta, wrapped, rm, pad, th)
	if pad > 0 && from < len(meta) {
		meta[from].chromeCols = 0
	}
	if th.WorkspaceRoot != "" && strings.Contains(raw, "![") {
		for _, att := range extractLocalMarkdownImages(raw, th.WorkspaceRoot) {
			imgLines, span := renderImageAttachment(att, th, width, false)
			// inlineScan.image already rendered the metadata header inline;
			// append the half-block preview rows beneath the paragraph line.
			if len(imgLines) > 1 {
				out = append(out, imgLines[1:]...)
				meta = append(meta, rowMeta{image: span})
				for range imgLines[2:] {
					meta = append(meta, rowMeta{})
				}
			}
		}
	}
	return out, meta
}

// headingText is a heading's text without its marks, the closing ones too.
func headingText(raw string) string {
	text := strings.TrimSpace(strings.TrimLeft(raw, "#"))
	if open := strings.TrimRight(text, "#"); strings.HasSuffix(open, " ") {
		text = strings.TrimSpace(open)
	}
	return text
}

// taskBox reads the checkbox opening a list item.
func taskBox(item string, th Theme) (box, rest string, ok bool) {
	if len(item) < 4 || item[0] != '[' || item[2] != ']' || item[3] != ' ' {
		return "", "", false
	}
	switch item[1] {
	case ' ':
		box = "☐"
	case 'x', 'X':
		box = "☑"
	default:
		return "", "", false
	}
	if !th.Unicode {
		box = strings.ToLower(item[:3])
	}
	return box, strings.TrimSpace(item[4:]), true
}

// codeHeaderRowWithMeta renders a compact single-row language label aligned
// with the left rule of codeRows on the transcript's own ground. A list marker
// that raw, the fence's line, starts with stands ahead of it.
func (st *mdState) codeHeaderRowWithMeta(out []render.Line, meta []rowMeta, label, raw string, th Theme, width int) ([]render.Line, []rowMeta) {
	rule := render.Styled(th.Glyphs().BoxTopLeft+" ", render.Style{Fg: th.ruleColor(), Bg: th.Bg})
	pad := min(st.indent, 8)
	if width < pad+16 {
		pad = 0
	}
	if st.beside {
		mark := th.Glyphs().Bullet
		if trimmed := strings.TrimSpace(raw); orderedMarker(trimmed) > 0 {
			mark = trimmed[:orderedMarker(trimmed)-1]
		}
		mark += " "
		markW := render.StringWidth(mark)
		mark = strings.Repeat(" ", max(0, min(indentCols(raw), pad-markW))) + mark
		mark += strings.Repeat(" ", max(0, pad-render.StringWidth(mark)))
		rule = render.Styled(mark, th.Muted()).Concat(rule)
	} else if pad > 0 {
		rule = render.Styled(strings.Repeat(" ", pad), th.Base()).Concat(rule)
	}
	row := rule.Append(label, th.Subtle())
	out = append(out, row.Pad(width, render.Style{Bg: th.Bg}).Truncate(width))
	meta = append(meta, rowMeta{chromeCols: rule.Width(), chrome: true})
	return out, meta
}

// codeRows appends a line of a code block: a rule, then the line, wrapped when
// it is longer than the pane. It was cut at the edge, which ended a long line
// in an ellipsis and left its end unreadable at any width. The rule is what
// sets the block apart; it sits on the transcript's own ground, not a fill. A
// block inside a list item stands under the item's text.
func (st *mdState) codeRowsWithMeta(out []render.Line, meta []rowMeta, l render.Line, th Theme, width int) ([]render.Line, []rowMeta) {
	rule := render.Styled(th.Glyphs().VBar+" ", render.Style{Fg: th.ruleColor(), Bg: th.Bg})
	if pad := min(st.indent, 8); pad > 0 && width >= pad+16 {
		rule = render.Styled(strings.Repeat(" ", pad), th.Base()).Concat(rule)
	}
	ruleW := rule.Width()
	inner := width - ruleW
	if inner < 1 {
		inner = 1
	}
	rows, rm := wrapLineMeta(l, inner)
	if len(rows) == 0 {
		rows = []render.Line{nil}
		rm = []rowMeta{{}}
	}
	addChromeMeta(rm, ruleW)
	for i, r := range rows {
		out = append(out, rule.Concat(r).Pad(width, render.Style{Bg: th.Bg}).Truncate(width))
		meta = append(meta, rm[i])
	}
	return out, meta
}

// renderTableRow formats a single GFM pipe-table row cleanly, turning divider
// rows (|---|---|) into crisp hairline rules and styling cell dividers in the
// theme's rule colour while keeping line-local streaming parity.
func renderTableRow(trimmed string, th Theme, width int, base render.Style) []render.Line {
	cells := tableCells(trimmed, "|")
	if cells == nil {
		cells = strings.Split(strings.TrimPrefix(strings.TrimSuffix(trimmed, "|"), "|"), "|")
	}
	ruleStyle := render.Style{Fg: th.ruleColor(), Bg: th.Bg}

	isDivider := len(cells) > 0
	for _, c := range cells {
		c = strings.TrimSpace(c)
		if c == "" {
			isDivider = false
			break
		}
		for _, r := range c {
			if r != '-' && r != ':' {
				isDivider = false
				break
			}
		}
		if !isDivider {
			break
		}
	}
	if isDivider {
		glyph := "─"
		if !th.Unicode {
			glyph = "-"
		}
		n := width
		if n > 64 {
			n = 64
		}
		return []render.Line{render.Styled(strings.Repeat(glyph, n), ruleStyle)}
	}

	sep := " │ "
	if !th.Unicode {
		sep = " | "
	}
	var line render.Line
	for idx, cell := range cells {
		if idx > 0 {
			line = line.Append(sep, ruleStyle)
		}
		line = line.Concat(parseInlineSpans(strings.TrimSpace(cell), th, base))
	}
	return line.Wrap(width)
}

// diffLine styles a line of a unified diff on a surface, as it was written: the
// sign stays in its own column, so added, removed and context lines keep the
// alignment the diff has.
func diffLine(k mdKind, raw string, th Theme, bg render.Color) render.Line {
	style := render.Style{Fg: th.Fg, Bg: bg}
	switch k {
	case mdDiffHeader:
		style = render.Style{Fg: th.FgMuted, Bg: bg, Attrs: render.Bold}
	case mdHunk:
		style = render.Style{Fg: th.Info, Bg: bg}
	case mdAdded:
		style = render.Style{Fg: th.Success, Bg: bg}
	case mdRemoved:
		style = render.Style{Fg: th.Danger, Bg: bg}
	}
	return render.Styled(raw, style)
}
