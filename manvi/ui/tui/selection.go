package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// rowMeta describes layout provenance for one rendered row so text extraction
// can strip visual chrome and rejoin soft-wrapped continuation rows cleanly.
type rowMeta struct {
	// softWrapped is true when this row is a wrapped continuation of the
	// preceding logical source line (no hard newline between row r-1 and r).
	softWrapped bool
	// softWrapSpace is true when line wrapping dropped whitespace between row
	// r-1 and row r, so rejoining them should insert a single space.
	softWrapSpace bool
	// wrapSpaces is how many blanks that wrap dropped, so a run of them, such as
	// a code line's indentation, comes back at its own length. Zero beside
	// softWrapSpace means one.
	wrapSpaces int
	// chromeCols is the number of leading display columns holding visual chrome
	// (transcript gutter, vertical rules, blockquote bars, diff line numbers,
	// list hanging indent, etc.).
	chromeCols int
	// image is the picture a reply shows from this row down, on the first of
	// its rows. chromeCols is then the column it starts at.
	image *entryImageSpan
	// chrome marks a row that is a label and holds no source text, such as a
	// code block's language. A selection that also covers source leaves it out.
	chrome bool
	// split describes the two columns of a side-by-side diff row, nil elsewhere.
	split *splitMeta
}

// splitMeta places the columns of a side-by-side row. Its columns count from
// the row's chromeCols, where the left text starts, so chrome added in front of
// the row moves them with it.
type splitMeta struct {
	leftEnd     int // last column of the left text
	rightStart  int // first column of the right side, its line number included
	rightText   int // first column of the right text
	left, right sideMeta
}

// sideMeta is one side's part of a side-by-side row. The sides wrap apart, so
// each carries its own provenance; present is false where the other side has a
// row and this one has none.
type sideMeta struct {
	present    bool
	wrapped    bool
	wrapSpaces int
}

// textSpan is the span of columns that hold a row's text, and how it joins the
// row above.
type textSpan struct {
	c0, c1 int
	sideMeta
}

// textAt returns the text of the side of r that column col is on. A row that is
// not split has one side.
func (r rowRef) textAt(col int) textSpan {
	if p := r.split; p != nil {
		if col >= r.chromeCols+p.rightStart {
			return textSpan{c0: r.chromeCols + p.rightText, c1: r.line.Width() - 1, sideMeta: p.right}
		}
		return textSpan{c0: r.chromeCols, c1: r.chromeCols + p.leftEnd, sideMeta: p.left}
	}
	spaces := r.wrapSpaces
	if r.softWrapSpace && spaces == 0 {
		spaces = 1
	}
	return textSpan{c0: r.chromeCols, c1: r.line.Width() - 1,
		sideMeta: sideMeta{present: true, wrapped: r.softWrapped, wrapSpaces: spaces}}
}

// addChromeMeta shifts chromeCols on every metadata entry by cols.
func addChromeMeta(meta []rowMeta, cols int) {
	if cols <= 0 {
		return
	}
	for i := range meta {
		meta[i].chromeCols += cols
	}
}

// wrapLineMeta wraps l to width and records softWrapped / softWrapSpace
// provenance for continuation rows.
func wrapLineMeta(l render.Line, width int) ([]render.Line, []rowMeta) {
	rows := l.Wrap(width)
	if len(rows) == 0 {
		return []render.Line{}, []rowMeta{}
	}
	meta := make([]rowMeta, len(rows))
	if len(rows) == 1 {
		return rows, meta
	}
	raw := l.Text()
	pos := 0
	for j, r := range rows {
		rt := r.Text()
		start := pos
		for pos < len(raw) && !strings.HasPrefix(raw[pos:], rt) && (raw[pos] == ' ' || raw[pos] == '\t') {
			pos++
		}
		if j > 0 {
			meta[j].softWrapped = true
			meta[j].softWrapSpace = pos > start
			meta[j].wrapSpaces = pos - start
		}
		if strings.HasPrefix(raw[pos:], rt) {
			pos += len(rt)
		}
	}
	return rows, meta
}

// wrapTextMeta wraps newline-delimited paragraphs of text to width and records
// softWrapped / softWrapSpace metadata for intra-paragraph wrapped rows.
func wrapTextMeta(text string, width int, s render.Style) ([]render.Line, []rowMeta) {
	if width <= 0 {
		return []render.Line{}, []rowMeta{}
	}
	out := []render.Line{}
	meta := []rowMeta{}
	for _, para := range strings.Split(text, "\n") {
		if para == "" {
			out = append(out, render.Styled("", s))
			meta = append(meta, rowMeta{})
			continue
		}
		rows, rm := wrapLineMeta(render.Styled(para, s), width)
		out = append(out, rows...)
		meta = append(meta, rm...)
	}
	return out, meta
}

// TextSelection tracks a cell-level mouse drag selection inside a viewport.
// Coordinates are stored in layout-row space (index into the surface's
// flattened rows slice) and viewport-relative columns, so the selection stays
// anchored to the exact text even if the viewport scrolls.
type TextSelection struct {
	Active    bool
	Dragging  bool
	AnchorRow int
	AnchorCol int
	EndRow    int
	EndCol    int
	// copyPending is true from the press that made the selection until its
	// release, so the release of a later press does not copy it again.
	copyPending bool
}

// Clear drops any active selection.
func (s *TextSelection) Clear() {
	*s = TextSelection{}
}

// Begin starts a potential drag at the given layout row and column.
func (s *TextSelection) Begin(row, col int) {
	s.Dragging = true
	s.Active = false
	s.copyPending = true
	s.AnchorRow, s.AnchorCol = row, col
	s.EndRow, s.EndCol = row, col
}

// Update extends an in-progress drag and reports whether the selection became
// non-empty (i.e. moved off the anchor cell).
func (s *TextSelection) Update(row, col int) bool {
	if !s.Dragging {
		return false
	}
	s.EndRow, s.EndCol = row, col
	if s.EndRow != s.AnchorRow || s.EndCol != s.AnchorCol {
		s.Active = true
	}
	return s.Active
}

// End finishes dragging and reports whether the press it ends made a non-empty
// selection. One left from an earlier press is not reported again.
func (s *TextSelection) End() bool {
	pending := s.copyPending
	s.Dragging = false
	s.copyPending = false
	return s.Active && pending
}

// Bounds returns ordered (startRow, startCol, endRow, endCol) inclusive.
func (s TextSelection) Bounds() (r0, c0, r1, c1 int) {
	if s.AnchorRow < s.EndRow || (s.AnchorRow == s.EndRow && s.AnchorCol <= s.EndCol) {
		return s.AnchorRow, s.AnchorCol, s.EndRow, s.EndCol
	}
	return s.EndRow, s.EndCol, s.AnchorRow, s.AnchorCol
}

// skipsChrome reports whether the selection covers a row of source text, and so
// leaves label rows out. It stops at the first such row.
func (s TextSelection) skipsChrome(rows []rowRef) bool {
	r0, _, r1, _ := s.Bounds()
	for r := max(r0, 0); r <= r1 && r < len(rows); r++ {
		if !rows[r].chrome && !rows[r].gap {
			return true
		}
	}
	return false
}

// RowSpan returns the inclusive [startCol, endCol] highlighted on layout row r
// within a line of width lineW, and whether row r intersects the selection. It
// leaves out what Extract does: label rows and the other side of a split row.
func (s TextSelection) RowSpan(rows []rowRef, r, lineW int) (c0, c1 int, ok bool) {
	if !s.Active || lineW <= 0 {
		return 0, 0, false
	}
	r0, sc0, r1, sc1 := s.Bounds()
	if r < r0 || r > r1 {
		return 0, 0, false
	}
	c0 = 0
	c1 = lineW - 1
	if r == r0 {
		c0 = sc0
	}
	if r == r1 {
		c1 = sc1
	}
	if r >= 0 && r < len(rows) {
		if rows[r].chrome && s.skipsChrome(rows) {
			return 0, 0, false
		}
		if rows[r].split != nil {
			side := rows[r].textAt(s.AnchorCol)
			if !side.present {
				return 0, 0, false
			}
			c0, c1 = max(c0, side.c0), min(c1, side.c1)
		}
	}
	if c0 < 0 {
		c0 = 0
	}
	if c1 >= lineW {
		c1 = lineW - 1
	}
	if c0 > c1 {
		return 0, 0, false
	}
	return c0, c1, true
}

// Extract gathers the plain text covered by the selection from layout rows.
// It skips each row's leading chromeCols when selection starts in or before
// chrome, rejoins softWrapped continuation rows without inserting '\n' and with
// the blanks the wrap dropped, trims only trailing padding spaces, and preserves
// intentional leading indentation. Of a side-by-side row it takes the side the
// selection was started on, and it leaves out label rows beside source.
func (s TextSelection) Extract(rows []rowRef) string {
	if !s.Active || len(rows) == 0 {
		return ""
	}
	r0, c0, r1, c1 := s.Bounds()
	if r0 < 0 {
		r0 = 0
	}
	if r1 >= len(rows) {
		r1 = len(rows) - 1
	}
	if r0 > r1 {
		return ""
	}
	var b strings.Builder
	wrote := false
	skipChrome := s.skipsChrome(rows)
	for r := r0; r <= r1; r++ {
		if rows[r].gap {
			if wrote {
				b.WriteByte('\n')
			}
			continue
		}
		side := rows[r].textAt(s.AnchorCol)
		if !side.present || rows[r].chrome && skipChrome {
			continue
		}
		sc, ec := side.c0, side.c1
		if r == r0 {
			sc = max(sc, c0)
		}
		if r == r1 {
			ec = min(ec, c1)
		}
		seg := sliceColumns(rows[r].line.Text(), sc, ec)
		seg = strings.TrimRight(seg, " ")
		if wrote {
			if side.wrapped {
				if seg != "" {
					b.WriteString(strings.Repeat(" ", side.wrapSpaces))
				}
			} else {
				b.WriteByte('\n')
			}
		}
		b.WriteString(seg)
		wrote = true
	}
	return strings.TrimRight(b.String(), " \n")
}

// isWordRune reports whether r belongs to a double-click selectable word or
// file-path token.
func isWordRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case '_', '-', '.', '/', '~', ':', '@', '+', '$':
		return true
	}
	return false
}

// urlSpan finds the web address holding index hit in the runes of a line, as
// the half-open range [lo, hi). Sentence punctuation and closing brackets that
// were not opened inside the address are left off its end.
func urlSpan(runes []rune, hit int) (lo, hi int, ok bool) {
	const closers, openers = ")]}", "([{"
	first, end := hit, hit
	for first > 0 && !unicode.IsSpace(runes[first-1]) {
		first--
	}
	for end < len(runes) && !unicode.IsSpace(runes[end]) {
		end++
	}
	for i := first; i+2 < end; i++ {
		if runes[i] != ':' || runes[i+1] != '/' || runes[i+2] != '/' {
			continue
		}
		lo = i
		for lo > first && runes[lo-1] < unicode.MaxASCII &&
			(unicode.IsLetter(runes[lo-1]) || unicode.IsDigit(runes[lo-1]) || strings.ContainsRune("+-.", runes[lo-1])) {
			lo--
		}
		for lo < i && !unicode.IsLetter(runes[lo]) {
			lo++
		}
		var open [len(openers)]int
		for hi = i + 3; hi < end && !strings.ContainsRune("\"<>`", runes[hi]); hi++ {
			if k := strings.IndexRune(openers, runes[hi]); k >= 0 {
				open[k]++
			} else if k := strings.IndexRune(closers, runes[hi]); k >= 0 {
				open[k]--
			}
		}
		next := hi
		for hi > i+3 {
			if k := strings.IndexRune(closers, runes[hi-1]); k >= 0 && open[k] < 0 {
				open[k]++
			} else if !strings.ContainsRune(".,;:!?'。、，", runes[hi-1]) {
				break
			}
			hi--
		}
		if lo < i && hi > i+3 && hit >= lo && hit < hi {
			return lo, hi, true
		}
		if next > hit {
			break
		}
		i = next - 1
	}
	return 0, 0, false
}

// wordSpanAt finds the inclusive display-column span [c0, c1] of the word
// containing col in text, clamped to columns >= minCol and respecting wide
// Unicode rune widths. A web address is one word, its query included.
func wordSpanAt(text string, col, minCol int) (c0, c1 int, ok bool) {
	if col < minCol || text == "" {
		return 0, 0, false
	}
	type cellRune struct {
		r     rune
		start int
		end   int
	}
	cells := make([]cellRune, 0, len(text))
	cur := 0
	for rest := text; rest != ""; {
		var cluster string
		cluster, rest = render.NextGrapheme(rest)
		w := render.StringWidth(cluster)
		if w <= 0 {
			continue
		}
		r, _ := utf8.DecodeRuneInString(cluster)
		cells = append(cells, cellRune{r: r, start: cur, end: cur + w - 1})
		cur += w
	}
	hit := -1
	for i, c := range cells {
		if col >= c.start && col <= c.end {
			hit = i
			break
		}
	}
	if hit < 0 || cells[hit].start < minCol {
		return 0, 0, false
	}
	if unicode.IsSpace(cells[hit].r) {
		return 0, 0, false
	}
	text0 := 0
	for text0 < hit && cells[text0].start < minCol {
		text0++
	}
	runes := make([]rune, 0, len(cells)-text0)
	for _, c := range cells[text0:] {
		runes = append(runes, c.r)
	}
	if lo, hi, found := urlSpan(runes, hit-text0); found {
		return cells[text0+lo].start, cells[text0+hi-1].end, true
	}
	wantWord := isWordRune(cells[hit].r)
	lo, hi := hit, hit
	if wantWord {
		for lo > 0 && cells[lo-1].start >= minCol && isWordRune(cells[lo-1].r) {
			lo--
		}
		for hi+1 < len(cells) && isWordRune(cells[hi+1].r) {
			hi++
		}
	}
	return cells[lo].start, cells[hi].end, true
}

// wordSpanInRows is wordSpanAt for a word that the wrap may have cut: it reads
// the rows around row that join it with no blank between them.
func wordSpanInRows(rows []rowRef, row, col int) (r0, c0, r1, c1 int, ok bool) {
	at := rows[row].textAt(col)
	if !at.present || col < at.c0 || col > at.c1 {
		return 0, 0, 0, 0, false
	}
	joins := func(r int) bool {
		side := rows[r].textAt(col)
		return side.wrapped && side.wrapSpaces == 0 && !rows[r-1].gap
	}
	r0, r1 = row, row
	for r0 > 0 && joins(r0) {
		r0--
	}
	for r1+1 < len(rows) && joins(r1+1) {
		r1++
	}
	// starts holds the column of the joined text at which each row begins.
	var joined strings.Builder
	starts := make([]int, 0, r1-r0+1)
	width, hit := 0, 0
	for r := r0; r <= r1; r++ {
		side := rows[r].textAt(col)
		if r == row {
			hit = width + col - side.c0
		}
		starts = append(starts, width)
		seg := strings.TrimRight(sliceColumns(rows[r].line.Text(), side.c0, side.c1), " ")
		joined.WriteString(seg)
		width += render.StringWidth(seg)
		if r == row && hit >= width {
			return 0, 0, 0, 0, false // on the padding
		}
	}
	lo, hi, found := wordSpanAt(joined.String(), hit, 0)
	if !found {
		return 0, 0, 0, 0, false
	}
	place := func(c int) (int, int) {
		i := len(starts) - 1
		for i > 0 && starts[i] > c {
			i--
		}
		return r0 + i, c - starts[i] + rows[r0+i].textAt(col).c0
	}
	first, firstCol := place(lo)
	last, lastCol := place(hi)
	return first, firstCol, last, lastCol, true
}

// sliceColumns returns the substring of s occupying display columns [c0, c1]
// inclusive, respecting wide runes.
func sliceColumns(s string, c0, c1 int) string {
	if c0 > c1 || s == "" {
		return ""
	}
	var b strings.Builder
	col := 0
	for rest := s; rest != ""; {
		var cluster string
		cluster, rest = render.NextGrapheme(rest)
		w := render.StringWidth(cluster)
		if w <= 0 {
			if col > c0 && col <= c1+1 {
				b.WriteString(cluster)
			}
			continue
		}
		end := col + w - 1
		if end >= c0 && col <= c1 {
			b.WriteString(cluster)
		}
		col += w
		if col > c1 {
			break
		}
	}
	return b.String()
}
