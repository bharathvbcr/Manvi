package tui

import (
	"sort"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// blocks renders a reply or a prefix of completed lines. In prefix mode
// the caller removed the final newline, which still counts toward consumed.
// Never freeze a table's widths while another row could still arrive, or the
// source of a formula while its close could.
func (st *mdState) blocks(out []render.Line, text string, th Theme, width int, prefix bool) ([]render.Line, int) {
	lines, _, consumed := st.blocksWithMeta(out, []rowMeta{}, text, th, width, prefix)
	return lines, consumed
}

func (st *mdState) blocksWithMeta(out []render.Line, meta []rowMeta, text string, th Theme, width int, prefix bool) ([]render.Line, []rowMeta, int) {
	lines := strings.Split(text, "\n")
	consumed := 0
	for len(lines) > 0 {
		raw := lines[0]
		src, n := st.readMath(lines, prefix)
		if n == 0 {
			break
		}
		drawn := false
		if n > 0 {
			before := len(out)
			out, drawn = drawMath(out, raw, src, th, width)
			for i := before; i < len(out); i++ {
				meta = append(meta, rowMeta{})
			}
			if drawn {
				st.note(raw, mdTable, false)
			}
		}
		var rows [][]string
		var align []string
		if !drawn {
			if rows, align, n = st.readTable(lines, prefix); n == 0 {
				break
			}
		}
		if drawn {
			// Its rows are in out.
		} else if rows == nil {
			if prefix || len(lines) > 1 {
				raw = st.dropBreak(raw)
			}
			out, meta = st.lineWithMeta(out, meta, raw, th, width)
		} else {
			pad := hangCols(raw, width, 16)
			drawn := drawTable(nil, rows, align, th, width-pad, st.text(th), st.thought)
			out, meta = setIn(out, meta, drawn, make([]rowMeta, len(drawn)), pad, th)
			st.note(raw, mdTable, false)
		}
		for _, line := range lines[:n] {
			consumed += len(line) + 1
		}
		lines = lines[n:]
	}
	return out, meta, consumed
}

// readTable returns zero lines for a pending block, one for an ordinary
// line, or the size of a header, divider and matching body rows.
func (st *mdState) readTable(lines []string, prefix bool) ([][]string, []string, int) {
	raw := lines[0]
	if st.inCode || len(raw) > 4096 || !strings.ContainsAny(raw, "|│") || st.indentedCode(raw) {
		return nil, nil, 1
	}
	if k := st.kind(raw); k != mdTable && k != mdParagraph {
		return nil, nil, 1
	}
	sep := "|"
	if strings.Contains(raw, "│") {
		sep = "│"
	}
	head := tableCells(raw, sep)
	if len(head) < 2 {
		return nil, nil, 1
	}
	if len(lines) == 1 {
		if prefix {
			return nil, nil, 0
		}
		return nil, nil, 1
	}
	align := tableDivider(lines[1], sep, len(head))
	if align == nil {
		return nil, nil, 1
	}
	rows := [][]string{head}
	n := 2
	// Cap live reflow at 128 body rows or 64 KiB. Extra lines keep
	// their normal line-local rendering.
	size := len(raw) + len(lines[1])
	for n < 130 {
		if n == len(lines) {
			if prefix {
				return nil, nil, 0
			}
			break
		}
		if size+len(lines[n]) > 64<<10 || st.fence(strings.TrimSpace(lines[n])) != fenceNone {
			break
		}
		cells := tableCells(lines[n], sep)
		if cells == nil {
			break
		}
		if len(cells) != len(head) {
			if k := st.kind(lines[n]); k != mdTable && k != mdParagraph {
				break
			}
			cells = fitCells(cells, len(head), sep)
		}
		rows = append(rows, cells)
		size += len(lines[n])
		n++
	}
	return rows, align, n
}

func tableCells(raw, sep string) []string {
	if len(raw) > 4096 || !strings.Contains(raw, sep) {
		return nil
	}
	s := strings.TrimSpace(raw)
	if sep == "│" {
		s = strings.TrimSpace(strings.TrimSuffix(s, "\\"))
	}
	s = strings.TrimPrefix(s, sep)
	var cells []string
	start := 0
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i += 2
		case s[i] == '`':
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				i += end + 2
			} else {
				i++
			}
		case strings.HasPrefix(s[i:], sep):
			cells = append(cells, strings.TrimSpace(s[start:i]))
			if len(cells) > 16 {
				return nil
			}
			i += len(sep)
			start = i
		default:
			i++
		}
	}
	if start < len(s) {
		cells = append(cells, strings.TrimSpace(s[start:]))
	}
	if len(cells) > 16 {
		return nil
	}
	for i, c := range cells {
		cells[i] = strings.ReplaceAll(c, "\\"+sep, sep)
	}
	return cells
}

// fitCells gives a row as many cells as its head has. Cells it has over are
// kept in the last one, as the separators between them are mostly text that was
// not escaped.
func fitCells(cells []string, n int, sep string) []string {
	if len(cells) > n {
		last := strings.Join(cells[n-1:], " "+sep+" ")
		return append(cells[:n-1:n-1], strings.ReplaceAll(last, sep+"  "+sep, sep+sep))
	}
	for len(cells) < n {
		cells = append(cells, "")
	}
	return cells
}

func tableDivider(line, sep string, n int) []string {
	if len(line) > 4096 {
		return nil
	}
	if sep == "│" {
		rule := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), "\\"))
		if strings.HasPrefix(rule, "───") && strings.Trim(rule, "─┼┬┴") == "" {
			return make([]string, n)
		}
		return nil
	}
	parts := tableCells(line, sep)
	if len(parts) != n {
		return nil
	}
	for _, p := range parts {
		dashes := strings.TrimSuffix(strings.TrimPrefix(p, ":"), ":")
		if dashes == "" || strings.Trim(dashes, "-") != "" {
			return nil
		}
	}
	return parts
}

func drawTable(out []render.Line, rows [][]string, align []string, th Theme, width int, base render.Style, thought bool) []render.Line {
	cols := len(align)
	sizes := make([]int, cols)
	grid := make([][][]render.Line, len(rows))
	for i, row := range rows {
		style := base
		if i == 0 {
			if thought {
				style = base.With(render.Bold)
			} else {
				style = th.Strong()
			}
		}
		for j, c := range row {
			var cell []render.Line
			for _, part := range splitBreaks(expandTabs(c)) {
				line := parseInlineSpans(strings.TrimSpace(part), th, style)
				cell = append(cell, line)
				sizes[j] = max(sizes[j], line.Width(), 1)
			}
			grid[i] = append(grid[i], cell)
		}
	}
	// Reserve short columns at their natural width, then share the remaining
	// space between longer columns. Measure terminal cells, not bytes.
	room := width - 3*(cols-1)
	if room < 10*cols {
		if len(grid) == 1 {
			for _, label := range grid[0] {
				out = append(out, wrapCell(label, width)...)
			}
			return out
		}
		for i, row := range grid[1:] {
			if i > 0 {
				out = append(out, nil)
			}
			for j, cell := range row {
				if label := joinCell(grid[0][j]); label.Width() > 0 {
					first := label.Append(": ", th.Muted()).Concat(cell[0])
					cell = append([]render.Line{first}, cell[1:]...)
				}
				out = append(out, wrapCell(cell, width)...)
			}
		}
		return out
	}
	// Allocate the smallest columns first so a very long value cannot
	// force short names to wrap while wider columns still have room.
	used := 0
	order := make([]int, cols)
	for j := range order {
		order[j] = j
	}
	sort.Slice(order, func(i, j int) bool { return sizes[order[i]] < sizes[order[j]] })
	for i, j := range order {
		sizes[j] = min(sizes[j], (room-used)/(cols-i))
		used += sizes[j]
	}
	rule := render.Style{Fg: th.ruleColor(), Bg: th.Bg}
	glyphs := th.Glyphs()
	for i, row := range grid {
		wrapped := make([][]render.Line, cols)
		height := 1
		for j, c := range row {
			wrapped[j] = wrapCell(c, sizes[j])
			height = max(height, len(wrapped[j]))
		}
		for k := 0; k < height; k++ {
			var line render.Line
			for j, col := range wrapped {
				if j > 0 {
					line = line.Append(" "+glyphs.VBar+" ", rule)
				}
				var cell render.Line
				if k < len(col) {
					cell = col[k]
				}
				gap := max(0, sizes[j]-cell.Width())
				left := 0
				if strings.HasSuffix(align[j], ":") {
					left = gap
					if strings.HasPrefix(align[j], ":") {
						left /= 2
					}
				}
				line = line.Append(strings.Repeat(" ", left), th.Base())
				line = append(line, cell...)
				if j+1 < cols {
					line = line.Append(strings.Repeat(" ", gap-left), th.Base())
				}
			}
			out = append(out, line)
		}
		if i == 0 {
			out = append(out, render.Styled(strings.Repeat(glyphs.HBar, used+3*(cols-1)), rule))
		}
	}
	return out
}

// wrapCell wraps each line of a cell.
func wrapCell(cell []render.Line, width int) []render.Line {
	var out []render.Line
	for _, l := range cell {
		out = append(out, l.Wrap(width)...)
	}
	return out
}

// joinCell is a cell on one line.
func joinCell(cell []render.Line) render.Line {
	var out render.Line
	for i, l := range cell {
		if i > 0 && len(l) > 0 {
			out = out.Append(" ", l[0].Style)
		}
		out = out.Concat(l)
	}
	return out
}
