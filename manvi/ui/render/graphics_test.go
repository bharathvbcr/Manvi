package render

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if y < h/2 {
				img.Set(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
			} else {
				img.Set(x, y, color.RGBA{R: 0, G: 0, B: 255, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 40, G: 200, B: 80, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestEncodeKittyImageAndITerm2Image(t *testing.T) {
	pngBytes := testPNG(t, 12, 8)
	p := ImagePlacement{
		ID:        42,
		X:         3,
		Y:         2,
		Cols:      12,
		Rows:      4,
		MediaType: "image/png",
		Data:      pngBytes,
	}

	kitty := EncodeKittyImage(p)
	if !strings.HasPrefix(kitty, "\x1b_Ga=T,f=100,i=42,c=12,r=4,q=2,m=") {
		t.Fatalf("unexpected Kitty APC header: %q", kitty[:min(len(kitty), 64)])
	}
	if !strings.HasSuffix(kitty, "\x1b\\") {
		t.Fatalf("Kitty APC missing ST terminator")
	}

	// JPEG auto-converts to PNG for Kitty f=100.
	jpegPlacement := p
	jpegPlacement.MediaType = "image/jpeg"
	jpegPlacement.Data = testJPEG(t, 8, 8)
	if got := EncodeKittyImage(jpegPlacement); !strings.HasPrefix(got, "\x1b_Ga=T,f=100,") {
		t.Fatalf("expected JPEG to encode via PNG for Kitty, got %q", got)
	}

	iterm := EncodeITerm2Image(p)
	if !strings.HasPrefix(iterm, "\x1b]1337;File=inline=1;") || !strings.HasSuffix(iterm, "\x07") {
		t.Fatalf("unexpected iTerm2 OSC 1337 sequence: %q", iterm[:min(len(iterm), 64)])
	}
	if !strings.Contains(iterm, ";width=12;height=4;preserveAspectRatio=1:") {
		t.Fatalf("iTerm2 OSC 1337 missing dimensions: %q", iterm[:min(len(iterm), 96)])
	}
}

func TestRenderHalfBlockAcrossProfiles(t *testing.T) {
	pngBytes := testPNG(t, 4, 4)

	lines := DecodeAndRenderHalfBlock(pngBytes, 10, 6, TrueColor, true, RGB(0, 0, 0))
	if len(lines) != 2 {
		t.Fatalf("got %d rows for 4x4 image, want 2", len(lines))
	}
	if !strings.Contains(lines[0].Text(), "▀") {
		t.Fatalf("expected half-block rune ▀ in row 0, got %q", lines[0].Text())
	}

	// NoColor and non-Unicode return nil so metadata-only fallback renders.
	if got := DecodeAndRenderHalfBlock(pngBytes, 10, 6, NoColor, true, Default); got != nil {
		t.Fatalf("expected nil in NoColor mode, got %d lines", len(got))
	}
	if got := DecodeAndRenderHalfBlock(pngBytes, 10, 6, TrueColor, false, Default); got != nil {
		t.Fatalf("expected nil in non-Unicode mode, got %d lines", len(got))
	}
}

func TestPainterKittyPlacementAndCleanupOnScrollAndResize(t *testing.T) {
	pngBytes := testPNG(t, 8, 8)
	p := NewPainter(40, 12, TrueColor)
	p.SetGraphics(GraphicsKitty)

	// Frame 1: draw image at (2, 1).
	p.Buffer().AddImage(ImagePlacement{
		ID:        99,
		X:         2,
		Y:         1,
		Cols:      8,
		Rows:      4,
		MediaType: "image/png",
		Data:      pngBytes,
	})
	var out1 bytes.Buffer
	if err := p.Flush(&out1, Cursor{}); err != nil {
		t.Fatalf("flush 1: %v", err)
	}
	s1 := out1.String()
	if !strings.Contains(s1, "\x1b[2;3H\x1b_Ga=T,f=100,i=99,c=8,r=4,q=2,") {
		t.Fatalf("frame 1 missing positioned Kitty placement: %q", s1)
	}

	// Frame 2: idle frame with identical placement writes nothing.
	var out2 bytes.Buffer
	if err := p.Flush(&out2, Cursor{}); err != nil {
		t.Fatalf("flush 2: %v", err)
	}
	if out2.Len() != 0 {
		t.Fatalf("idle frame wrote %d bytes, want 0", out2.Len())
	}

	// Frame 3: scrolled off-screen (no images) -> must emit KittyClearAll.
	p.Buffer().ClearImages()
	var out3 bytes.Buffer
	if err := p.Flush(&out3, Cursor{}); err != nil {
		t.Fatalf("flush 3: %v", err)
	}
	if !strings.Contains(out3.String(), KittyClearAll) {
		t.Fatalf("scroll-away frame did not emit KittyClearAll: %q", out3.String())
	}

	// Frame 4: re-add image then resize -> must emit KittyClearAll on resize flush.
	p.Buffer().AddImage(ImagePlacement{
		ID:        99,
		X:         2,
		Y:         1,
		Cols:      8,
		Rows:      4,
		MediaType: "image/png",
		Data:      pngBytes,
	})
	var out4 bytes.Buffer
	_ = p.Flush(&out4, Cursor{})
	p.Resize(50, 15)
	var out5 bytes.Buffer
	if err := p.Flush(&out5, Cursor{}); err != nil {
		t.Fatalf("flush after resize: %v", err)
	}
	if !strings.Contains(out5.String(), KittyClearAll) {
		t.Fatalf("resize frame did not clear previous Kitty placements: %q", out5.String())
	}
}

func TestPainterITerm2PlacementAndStaleCellOverwrite(t *testing.T) {
	pngBytes := testPNG(t, 6, 4)
	p := NewPainter(30, 10, TrueColor)
	p.SetGraphics(GraphicsITerm2)

	p.Buffer().AddImage(ImagePlacement{
		X:         1,
		Y:         1,
		Cols:      6,
		Rows:      2,
		MediaType: "image/png",
		Data:      pngBytes,
	})
	var out1 bytes.Buffer
	if err := p.Flush(&out1, Cursor{}); err != nil {
		t.Fatalf("flush 1: %v", err)
	}
	if !strings.Contains(out1.String(), "\x1b[2;2H\x1b]1337;File=inline=1;") {
		t.Fatalf("frame 1 missing positioned iTerm2 OSC 1337: %q", out1.String())
	}

	// Removing the image dirties the old rect so cells are repainted cleanly.
	p.Buffer().ClearImages()
	var out2 bytes.Buffer
	if err := p.Flush(&out2, Cursor{}); err != nil {
		t.Fatalf("flush 2: %v", err)
	}
	if out2.Len() == 0 {
		t.Fatal("expected stale iTerm2 cells to be repainted on removal")
	}
	if strings.Contains(out2.String(), "\x1b]1337;") {
		t.Fatal("removed iTerm2 image was unexpectedly re-emitted")
	}
}
