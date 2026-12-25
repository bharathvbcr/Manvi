package export

import (
	"encoding/xml"
	"fmt"
	"io"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
)

// SVGOptions changes what surrounds the screen in a still. The zero value draws
// window chrome titled with the tour's title, and the frame's caption.
type SVGOptions struct {
	Title     string
	NoChrome  bool
	NoCaption bool
}

const (
	titleBarH   = 32
	captionBarH = 36
	padding     = 12
)

func escapeXML(s string) string {
	var b strings.Builder
	// EscapeText only fails when its writer does, and a Builder never does.
	if err := xml.EscapeText(&b, []byte(label(s))); err != nil {
		return ""
	}
	return b.String()
}

// SVG writes one frame as a standalone still.
func SVG(w io.Writer, rec spec.Recording, frame int, opts SVGOptions) error {
	if err := Check(rec); err != nil {
		return err
	}
	if frame < 0 || frame >= len(rec.Frames) {
		return fmt.Errorf("export: svg: no frame %d, the recording has %d", frame, len(rec.Frames))
	}
	f := rec.Frames[frame]
	buf := f.Buffer
	pal := paletteOf(rec)
	title := opts.Title
	if title == "" {
		title = rec.Tour.Title
	}
	caption := ""
	if !opts.NoCaption {
		caption = label(f.Caption)
	}

	left, top := padding, padding
	if !opts.NoChrome {
		top += titleBarH
	}
	screenW, screenH := buf.W*cellW, buf.H*cellH
	width, height := screenW+2*padding, top+screenH+padding
	if caption != "" {
		height += captionBarH
	}

	rows := make([][]run, buf.H)
	for y := range buf.H {
		rows[y] = rowRuns(buf, y)
	}
	around := chromeOf(pal, rows)

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" role="img" font-family="%s" font-size="%d">`,
		width, height, width, height, fontStack, fontSize)
	fmt.Fprintf(&b, `<title>%s</title>`, escapeXML(title))
	radius := 10
	if opts.NoChrome {
		radius = 0
	}
	fmt.Fprintf(&b, `<rect class="window" width="%d" height="%d" rx="%d" fill="%s"/>`, width, height, radius, around.bg)
	if !opts.NoChrome {
		for i, dot := range []string{"#ff5f57", "#febc2e", "#28c840"} {
			fmt.Fprintf(&b, `<circle cx="%d" cy="18" r="6" fill="%s"/>`, 20+i*20, dot)
		}
		fmt.Fprintf(&b, `<text class="title" x="%d" y="23" text-anchor="middle" font-size="13" fill="%s">%s</text>`,
			width/2, around.text, escapeXML(title))
	}

	fmt.Fprintf(&b, `<g transform="translate(%d %d)">`, left, top)
	// Backgrounds go first, all of them, so a wide or italic glyph is never cut
	// by the row drawn after it.
	for y := range buf.H {
		start, end, color := 0, 0, ""
		flush := func() {
			if color != "" && color != around.bg {
				fmt.Fprintf(&b, `<rect class="bg" x="%d" y="%d" width="%d" height="%d" fill="%s" shape-rendering="crispEdges"/>`,
					start*cellW, y*cellH, (end-start)*cellW, cellH, color)
			}
		}
		for _, r := range rows[y] {
			bg := pal.look(r.style).bg
			if bg != color {
				flush()
				start, color = r.x, bg
			}
			end = r.x + r.w
		}
		flush()
	}
	for y := range buf.H {
		for _, r := range rows[y] {
			writeRun(&b, pal.look(r.style), r, y)
		}
	}
	for _, img := range buf.Images() {
		x, y, iw, ih := img.X*cellW, img.Y*cellH, img.Cols*cellW, img.Rows*cellH
		fmt.Fprintf(&b, `<rect class="image" x="%d" y="%d" width="%d" height="%d" fill="%s" stroke="%s" stroke-dasharray="4 3"/>`,
			x, y, iw, ih, around.bg, around.text)
		fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="middle" fill="%s">%s</text>`,
			x+iw/2, y+ih/2+5, around.text, escapeXML("image "+img.MediaType))
	}
	if c := f.Cursor; c.Visible && c.X >= 0 && c.Y >= 0 && c.X < buf.W && c.Y < buf.H {
		fmt.Fprintf(&b, `<rect class="cursor" x="%d" y="%d" width="%d" height="%d" fill="%s" fill-opacity="0.55"/>`,
			c.X*cellW, c.Y*cellH, cellW, cellH, around.text)
	}
	b.WriteString(`</g>`)
	if caption != "" {
		y := top + screenH + padding/2
		fmt.Fprintf(&b, `<rect class="bar" x="%d" y="%d" width="%d" height="%d" rx="6" fill="%s"/>`,
			padding, y, screenW, captionBarH-4, around.bar)
		fmt.Fprintf(&b, `<text class="caption" x="%d" y="%d" text-anchor="middle" fill="%s">%s</text>`,
			width/2, y+21, around.barText, escapeXML(caption))
	}
	b.WriteString("</svg>\n")

	out := &limited{w: w}
	if _, err := io.WriteString(out, b.String()); err != nil {
		return fmt.Errorf("export: svg: %w", err)
	}
	return nil
}

// writeRun draws one run's characters. Narrow ASCII is grouped and stretched to
// exactly its columns; anything else is placed on its own cell, so a fallback
// font cannot push what follows out of line.
func writeRun(b *strings.Builder, l look, r run, y int) {
	attrs := fmt.Sprintf(` fill="%s"`, l.fg)
	if l.flags&flagBold != 0 {
		attrs += ` font-weight="bold"`
	}
	if l.flags&flagItalic != 0 {
		attrs += ` font-style="italic"`
	}
	var group strings.Builder
	start, n := 0, 0
	flush := func() {
		text := strings.TrimRight(group.String(), " ")
		if text != "" {
			fmt.Fprintf(b, `<text x="%d" y="%d" textLength="%d" lengthAdjust="spacingAndGlyphs" xml:space="preserve"%s>%s</text>`,
				start*cellW, y*cellH+baseline, len(text)*cellW, attrs, escapeXML(text))
		}
		group.Reset()
		n = 0
	}
	for _, g := range r.glyphs {
		if len(g.text) == 1 && g.w == 1 {
			if n == 0 {
				if g.text == " " {
					continue
				}
				start = g.x
			}
			group.WriteString(g.text)
			n++
			continue
		}
		flush()
		runes := []rune(g.text)
		if shapes, ok := shapesFor(runes[0]); ok && len(runes) == 1 {
			for _, s := range shapes {
				paint := fmt.Sprintf(`fill="%s"`, l.fg)
				if s.Width != 0 {
					paint = fmt.Sprintf(`fill="none" stroke="%s" stroke-width="%s"`, l.fg, num(s.Width))
				}
				if s.Alpha != 0 {
					paint += fmt.Sprintf(` fill-opacity="%s"`, num(s.Alpha))
				}
				fmt.Fprintf(b, `<path transform="translate(%d %d)" d="%s" %s/>`, g.x*cellW, y*cellH, s.D, paint)
			}
			continue
		}
		fmt.Fprintf(b, `<text x="%d" y="%d" text-anchor="middle"%s>%s</text>`,
			g.x*cellW+g.w*cellW/2, y*cellH+baseline, attrs, escapeXML(g.text))
	}
	flush()
	line := func(at int) {
		fmt.Fprintf(b, `<rect class="rule" x="%d" y="%d" width="%d" height="1" fill="%s"/>`, r.x*cellW, y*cellH+at, r.w*cellW, l.fg)
	}
	if l.flags&flagUnderline != 0 {
		line(baseline + 2)
	}
	if l.flags&flagStrike != 0 {
		line(cellH / 2)
	}
}
