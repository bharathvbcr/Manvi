package render

import (
	"bytes"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
)

// ImageCellSize computes bounded (cols, rows) in terminal cells for an image
// of pixel size (imgW, imgH), assuming each terminal cell has a 1:2 width-to-
// height aspect ratio (2 vertical pixels per half-block cell).
func ImageCellSize(imgW, imgH, maxCols, maxRows int) (cols, rows int) {
	if imgW <= 0 || imgH <= 0 || maxCols <= 0 || maxRows <= 0 {
		return 0, 0
	}
	// Each cell covers 1 horizontal sample and 2 vertical samples.
	// Start from natural pixel fit, clamped to maxCols and maxRows.
	cols = imgW
	rows = (imgH + 1) / 2
	if cols > maxCols {
		rows = max(1, (imgH*maxCols+imgW)/(2*imgW))
		cols = maxCols
	}
	if rows > maxRows {
		cols = max(1, (imgW*maxRows*2+imgH/2)/imgH)
		if cols > maxCols {
			cols = maxCols
		}
		rows = maxRows
	}
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	return cols, rows
}

// DecodeAndRenderHalfBlock decodes raw PNG/JPEG/GIF bytes and renders them into
// half-block (`▀`) styled lines bounded by maxCols x maxRows. Returns nil when
// profile is NoColor, unicode is false, or the bytes cannot be decoded.
func DecodeAndRenderHalfBlock(data []byte, maxCols, maxRows int, profile Profile, unicode bool, bg Color) []Line {
	if profile == NoColor || !unicode || len(data) == 0 || maxCols <= 0 || maxRows <= 0 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return RenderHalfBlock(img, maxCols, maxRows, profile, unicode, bg)
}

// RenderHalfBlock renders img into a slice of styled Lines using Unicode upper
// half-block characters (`▀`, U+2580) where Fg carries the top pixel color and
// Bg carries the bottom pixel color. Colors are authored as 24-bit RGB and
// automatically reduced by Painter to TrueColor, ANSI256, or ANSI16.
//
// In NoColor mode or non-Unicode locales, RenderHalfBlock returns nil so the
// caller displays the foldable metadata header alone without broken glyphs or
// SGR color codes.
func RenderHalfBlock(img image.Image, maxCols, maxRows int, profile Profile, unicode bool, bg Color) []Line {
	if img == nil || profile == NoColor || !unicode || maxCols <= 0 || maxRows <= 0 {
		return nil
	}
	bounds := img.Bounds()
	imgW, imgH := bounds.Dx(), bounds.Dy()
	if imgW <= 0 || imgH <= 0 {
		return nil
	}
	cols, rows := ImageCellSize(imgW, imgH, maxCols, maxRows)
	if cols <= 0 || rows <= 0 {
		return nil
	}

	bgR, bgG, bgB := colorRGBOrDefault(bg)
	pixH := rows * 2
	out := make([]Line, rows)

	for ry := 0; ry < rows; ry++ {
		var line Line
		topPY := ry * 2
		botPY := ry*2 + 1
		var runStyle Style
		runLen := 0
		flush := func() {
			if runLen == 0 {
				return
			}
			buf := make([]byte, 0, runLen*3)
			for i := 0; i < runLen; i++ {
				buf = append(buf, "\u2580"...)
			}
			line = append(line, Span{Text: string(buf), Style: runStyle})
			runLen = 0
		}

		for cx := 0; cx < cols; cx++ {
			topCol := sampleBoxColor(img, bounds, cx, topPY, cols, pixH, bgR, bgG, bgB)
			botCol := sampleBoxColor(img, bounds, cx, botPY, cols, pixH, bgR, bgG, bgB)
			st := Style{Fg: topCol, Bg: botCol}
			if runLen > 0 && st.Equal(runStyle) {
				runLen++
			} else {
				flush()
				runStyle = st
				runLen = 1
			}
		}
		flush()
		out[ry] = line
	}
	return out
}

func colorRGBOrDefault(c Color) (uint8, uint8, uint8) {
	if c.kind == kindRGB {
		return c.r, c.g, c.b
	}
	return 0, 0, 0
}

// sampleBoxColor averages the source pixels mapping onto destination sample
// (dx, dy) in a (dstW x dstH) grid and alpha-composites over (bgR, bgG, bgB).
func sampleBoxColor(img image.Image, bounds image.Rectangle, dx, dy, dstW, dstH int, bgR, bgG, bgB uint8) Color {
	srcW, srcH := bounds.Dx(), bounds.Dy()
	x0 := bounds.Min.X + (dx*srcW)/dstW
	x1 := bounds.Min.X + ((dx+1)*srcW)/dstW
	if x1 <= x0 {
		x1 = x0 + 1
	}
	if x1 > bounds.Max.X {
		x1 = bounds.Max.X
	}
	y0 := bounds.Min.Y + (dy*srcH)/dstH
	y1 := bounds.Min.Y + ((dy+1)*srcH)/dstH
	if y1 <= y0 {
		y1 = y0 + 1
	}
	if y1 > bounds.Max.Y {
		y1 = bounds.Max.Y
	}

	// Step by stride when downsampling very large images so frame layout stays fast.
	stepX := max(1, (x1-x0)/4)
	stepY := max(1, (y1-y0)/4)

	var sumR, sumG, sumB, count uint64
	for y := y0; y < y1; y += stepY {
		for x := x0; x < x1; x += stepX {
			r, g, b, a := rgba8(img.At(x, y))
			if a < 255 {
				alpha := uint64(a)
				inv := 255 - alpha
				r = clampUint8((uint64(r)*alpha + uint64(bgR)*inv) / 255)
				g = clampUint8((uint64(g)*alpha + uint64(bgG)*inv) / 255)
				b = clampUint8((uint64(b)*alpha + uint64(bgB)*inv) / 255)
			}
			sumR += uint64(r)
			sumG += uint64(g)
			sumB += uint64(b)
			count++
		}
	}
	if count == 0 {
		return RGB(bgR, bgG, bgB)
	}
	return RGB(clampUint8(sumR/count), clampUint8(sumG/count), clampUint8(sumB/count))
}

func clampUint8(v uint64) uint8 {
	if v > 255 {
		return 255
	}
	return byte(v)
}

func rgba8(c color.Color) (r, g, b, a uint8) {
	r16, g16, b16, a16 := c.RGBA()
	if a16 == 0 {
		return 0, 0, 0, 0
	}
	if a16 == 0xffff {
		return clampUint8(uint64(r16 >> 8)), clampUint8(uint64(g16 >> 8)), clampUint8(uint64(b16 >> 8)), 255
	}
	// Un-premultiply so alpha compositing over terminal bg is accurate.
	a = clampUint8(uint64(a16 >> 8))
	r = clampUint8(uint64((r16 * 0xff) / a16))
	g = clampUint8(uint64((g16 * 0xff) / a16))
	b = clampUint8(uint64((b16 * 0xff) / a16))
	return r, g, b, a
}
