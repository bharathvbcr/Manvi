package export

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// The cell box every picture is laid out on, in pixels.
const (
	cellW    = 10
	cellH    = 20
	fontSize = 16
	baseline = 15
)

const fontStack = "ui-monospace,'SF Mono',Menlo,Consolas,'DejaVu Sans Mono',monospace"

// The attributes a resolved style still carries. Reverse and Dim are already
// folded into its two colours.
const (
	flagBold = 1 << iota
	flagItalic
	flagUnderline
	flagStrike
)

// The colours used when the recording's theme leaves its own at the terminal's
// default, which a picture has no terminal to ask.
var (
	fallbackBg = render.RGB(0x10, 0x14, 0x18)
	fallbackFg = render.RGB(0xd8, 0xde, 0xe9)
)

const dimBlend = 0.45

// palette resolves cell styles to concrete colours.
type palette struct{ fg, bg render.Color }

func paletteOf(rec spec.Recording) palette {
	p := palette{fg: rec.Foreground, bg: rec.Background}
	if p.fg.IsDefault() {
		p.fg = fallbackFg
	}
	if p.bg.IsDefault() {
		p.bg = fallbackBg
	}
	return p
}

// look is a style as a picture needs it.
type look struct {
	fg, bg string
	flags  int
}

func (p palette) look(s render.Style) look {
	fg, bg := s.Fg, s.Bg
	if fg.IsDefault() {
		fg = p.fg
	}
	if bg.IsDefault() {
		bg = p.bg
	}
	if s.Has(render.Reverse) {
		fg, bg = bg, fg
	}
	if s.Has(render.Dim) {
		fg = fg.Blend(bg, dimBlend)
	}
	l := look{fg: hexColor(fg), bg: hexColor(bg)}
	for _, a := range []struct {
		attr render.Attr
		flag int
	}{{render.Bold, flagBold}, {render.Italic, flagItalic}, {render.Underline, flagUnderline}, {render.Strike, flagStrike}} {
		if s.Has(a.attr) {
			l.flags |= a.flag
		}
	}
	return l
}

func hexColor(c render.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

// glyph is one cell's text and how many columns it covers.
type glyph struct {
	x, w int
	text string
}

// run is a stretch of one row drawn in one style.
type run struct {
	style  render.Style
	x, w   int
	glyphs []glyph
}

// plain reports whether every glyph is one code point in one column, so the run
// can be carried as a single string.
func (r run) plain() bool {
	for _, g := range r.glyphs {
		if g.w != 1 || len([]rune(g.text)) != 1 {
			return false
		}
	}
	return true
}

func (r run) text() string {
	var b strings.Builder
	for _, g := range r.glyphs {
		b.WriteString(g.text)
	}
	return b.String()
}

// rowRuns splits a row into runs of equal style that cover every column.
func rowRuns(b *render.Buffer, y int) []run {
	runs := make([]run, 0, 1)
	for x := 0; x < b.W; {
		c := b.Cell(x, y)
		g := glyph{x: x, w: 1, text: " "}
		// A continuation with no wide rune before it has nothing to continue,
		// and is shown as the blank it looks like.
		if !c.IsContinuation() {
			g.text = label(string(c.R) + c.Comb)
			if g.text == "" {
				g.text = " "
			}
			if x+1 < b.W && b.Cell(x+1, y).IsContinuation() {
				g.w = 2
			}
		}
		if n := len(runs); n == 0 || !runs[n-1].style.Equal(c.Style) {
			runs = append(runs, run{style: c.Style, x: x})
		}
		last := &runs[len(runs)-1]
		last.glyphs = append(last.glyphs, g)
		last.w += g.w
		x += g.w
	}
	return runs
}
