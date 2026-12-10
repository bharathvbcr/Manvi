package render

import "testing"

func TestBufferHighlightFallbackAndBlend(t *testing.T) {
	t.Run("default tint applies fallback attr", func(t *testing.T) {
		b := NewBuffer(10, 2)
		b.SetString(0, 0, "hello", Style{Fg: Default, Bg: Default, Attrs: Bold})
		b.Highlight(Rect{X: 0, Y: 0, W: 5, H: 1}, Default, 0.5, Reverse)
		for x := range 5 {
			c := b.Cell(x, 0)
			if c.Style.Attrs&Reverse == 0 {
				t.Fatalf("cell %d missing Reverse fallback attr: %+v", x, c.Style)
			}
			if c.Style.Attrs&Bold == 0 {
				t.Fatalf("cell %d lost existing Bold attr: %+v", x, c.Style)
			}
			if !c.Style.Bg.IsDefault() {
				t.Fatalf("cell %d unexpectedly got non-default bg: %+v", x, c.Style.Bg)
			}
		}
	})

	t.Run("default tint overrides even non-default cell bg with fallback", func(t *testing.T) {
		b := NewBuffer(6, 1)
		bg := Hex("#0d1117")
		b.SetString(0, 0, "match", Style{Fg: Hex("#e6edf3"), Bg: bg})
		b.Highlight(Rect{X: 0, Y: 0, W: 5, H: 1}, Default, 0.3, Underline)
		c := b.Cell(0, 0)
		if c.Style.Attrs&Underline == 0 {
			t.Fatalf("expected Underline fallback when tint is Default, got %+v", c.Style)
		}
		if c.Style.Bg != bg {
			t.Fatalf("expected cell bg unchanged when tint is Default, got %+v", c.Style.Bg)
		}
	})

	t.Run("non-default tint blends background without fallback attr", func(t *testing.T) {
		b := NewBuffer(6, 1)
		bg := Hex("#0d1117")
		tint := Hex("#3f0d18")
		b.SetString(0, 0, "match", Style{Fg: Hex("#e6edf3"), Bg: bg})
		b.Highlight(Rect{X: 0, Y: 0, W: 5, H: 1}, tint, 0.5, Reverse)
		c := b.Cell(0, 0)
		if c.Style.Attrs&Reverse != 0 {
			t.Fatalf("did not expect fallback Reverse attr when blending real colours: %+v", c.Style)
		}
		if want := bg.Blend(tint, 0.5); c.Style.Bg != want {
			t.Fatalf("got blended bg %+v, want %+v", c.Style.Bg, want)
		}
	})
}

func TestColorLuminanceAndContrast(t *testing.T) {
	if _, ok := Default.Luminance(); ok {
		t.Fatal("Default colour must report ok=false for Luminance")
	}
	if _, ok := ContrastRatio(Default, Hex("#ffffff")); ok {
		t.Fatal("ContrastRatio with Default must report ok=false")
	}
	whiteLum, ok := Hex("#ffffff").Luminance()
	if !ok || whiteLum < 0.99 || whiteLum > 1.01 {
		t.Fatalf("white luminance = %v (ok=%v), want ~1.0", whiteLum, ok)
	}
	blackLum, ok := Hex("#000000").Luminance()
	if !ok || blackLum != 0 {
		t.Fatalf("black luminance = %v (ok=%v), want 0", blackLum, ok)
	}
	ratio, ok := ContrastRatio(Hex("#ffffff"), Hex("#000000"))
	if !ok || ratio < 20.9 || ratio > 21.1 {
		t.Fatalf("black/white contrast = %v (ok=%v), want 21", ratio, ok)
	}
}
