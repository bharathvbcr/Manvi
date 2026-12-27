package export

import (
	"math"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// minContrast is the WCAG 2 ratio body text needs against its background.
const minContrast = 4.5

// chrome is what surrounds one frame: the window and padding colour, the text
// on it, the caption bar and the text on that. It is worked out here alone, so
// the still and the player cannot disagree.
type chrome struct {
	bg, text, bar, barText string
}

// chromeOf follows the frame being shown, so a tour that switches theme midway
// does not leave the old theme's window around the new screen. The surround is
// the background most of the frame's cells resolve to. On a tie the
// recording's own background wins, and otherwise the lowest colour, so the
// answer never depends on map order.
func chromeOf(pal palette, rows [][]run) chrome {
	fallback := hexColor(pal.bg)
	cells := map[string]int{}
	colors := map[string]render.Color{fallback: pal.bg}
	for _, row := range rows {
		for _, r := range row {
			look := pal.look(r.style)
			cells[look.bg] += r.w
			colors[look.bg] = render.Hex(look.bg)
		}
	}
	best := fallback
	for color, n := range cells {
		if n > cells[best] || (n == cells[best] && best != fallback && (color == fallback || color < best)) {
			best = color
		}
	}
	bg := colors[best]
	text := readable(bg, pal.fg.Blend(bg, 0.3), pal.fg)
	bar := bg.Blend(text, 0.14)
	return chrome{bg: best, text: hexColor(text), bar: hexColor(bar), barText: hexColor(readable(bar, pal.fg, text))}
}

// readable is the first wanted colour that can be read on bg, and otherwise
// black or white, whichever contrasts more. One of those two always reaches
// minContrast.
func readable(bg render.Color, wanted ...render.Color) render.Color {
	for _, c := range wanted {
		if contrast(c, bg) >= minContrast {
			return c
		}
	}
	black, white := render.RGB(0, 0, 0), render.RGB(255, 255, 255)
	if contrast(black, bg) >= contrast(white, bg) {
		return black
	}
	return white
}

// contrast is the WCAG 2 contrast ratio of two colours, from 1 to 21.
func contrast(a, b render.Color) float64 {
	x, y := luminance(a), luminance(b)
	return (max(x, y) + 0.05) / (min(x, y) + 0.05)
}

func luminance(c render.Color) float64 {
	r, g, b, _ := c.RGBA()
	linear := func(v uint8) float64 {
		s := float64(v) / 255
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*linear(r) + 0.7152*linear(g) + 0.0722*linear(b)
}
