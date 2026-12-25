package render

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"
)

func flushFrame(t *testing.T, p *Painter) string {
	t.Helper()
	var out bytes.Buffer
	if err := p.Flush(&out, Cursor{}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// noisePNG is a PNG that does not compress, so its size on the wire shows.
func noisePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	x := uint32(1)
	for i := range m.Pix {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		m.Pix[i] = byte(x >> 24)
	}
	var enc bytes.Buffer
	if err := png.Encode(&enc, m); err != nil {
		t.Fatal(err)
	}
	return enc.Bytes()
}

// In iTerm2 a cell written over a picture replaces that part of it, so a tint
// on the half-blocks kept underneath must not be written.
func TestITerm2ImageSurvivesRepaintOfCellsUnderIt(t *testing.T) {
	data := testPNG(t, 8, 8)
	p := NewPainter(20, 6, TrueColor)
	p.SetGraphics(GraphicsITerm2)
	draw := func(x int, bg Color) string {
		b := p.Buffer()
		b.Fill(Rect{W: 20, H: 6}, ' ', Style{Bg: bg})
		b.ClearImages()
		b.SetString(0, 1, "ab", Style{Fg: RGB(9, 9, 9), Bg: bg})
		b.SetString(2, 1, "▀▀▀▀", Style{Fg: RGB(9, 9, 9), Bg: bg})
		b.SetString(6, 1, "cd", Style{Fg: RGB(9, 9, 9), Bg: bg})
		b.AddImage(ImagePlacement{X: x, Y: 1, Cols: 4, Rows: 1, MediaType: "image/png", Data: data})
		return flushFrame(t, p)
	}
	draw(2, RGB(1, 1, 1))
	second := draw(2, RGB(60, 60, 90)) // the selection band tinting the entry
	if strings.Contains(second, "▀") {
		t.Fatalf("frame 2 writes text over the picture: %q", second)
	}
	if !strings.Contains(second, "ab") || !strings.Contains(second, "cd") {
		t.Fatalf("frame 2 does not repaint the cells beside the picture: %q", second)
	}
	// Moved, the cells that were skipped are drawn as they are now.
	third := draw(8, RGB(60, 60, 90))
	if !strings.Contains(third, "▀▀▀▀") || !strings.Contains(third, "\x1b]1337;File=") {
		t.Fatalf("frame 3 leaves the old picture or drops the new one: %q", third)
	}
}

// Erase-to-end-of-line would wipe a picture standing on blank cells.
func TestITerm2EraseDoesNotCrossAnImage(t *testing.T) {
	p := NewPainter(40, 4, TrueColor)
	p.SetGraphics(GraphicsITerm2)
	draw := func(bg Color) string {
		b := p.Buffer()
		b.Fill(Rect{W: 40, H: 4}, ' ', Style{Bg: bg})
		b.ClearImages()
		b.AddImage(ImagePlacement{X: 20, Y: 1, Cols: 4, Rows: 1, MediaType: "image/webp", Data: []byte("webp")})
		return flushFrame(t, p)
	}
	draw(RGB(1, 1, 1))
	second := draw(RGB(60, 60, 90))
	if strings.Contains(second, "\x1b[2;1H\x1b[K") {
		t.Fatalf("the erase of row 2 runs through the picture: %q", second)
	}
	if n := strings.Count(second, "\x1b[K"); n != 4 {
		t.Fatalf("%d erases, want one for each plain row and one right of the picture: %q", n, second)
	}
}

func TestKittyMoveDoesNotResendPixels(t *testing.T) {
	data := noisePNG(t, 600, 400)
	p := NewPainter(80, 40, TrueColor)
	p.SetGraphics(GraphicsKitty)
	frame := func(ys ...int) string {
		p.Buffer().ClearImages()
		for _, y := range ys {
			p.Buffer().AddImage(ImagePlacement{X: 2, Y: y, Cols: 40, Rows: 12, MediaType: "image/png", Data: data})
		}
		return flushFrame(t, p)
	}
	first := frame(5)
	moved := frame(6)
	if len(moved) > len(first)/10 {
		t.Fatalf("PNG %d bytes: first frame %d bytes, moving it one row sent %d bytes", len(data), len(first), len(moved))
	}
	if !strings.Contains(moved, "\x1b_Ga=d,d=a,q=2\x1b\\") || !strings.Contains(moved, "\x1b[7;3H\x1b_Ga=p,i=") {
		t.Fatalf("the picture is not taken down and placed again: %q", moved)
	}
	if strings.Contains(moved, KittyClearAll) {
		t.Fatalf("the pixels are freed and then referred to: %q", moved)
	}
	// Twice on one screen is one transmission and two placements.
	if twice := frame(1, 20); strings.Count(twice, "a=p,") != 2 || strings.Contains(twice, "a=T") {
		t.Fatalf("two copies of a sent picture: %d bytes", len(twice))
	}
	// Whatever frees the pixels makes the next placement send them.
	frame()
	if back := frame(5); !strings.Contains(back, "a=T") {
		t.Fatal("a picture that came back after a clear was placed without its pixels")
	}
	p.Invalidate()
	if again := frame(5); !strings.Contains(again, KittyClearAll) || !strings.Contains(again, "a=T") {
		t.Fatal("a full repaint did not clear and send the picture")
	}
	if err := p.ClearImages(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if again := frame(5); !strings.Contains(again, "a=T") {
		t.Fatal("a picture was placed without its pixels after ClearImages")
	}
}

// Pixels the terminal holds are bounded, though a picture never leaves screen.
func TestKittyFreesPicturesScrolledPast(t *testing.T) {
	p := NewPainter(20, 10, TrueColor)
	p.SetGraphics(GraphicsKitty)
	held, most := 0, 0
	for i := range 40 {
		p.Buffer().ClearImages()
		for y := range 2 {
			p.Buffer().AddImage(ImagePlacement{ID: uint32(i + y + 1), Y: y, Cols: 1, Rows: 1, MediaType: "image/png", Data: testPNG(t, 1, 2)}) //nolint:gosec // small test counters
		}
		out := flushFrame(t, p)
		if strings.Contains(out, KittyClearAll) {
			held = 0
		}
		held += strings.Count(out, "a=T")
		most = max(most, held)
	}
	if most > maxKittySent {
		t.Fatalf("the terminal is left holding %d pictures, want at most %d", most, maxKittySent)
	}
	if held == 0 {
		t.Fatal("no picture was sent")
	}
}
