package shell

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

const (
	// maxRenderBytes bounds what Render will read of a Result it did not make.
	maxRenderBytes = 1 << 20
	// maxLineCells bounds one unbroken line; the rest of it is not drawn.
	maxLineCells = 16 << 10
	// maxParams bounds the parameters read from one escape sequence.
	maxParams = 32
	tabStop   = 8
)

// Render draws a command and its answer as a terminal would show them: a prompt
// line, then the output, with SGR colour and attributes honoured and every
// other escape sequence dropped. An answer too tall for the screen shows its
// end, under a note of how many lines are above. A size outside the stage's
// bounds is clamped to them.
func Render(res Result, cols, rows int, theme tui.Theme) *render.Buffer {
	cols = min(max(cols, spec.MinCols), spec.MaxCols)
	rows = min(max(rows, spec.MinRows), spec.MaxRows)
	base := render.Style{Fg: theme.Fg, Bg: theme.Bg}
	b := render.NewBuffer(cols, rows)
	b.Clear(base)

	muted := base.Foreground(theme.FgMuted)
	prompt := &screen{cols: cols, keep: rows - 2, base: base}
	prompt.text("$ ", base.Foreground(theme.Accent).With(render.Bold))
	prompt.text(commandLine(res.Argv), base.With(render.Bold))
	prompt.flush()

	body := &screen{cols: cols, keep: rows, base: base}
	output := res.Output
	cut := res.Truncated
	if len(output) > maxRenderBytes {
		output, cut = output[:maxRenderBytes], true
	}
	body.ansi(string(output))
	if cut {
		body.flush()
		body.text("… output cut: too long to show whole", muted)
		body.flush()
	}
	if res.Exit != 0 {
		body.flush()
		body.text(fmt.Sprintf("[exit %d]", res.Exit), base.Foreground(theme.Danger))
	}
	body.flush()

	y := 0
	put := func(line []glyph) {
		x := 0
		for _, g := range line {
			x += b.SetString(x, y, g.text, g.style)
		}
		y++
	}
	for _, line := range prompt.lines {
		put(line)
	}
	lines, room := body.lines, rows-y
	if body.total > room {
		lines = lines[len(lines)-(room-1):]
		above := &screen{cols: cols, keep: 1, base: base}
		above.text(fmt.Sprintf("… %d lines above", body.total-len(lines)), muted)
		above.flush()
		put(above.lines[0])
	}
	for _, line := range lines {
		put(line)
	}
	return b
}

// commandLine is the arguments as a person would type them.
func commandLine(argv []string) string {
	words := []string{"manvi"}
	for _, a := range argv {
		if a == "" || strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:@,+") != "" {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		words = append(words, a)
	}
	// An argument holding a newline must not draw a second line of command.
	return strings.Join(strings.Fields(ui.Sanitize(strings.Join(words, " "))), " ")
}

type glyph struct {
	text  string
	width int
	style render.Style
}

// screen lays text out in rows of cols columns and remembers only the last keep
// of them, so memory does not grow with the output.
type screen struct {
	cols, keep int
	base       render.Style
	lines      [][]glyph
	total      int
	line       []glyph // the logical line being written
	at         int     // where in it the next glyph goes
}

func (s *screen) text(text string, style render.Style) {
	for text != "" {
		cluster, rest := render.NextGrapheme(text)
		text = rest
		width := render.StringWidth(cluster)
		if width <= 0 || width > s.cols || s.at >= maxLineCells {
			continue
		}
		g := glyph{text: cluster, width: width, style: style}
		if s.at < len(s.line) {
			s.line[s.at] = g
		} else {
			s.line = append(s.line, g)
		}
		s.at++
	}
}

// flush ends the logical line, wrapping it by column so nothing is lost off the
// right edge. An empty line at the start of the next one is not a row.
func (s *screen) flush() {
	if len(s.line) == 0 {
		return
	}
	s.newline()
}

func (s *screen) newline() {
	start, width := 0, 0
	for i, g := range s.line {
		if width+g.width > s.cols {
			s.row(s.line[start:i])
			start, width = i, 0
		}
		width += g.width
	}
	s.row(s.line[start:])
	s.line, s.at = s.line[:0], 0
}

func (s *screen) row(line []glyph) {
	s.total++
	s.lines = append(s.lines, slices.Clone(line))
	if len(s.lines) > s.keep {
		s.lines = s.lines[len(s.lines)-s.keep:]
	}
}

// ansi writes terminal output: text, newlines, carriage returns, tabs,
// backspaces and SGR. Everything else that could move a cursor, set a title,
// write a clipboard or reorder text is dropped.
func (s *screen) ansi(out string) {
	style := s.base
	start := 0
	plain := func(end int) {
		if end > start {
			s.text(ui.Sanitize(strings.ToValidUTF8(out[start:end], "\uFFFD")), style)
		}
	}
	for i := 0; i < len(out); {
		c := out[i]
		// The two-byte encodings of U+0080..U+009F are C1 controls.
		c1 := c == 0xc2 && i+1 < len(out) && out[i+1] >= 0x80 && out[i+1] <= 0x9f
		if c >= 0x20 && c != 0x7f && !c1 {
			_, n := utf8.DecodeRuneInString(out[i:])
			i += n
			continue
		}
		plain(i)
		switch {
		case c1:
			i += 2
		case c == '\n':
			s.newline()
			i++
		case c == '\r':
			s.at = 0
			i++
		case c == '\b':
			s.at = max(s.at-1, 0)
			i++
		case c == '\t':
			s.text(strings.Repeat(" ", tabStop-s.at%tabStop), style)
			i++
		case c == 0x1b:
			i += s.escape(out[i:], &style)
		default:
			i++
		}
		start = i
	}
	plain(len(out))
}

// escape reads one sequence starting at ESC and reports its length, which is
// always at least one. A sequence that never ends stops at its line, so it
// cannot swallow the rest of the answer.
func (s *screen) escape(seq string, style *render.Style) int {
	if len(seq) < 2 {
		return len(seq)
	}
	switch seq[1] {
	case '[':
		i := 2
		for i < len(seq) && seq[i] >= 0x20 && seq[i] <= 0x3f {
			i++
		}
		if i == len(seq) || seq[i] < 0x40 || seq[i] > 0x7e {
			return i
		}
		if seq[i] == 'm' {
			sgr(seq[2:i], style, s.base)
		}
		return i + 1
	case ']', 'P', '_', '^', 'X': // strings: up to BEL or ST
		for i := 2; i < len(seq); i++ {
			switch {
			case seq[i] == 0x07:
				return i + 1
			case seq[i] == '\n':
				return i
			case seq[i] == 0x1b && i+1 < len(seq) && seq[i+1] == '\\':
				return i + 2
			}
		}
		return len(seq)
	}
	i := 1
	for i < len(seq) && seq[i] >= 0x20 && seq[i] <= 0x2f {
		i++
	}
	if i < len(seq) && seq[i] >= 0x30 && seq[i] <= 0x7e {
		return i + 1
	}
	return i
}

// sgr applies one "select graphic rendition" parameter list. A list it cannot
// read changes nothing.
func sgr(params string, style *render.Style, base render.Style) {
	if strings.Trim(params, "0123456789;:") != "" {
		return
	}
	// An empty parameter is 0, wherever it stands. An empty colon part is not: it
	// is the colour space 38:2::r:g:b leaves out.
	var fields []string
	for param := range strings.SplitSeq(params, ";") {
		parts := strings.FieldsFunc(param, func(r rune) bool { return r == ':' })
		if len(parts) == 0 {
			parts = []string{"0"}
		}
		fields = append(fields, parts...)
	}
	if len(fields) > maxParams {
		return
	}
	codes := make([]int, len(fields))
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n > 255 {
			return
		}
		codes[i] = n
	}
	attrs := map[int]render.Attr{1: render.Bold, 2: render.Dim, 3: render.Italic, 4: render.Underline, 7: render.Reverse, 9: render.Strike}
	off := map[int]render.Attr{22: render.Bold | render.Dim, 23: render.Italic, 24: render.Underline, 27: render.Reverse, 29: render.Strike}
	for i := 0; i < len(codes); i++ {
		n := codes[i]
		switch {
		case n == 0:
			*style = base
		case attrs[n] != 0:
			*style = style.With(attrs[n])
		case off[n] != 0:
			*style = style.Without(off[n])
		case n >= 30 && n <= 37:
			style.Fg = render.ANSI(uint8(n - 30))
		case n >= 90 && n <= 97:
			style.Fg = render.ANSI(uint8(n - 90 + 8))
		case n >= 40 && n <= 47:
			style.Bg = render.ANSI(uint8(n - 40))
		case n >= 100 && n <= 107:
			style.Bg = render.ANSI(uint8(n - 100 + 8))
		case n == 39:
			style.Fg = base.Fg
		case n == 49:
			style.Bg = base.Bg
		case n == 38 || n == 48:
			var color render.Color
			switch {
			case i+2 < len(codes) && codes[i+1] == 5:
				color, i = render.Indexed(uint8(codes[i+2])), i+2
			case i+4 < len(codes) && codes[i+1] == 2:
				color, i = render.RGB(uint8(codes[i+2]), uint8(codes[i+3]), uint8(codes[i+4])), i+4
			default:
				return // what follows belongs to a colour that was not completed
			}
			if n == 38 {
				style.Fg = color
			} else {
				style.Bg = color
			}
		}
	}
}
