package tui

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// testWebP is a header naming a 400×200 lossless WebP, which nothing here
// can decode.
func testWebP() []byte {
	return append([]byte("RIFF\x00\x00\x00\x00WEBPVP8L\x10\x00\x00\x00\x2f\x8f\xc1\x31\x00"), make([]byte, 40)...)
}

func grayJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func colourTheme(g render.GraphicsProtocol) Theme {
	th := Dark()
	th.Unicode, th.Profile, th.Graphics = true, render.TrueColor, g
	return th
}

func TestImageRowsAreNeverReservedAndLeftBlank(t *testing.T) {
	big, small := grayJPEG(t, 4000, 3000), grayJPEG(t, 40, 20)
	broken := bytes.Clone(makeMultimodalTestPNG(t, 40, 20))
	broken = broken[:len(broken)/2]
	for _, tc := range []struct {
		name     string
		data     []byte
		graphics render.GraphicsProtocol
		ascii    bool
		placed   bool
		reason   string
	}{
		{"12MP jpeg", big, render.GraphicsKitty, false, false, "no preview: over 8 MP"},
		{"12MP jpeg", big, render.GraphicsNone, false, false, "no preview: over 8 MP"},
		{"12MP jpeg", big, render.GraphicsITerm2, false, true, ""},
		{"webp", testWebP(), render.GraphicsKitty, false, false, "no preview: WebP"},
		{"webp", testWebP(), render.GraphicsNone, false, false, "no preview: WebP"},
		{"webp", testWebP(), render.GraphicsITerm2, false, true, ""},
		{"small jpeg without half-blocks", small, render.GraphicsKitty, true, true, ""},
		{"broken png", broken, render.GraphicsKitty, false, false, "no preview: cannot decode"},
	} {
		t.Run(tc.name+" "+tc.graphics.String(), func(t *testing.T) {
			media, w, h, err := ui.ValidateImageBytes(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			th := colourTheme(tc.graphics)
			th.Unicode = !tc.ascii
			att := ui.ImageAttachment{MediaType: media, Width: w, Height: h, Data: tc.data}
			lines, span := renderImageAttachment(att, th, 100, false)
			if (span != nil) != tc.placed {
				t.Fatalf("placed = %v, want %v; %d rows", span != nil, tc.placed, len(lines))
			}
			if span == nil && len(lines) != 1 {
				t.Errorf("%d rows reserved for a picture that is never sent", len(lines)-1)
			}
			if span != nil && tc.graphics == render.GraphicsKitty &&
				render.EncodeKittyImage(render.ImagePlacement{Cols: span.Cols, Rows: span.Rows, MediaType: media, Data: tc.data}) == "" {
				t.Error("the reserved picture cannot be sent")
			}
			head := lines[0].Text()
			if tc.reason == "" && strings.Contains(head, "no preview") || !strings.Contains(head, tc.reason) {
				t.Errorf("header %q, want the reason %q", head, tc.reason)
			}
		})
	}
}

// A Markdown image is placed where its half-blocks are drawn, streamed or not.
func TestMarkdownImagesAreNativePlacements(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "d.png"), makeMultimodalTestPNG(t, 12, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	place := func(t *testing.T, th Theme, texts ...string) []render.ImagePlacement {
		t.Helper()
		th.WorkspaceRoot = root
		a := NewApp(th, &stubHost{})
		v := a.AddSession("S1", "main")
		if v == nil {
			t.Fatal("no session")
		}
		buf := render.NewBuffer(80, 30)
		for _, text := range texts {
			v.Apply(ui.Event{Kind: ui.KindText, Text: text})
			a.Draw(buf)
		}
		for _, p := range buf.Images() {
			for y := p.Y; y < p.Y+p.Rows; y++ {
				for x := p.X; x < p.X+p.Cols; x++ {
					if r := buf.Cell(x, y).R; r != '▀' {
						t.Fatalf("placement %+v covers %q at %d,%d, not its half-blocks", p.Rect(), r, x, y)
					}
				}
			}
			if buf.Cell(p.X, p.Y-1).R == '▀' || p.X > 0 && buf.Cell(p.X-1, p.Y).R == '▀' {
				t.Fatalf("placement %+v does not start where its half-blocks do", p.Rect())
			}
		}
		return append([]render.ImagePlacement(nil), buf.Images()...)
	}
	th := colourTheme(render.GraphicsKitty)
	for name, texts := range map[string][]string{
		"whole":    {"Look: ![a](d.png)\nafter"},
		"streamed": {"Loo", "k: ![a](d.", "png)\naf", "ter\nmore"},
		"quoted":   {"> Look: ![a](d.png)\nafter"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := place(t, th, texts...); len(got) != 1 || got[0].Cols != 12 || got[0].Rows != 4 {
				t.Fatalf("%d placements, want the 12×4 picture", len(got))
			}
		})
	}
	if got := place(t, colourTheme(render.GraphicsNone), "Look: ![a](d.png)\nafter"); len(got) != 0 {
		t.Fatalf("%d placements without a graphics protocol", len(got))
	}
}

// A failed call's output is set in behind a rule, and its picture with it.
func TestFailedCallImageStartsPastTheRule(t *testing.T) {
	a := NewApp(colourTheme(render.GraphicsKitty), &stubHost{})
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("no session")
	}
	v.Apply(ui.Event{Kind: ui.KindToolResult, IsError: true, Text: "shot\nfailed", Images: []ui.ImageAttachment{
		{MediaType: "image/png", Width: 12, Height: 8, Data: makeMultimodalTestPNG(t, 12, 8)},
	}})
	for _, e := range v.Scroll.Entries() {
		e.Folded = false
	}
	buf := render.NewBuffer(80, 30)
	a.Draw(buf)
	if len(buf.Images()) != 1 {
		t.Fatalf("%d placements, want 1", len(buf.Images()))
	}
	p := buf.Images()[0]
	if l, r := buf.Cell(p.X, p.Y).R, buf.Cell(p.X+p.Cols-1, p.Y).R; l != '▀' || r != '▀' {
		t.Fatalf("placement %+v covers %q..%q, not its half-blocks", p.Rect(), l, r)
	}
}

// The dashboard's preview lays entries out at its own width, and must leave the
// transcript's placements as they were.
func TestPreviewLayoutKeepsImagePlacements(t *testing.T) {
	th := colourTheme(render.GraphicsKitty)
	data := makeMultimodalTestPNG(t, 60, 20)
	a := NewApp(th, &stubHost{})
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("no session")
	}
	v.Apply(ui.Event{Kind: ui.KindToolResult, Text: "shot", Images: []ui.ImageAttachment{
		{MediaType: "image/png", Width: 60, Height: 20, Data: data},
	}})
	buf := render.NewBuffer(80, 30)
	a.Draw(buf)
	if len(buf.Images()) != 1 {
		t.Fatalf("%d placements, want 1", len(buf.Images()))
	}
	want := buf.Images()[0].Rect()
	for _, e := range v.Scroll.Entries() {
		e.linesAt(th, 20)
	}
	a.Draw(buf)
	if len(buf.Images()) != 1 || buf.Images()[0].Rect() != want {
		t.Fatalf("placements %+v after a preview, want %+v", buf.Images(), want)
	}
}

// A notice covers the first rows of the transcript, so a picture there gives way.
func TestNoticeIsNotDrawnUnderAPicture(t *testing.T) {
	th := colourTheme(render.GraphicsITerm2)
	data := makeMultimodalTestPNG(t, 48, 28)
	a := NewApp(th, &stubHost{})
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("no session")
	}
	for range 3 {
		v.Apply(ui.Event{Kind: ui.KindToolResult, Text: "shot", Images: []ui.ImageAttachment{
			{MediaType: "image/png", Width: 48, Height: 28, Data: data},
		}})
	}
	for h := 24; h < 48; h++ {
		buf := render.NewBuffer(60, h)
		a.notice = strings.Repeat("n", 50)
		a.Draw(buf)
		for _, p := range buf.Images() {
			if p.Y == 0 {
				t.Fatalf("height %d: a picture at %+v covers the notice", h, p.Rect())
			}
		}
	}
}

// A reply seldom ends with a line break, and an image on its last line is drawn
// like any other.
func TestImageOnTheLastLineHasAPreview(t *testing.T) {
	th := unicodeDark()
	th.WorkspaceRoot = t.TempDir()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 40, 40))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(th.WorkspaceRoot, "a.png"), data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"![shot](a.png)", "  ![shot](a.png)", "Here it is, as asked: ![shot](a.png) and more"} {
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for i := range len(src) {
			e.Body.WriteString(src[i : i+1])
			e.Invalidate()
			got, want := e.Lines(th, 60), wholeLines(e, th, 60)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("after %q: %d rows, a whole render has %d", src[:i+1], len(got), len(want))
			}
			if i == len(src)-1 && len(got) < 10 {
				t.Errorf("%q: %d rows, no preview", src, len(got))
			}
		}
	}
}
