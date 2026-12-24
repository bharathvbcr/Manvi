package render

import (
	"slices"
	"testing"
)

func TestBufferCloneSharesNothing(t *testing.T) {
	b := NewBuffer(10, 2)
	id := b.RegisterLink("https://example.com/a")
	b.SetStringLinked(0, 0, "日e\u0301x", Plain, id)
	b.AddImage(ImagePlacement{X: 1, Y: 1, Cols: 2, Rows: 1, Data: []byte("data"), PNGData: []byte("png")})

	c := b.Clone()
	if c.W != 10 || c.H != 2 || !slices.Equal(c.cells, b.cells) || c.LinkURL(id) != "https://example.com/a" {
		t.Fatal("the clone is not a copy of the frame")
	}
	if len(c.Images()) != 1 || string(c.Images()[0].Data) != "data" || string(c.Images()[0].PNGData) != "png" {
		t.Fatalf("images = %+v", c.Images())
	}

	// Everything the painter's buffer goes through between frames.
	b.images[0].Data[0], b.images[0].PNGData[0] = 'X', 'X'
	b.Clear(Plain)
	b.RegisterLink("https://example.com/other")
	b.SetString(0, 0, "changed", Plain)
	b.AddImage(ImagePlacement{Cols: 1, Rows: 1, Data: []byte("other")})
	if c.Cell(0, 0).R != '日' || !c.Cell(1, 0).IsContinuation() || c.Cell(2, 0).Comb != "\u0301" {
		t.Fatal("drawing on the original changed the clone's cells")
	}
	if c.LinkURL(id) != "https://example.com/a" {
		t.Fatalf("the clone's link became %q", c.LinkURL(id))
	}
	if img := c.Images()[0]; string(img.Data) != "data" || string(img.PNGData) != "png" || img.X != 1 {
		t.Fatalf("the clone's image became %+v", img)
	}

	// And the other way round, interning included.
	other := c.RegisterLink("https://example.com/b")
	c.Resize(3, 1)
	if b.LinkURL(other) == "https://example.com/b" || b.W != 10 || b.Cell(0, 0).R != 'c' {
		t.Fatal("using the clone changed the original")
	}
}

func TestBufferCloneOfNothing(t *testing.T) {
	if (*Buffer)(nil).Clone() != nil {
		t.Fatal("a nil buffer cloned to something")
	}
	c := NewBuffer(0, 0).Clone()
	if c.W != 0 || c.H != 0 {
		t.Fatalf("clone is %dx%d", c.W, c.H)
	}
	c.Resize(2, 2)
	c.SetString(0, 0, "ok", Plain)
	if id := c.RegisterLink("https://example.com"); c.Cell(1, 0).R != 'k' || c.LinkURL(id) == "" {
		t.Fatal("a clone of an empty buffer cannot be drawn on")
	}
}
