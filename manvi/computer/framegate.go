package computer

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
)

const (
	// LumaGridWidth and LumaGridHeight define the 256x160 downsampled luma grid
	// used to detect pixel changes without full-frame hashing or PNG re-encoding.
	LumaGridWidth  = 256
	LumaGridHeight = 160
	// LumaExcursionThreshold is the per-cell luma delta above which a cell is
	// considered dirty (modeled on Freefall FrameGate.swift threshold 6).
	LumaExcursionThreshold uint8 = 6
)

// LumaGrid holds a 256x160 8-bit luma sample of a sanitized frame together with
// the source frame's pixel dimensions so dirty grid cells map back to pixel
// coordinates.
type LumaGrid struct {
	Width       int
	Height      int
	FrameWidth  uint32
	FrameHeight uint32
	Cells       []uint8
}

// LumaDiff summarizes the pixel change comparison between the current frame and
// the previous baseline in a LumaGate.
type LumaDiff struct {
	Changed     bool       `json:"changed"`
	DirtyCells  int        `json:"dirty_cells"`
	MaxDelta    uint8      `json:"max_delta"`
	DirtyBounds *PixelRect `json:"dirty_bounds,omitempty"`
}

// LumaGate tracks a 256x160 luma grid across consecutive sanitized observations
// and reports whether any cell exceeded Threshold along with the pixel-space
// bounding box of dirty cells.
type LumaGate struct {
	width     int
	height    int
	threshold uint8
	hasPrev   bool
	prev      LumaGrid
}

// NewLumaGate creates a 256x160 luma-grid change gate with per-cell excursion
// threshold 6.
func NewLumaGate() *LumaGate {
	return &LumaGate{
		width:     LumaGridWidth,
		height:    LumaGridHeight,
		threshold: LumaExcursionThreshold,
	}
}

// Reset clears the retained baseline so the next frame is treated as changed.
func (g *LumaGate) Reset() {
	if g == nil {
		return
	}
	g.hasPrev = false
	g.prev = LumaGrid{}
}

// SampleLumaGrid downsamples img onto a 256x160 8-bit BT.601 luma grid.
func SampleLumaGrid(img image.Image) LumaGrid {
	return sampleLumaGridSized(img, LumaGridWidth, LumaGridHeight)
}

func sampleLumaGridSized(img image.Image, gridW, gridH int) LumaGrid {
	if img == nil || gridW <= 0 || gridH <= 0 {
		return LumaGrid{}
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return LumaGrid{}
	}
	cells := make([]uint8, gridW*gridH)
	switch m := img.(type) {
	case *image.RGBA:
		for gy := 0; gy < gridH; gy++ {
			sy := clampInt((gy*srcH+srcH/2)/gridH, 0, srcH-1)
			rowOff := sy * m.Stride
			dstRow := gy * gridW
			for gx := 0; gx < gridW; gx++ {
				sx := clampInt((gx*srcW+srcW/2)/gridW, 0, srcW-1)
				off := rowOff + sx*4
				cells[dstRow+gx] = rgbLuma(m.Pix[off], m.Pix[off+1], m.Pix[off+2])
			}
		}
	case *image.NRGBA:
		for gy := 0; gy < gridH; gy++ {
			sy := clampInt((gy*srcH+srcH/2)/gridH, 0, srcH-1)
			rowOff := sy * m.Stride
			dstRow := gy * gridW
			for gx := 0; gx < gridW; gx++ {
				sx := clampInt((gx*srcW+srcW/2)/gridW, 0, srcW-1)
				off := rowOff + sx*4
				cells[dstRow+gx] = rgbLuma(m.Pix[off], m.Pix[off+1], m.Pix[off+2])
			}
		}
	default:
		for gy := 0; gy < gridH; gy++ {
			sy := b.Min.Y + clampInt((gy*srcH+srcH/2)/gridH, 0, srcH-1)
			dstRow := gy * gridW
			for gx := 0; gx < gridW; gx++ {
				sx := b.Min.X + clampInt((gx*srcW+srcW/2)/gridW, 0, srcW-1)
				c, _ := color.RGBAModel.Convert(img.At(sx, sy)).(color.RGBA)
				cells[dstRow+gx] = rgbLuma(c.R, c.G, c.B)
			}
		}
	}
	return LumaGrid{
		Width:       gridW,
		Height:      gridH,
		FrameWidth:  pixels(srcW),
		FrameHeight: pixels(srcH),
		Cells:       cells,
	}
}

// EvaluateGrid compares grid against the gate's baseline, updating the baseline
// when the frame changes (or on first frame / geometry change).
func (g *LumaGate) EvaluateGrid(cur LumaGrid) LumaDiff {
	if g == nil || cur.Width <= 0 || cur.Height <= 0 || cur.FrameWidth == 0 || cur.FrameHeight == 0 || len(cur.Cells) != cur.Width*cur.Height {
		return LumaDiff{Changed: true}
	}
	full := &PixelRect{X: 0, Y: 0, Width: cur.FrameWidth, Height: cur.FrameHeight}
	if !g.hasPrev || g.prev.Width != cur.Width || g.prev.Height != cur.Height || g.prev.FrameWidth != cur.FrameWidth || g.prev.FrameHeight != cur.FrameHeight || len(g.prev.Cells) != len(cur.Cells) {
		g.prev = cloneLumaGrid(cur)
		g.hasPrev = true
		return LumaDiff{
			Changed:     true,
			DirtyCells:  len(cur.Cells),
			MaxDelta:    255,
			DirtyBounds: full,
		}
	}
	minGX, minGY := cur.Width, cur.Height
	maxGX, maxGY := -1, -1
	dirty := 0
	var maxDelta uint8
	for gy := 0; gy < cur.Height; gy++ {
		row := gy * cur.Width
		for gx := 0; gx < cur.Width; gx++ {
			idx := row + gx
			d := absDiffU8(cur.Cells[idx], g.prev.Cells[idx])
			if d > maxDelta {
				maxDelta = d
			}
			if d > g.threshold {
				dirty++
				if gx < minGX {
					minGX = gx
				}
				if gx > maxGX {
					maxGX = gx
				}
				if gy < minGY {
					minGY = gy
				}
				if gy > maxGY {
					maxGY = gy
				}
			}
		}
	}
	if dirty == 0 {
		return LumaDiff{
			Changed:    false,
			DirtyCells: 0,
			MaxDelta:   maxDelta,
		}
	}
	g.prev = cloneLumaGrid(cur)
	srcW := int(cur.FrameWidth)
	srcH := int(cur.FrameHeight)
	px0 := minGX * srcW / cur.Width
	py0 := minGY * srcH / cur.Height
	px1 := ((maxGX+1)*srcW + cur.Width - 1) / cur.Width
	py1 := ((maxGY+1)*srcH + cur.Height - 1) / cur.Height
	if px1 > srcW {
		px1 = srcW
	}
	if py1 > srcH {
		py1 = srcH
	}
	if px1 <= px0 {
		px1 = min(px0+1, srcW)
	}
	if py1 <= py0 {
		py1 = min(py0+1, srcH)
	}
	return LumaDiff{
		Changed:    true,
		DirtyCells: dirty,
		MaxDelta:   maxDelta,
		DirtyBounds: &PixelRect{
			X:      pixels(px0),
			Y:      pixels(py0),
			Width:  pixels(px1 - px0),
			Height: pixels(py1 - py0),
		},
	}
}

// EvaluateImage downsamples img onto the gate's luma grid and evaluates pixel
// excursions against the previous baseline.
func (g *LumaGate) EvaluateImage(img image.Image) LumaDiff {
	if g == nil {
		return LumaDiff{Changed: true}
	}
	return g.EvaluateGrid(sampleLumaGridSized(img, g.width, g.height))
}

// EvaluatePNG decodes pngBytes and evaluates them against the gate's baseline.
func (g *LumaGate) EvaluatePNG(pngBytes []byte) (LumaDiff, error) {
	if len(pngBytes) == 0 {
		return LumaDiff{Changed: true}, errors.New("empty png payload")
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return LumaDiff{Changed: true}, err
	}
	return g.EvaluateImage(img), nil
}

// EvaluateObservation decodes a sanitized observation's PNG screenshot and
// evaluates it against the gate's baseline.
func (g *LumaGate) EvaluateObservation(o Observation) (LumaDiff, error) {
	if o.Screenshot == nil || o.Screenshot.Base64 == "" {
		return LumaDiff{Changed: true}, errors.New("observation screenshot is empty")
	}
	raw, err := base64.StdEncoding.DecodeString(o.Screenshot.Base64)
	if err != nil {
		return LumaDiff{Changed: true}, err
	}
	return g.EvaluatePNG(raw)
}

// RectsOverlap reports whether two pixel rectangles have a non-empty intersection.
func RectsOverlap(a, b PixelRect) bool {
	if a.Width == 0 || a.Height == 0 || b.Width == 0 || b.Height == 0 {
		return false
	}
	ax1 := uint64(a.X) + uint64(a.Width)
	ay1 := uint64(a.Y) + uint64(a.Height)
	bx1 := uint64(b.X) + uint64(b.Width)
	by1 := uint64(b.Y) + uint64(b.Height)
	return uint64(a.X) < bx1 && uint64(b.X) < ax1 && uint64(a.Y) < by1 && uint64(b.Y) < ay1
}

func cloneLumaGrid(g LumaGrid) LumaGrid {
	cp := g
	cp.Cells = append([]uint8(nil), g.Cells...)
	return cp
}

func rgbLuma(r, g, b uint8) uint8 {
	return uint8((77*uint32(r) + 150*uint32(g) + 29*uint32(b)) >> 8 & 0xff)
}

// pixels is a length or coordinate inside an image, which is never negative.
func pixels(n int) uint32 {
	if n < 0 || n > math.MaxInt32 {
		return 0
	}
	return uint32(n)
}

func absDiffU8(a, b uint8) uint8 {
	if a >= b {
		return a - b
	}
	return b - a
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
