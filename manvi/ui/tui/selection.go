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
	// chromeCols is the number of leading display columns holding visual chrome
	// (transcript gutter, vertical rules, blockquote bars, diff line numbers,
	// list hanging indent, etc.).
	chromeCols int
	// image is the picture a reply shows from this row down, on the first of
	// its rows. chromeCols is then the column it starts at.
	image *entryImageSpan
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
		if j > 0 {
			meta[j].softWrapped = true
			if pos < len(raw) && !strings.HasPrefix(raw[pos:], rt) && (raw[pos] == ' ' || raw[pos] == '\t') {
				for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t') {
					pos++
				}
				meta[j].softWrapSpace = true
			}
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
}

// Clear drops any active selection.
func (s *TextSelection) Clear() {
	*s = TextSelection{}
}

// Begin starts a potential drag at the given layout row and column.
func (s *TextSelection) Begin(row, col int) {
	s.Dragging = true
	s.Active = false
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

// End finishes dragging and reports whether a non-empty selection exists.
func (s *TextSelection) End() bool {
	s.Dragging = false
	return s.Active
}

// Bounds returns ordered (startRow, startCol, endRow, endCol) inclusive.
func (s TextSelection) Bounds() (r0, c0, r1, c1 int) {
	if s.AnchorRow < s.EndRow || (s.AnchorRow == s.EndRow && s.AnchorCol <= s.EndCol) {
		return s.AnchorRow, s.AnchorCol, s.EndRow, s.EndCol
	}
	return s.EndRow, s.EndCol, s.AnchorRow, s.AnchorCol
}

// RowSpan returns the inclusive [startCol, endCol] highlighted on layout row r
// within a line of width lineW, and whether row r intersects the selection.
func (s TextSelection) RowSpan(r, lineW int) (c0, c1 int, ok bool) {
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
// chrome, rejoins softWrapped continuation rows without inserting '\n', trims
// only trailing padding spaces, and preserves intentional leading indentation.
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
	for r := r0; r <= r1; r++ {
		if rows[r].gap {
			if wrote {
				b.WriteByte('\n')
			}
			continue
		}
		text := rows[r].line.Text()
		sc, ec := 0, render.StringWidth(text)-1
		if r == r0 {
			sc = c0
		}
		if r == r1 {
			ec = c1
		}
		chrome := rows[r].chromeCols
		if chrome > 0 && sc < chrome && (r > r0 || c0 < chrome) {
			sc = chrome
		}
		seg := sliceColumns(text, sc, ec)
		seg = strings.TrimRight(seg, " ")
		if wrote {
			if rows[r].softWrapped {
				if rows[r].softWrapSpace && seg != "" {
					b.WriteByte(' ')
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

// wordSpanAt finds the inclusive display-column span [c0, c1] of the word
// containing col in text, clamped to columns >= minCol and respecting wide
// Unicode rune widths.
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
