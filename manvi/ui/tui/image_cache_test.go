package tui

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// imageWork counts the files read and pictures decoded while a test draws.
type imageWork struct{ loads, decodes int }

func countImageWork(t *testing.T) *imageWork {
	t.Helper()
	n := &imageWork{}
	load, decode := loadWorkspaceImage, decodeHalfRows
	t.Cleanup(func() { loadWorkspaceImage, decodeHalfRows = load, decode })
	loadWorkspaceImage = func(parent *os.Root, leaf, source string) (ui.ImageAttachment, error) {
		n.loads++
		return load(parent, leaf, source)
	}
	decodeHalfRows = func(data []byte, cols, rows int, p render.Profile, unicode bool, bg render.Color) []render.Line {
		n.decodes++
		return decode(data, cols, rows, p, unicode, bg)
	}
	return n
}

// take returns the counts and starts again from none.
func (n *imageWork) take() imageWork {
	was := *n
	*n = imageWork{}
	return was
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Text that follows a picture on its line must not read and decode it again
// for every frame, and neither must a thought that names one.
func TestTextAfterAnImageDoesNotDecodeItEachFrame(t *testing.T) {
	for name, kind := range map[string]ui.Kind{"reply": ui.KindText, "thought": ui.KindReasoning} {
		for _, graphics := range []render.GraphicsProtocol{render.GraphicsNone, render.GraphicsKitty} {
			t.Run(name+" "+graphics.String(), func(t *testing.T) {
				th := colourTheme(graphics)
				th.WorkspaceRoot = t.TempDir()
				writeFile(t, filepath.Join(th.WorkspaceRoot, "a.png"), makeMultimodalTestPNG(t, 60, 40))
				writeFile(t, filepath.Join(th.WorkspaceRoot, "b.png"), makeMultimodalTestPNG(t, 40, 20))
				a := NewApp(th, &stubHost{})
				v := a.AddSession("S1", "main")
				if v == nil {
					t.Fatal("no session")
				}
				if kind == ui.KindReasoning {
					v.Inspector.Open = true
				}
				n := countImageWork(t)
				buf := render.NewBuffer(160, 40)
				v.Apply(ui.Event{Kind: kind, Text: "The pages: ![one](a.png) and ![two](b.png) "})
				a.Draw(buf)
				if got := n.take(); got.loads != 2 || got.decodes < 2 {
					t.Fatalf("the first frame did %+v, want both files read and drawn", got)
				}
				for range 20 {
					v.Apply(ui.Event{Kind: kind, Text: "and the header lines up "})
					a.Draw(buf)
				}
				if got := n.take(); got != (imageWork{}) {
					t.Errorf("20 frames of text after two pictures did %+v", got)
				}
			})
		}
	}
}

// A kept picture is drawn again when its file, the width, the theme or the
// graphics protocol is another, and only then.
func TestAKeptImageIsDroppedWhenItIsAnother(t *testing.T) {
	th := colourTheme(render.GraphicsNone)
	th.WorkspaceRoot = t.TempDir()
	path := filepath.Join(th.WorkspaceRoot, "a.png")
	writeFile(t, path, makeMultimodalTestPNG(t, 60, 40))
	n := countImageWork(t)
	e := &Entry{Event: ui.Event{Kind: ui.KindText}}
	e.Body.WriteString("![a](a.png) ")
	draw := func(what string, th Theme, width int, want imageWork) {
		t.Helper()
		for i := range 3 {
			e.Body.WriteString("word ")
			e.Invalidate()
			got := e.Lines(th, width)
			if i > 0 {
				want = imageWork{}
			}
			if did := n.take(); did != want {
				t.Errorf("%s, frame %d: did %+v, want %+v", what, i+1, did, want)
			}
			if whole := wholeLines(e, th, width); !reflect.DeepEqual(got, whole) {
				t.Errorf("%s, frame %d: not the rows of a whole render", what, i+1)
			}
			n.take()
		}
	}
	draw("first", th, 100, imageWork{1, 1})
	draw("wider, the picture no larger", th, 120, imageWork{})
	draw("narrow", th, 30, imageWork{0, 1})

	kitty := th
	kitty.Graphics = render.GraphicsKitty
	draw("kitty", kitty, 100, imageWork{0, 1})
	light := Light()
	light.Unicode, light.Profile, light.WorkspaceRoot = true, render.TrueColor, th.WorkspaceRoot
	draw("light", light, 100, imageWork{0, 1})

	writeFile(t, path, makeMultimodalTestPNG(t, 20, 40))
	draw("another file", th, 100, imageWork{1, 1})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Time{}, info.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	draw("a later write of the same size", th, 100, imageWork{1, 1})

	writeFile(t, path, bytes.Repeat([]byte("text "), 99))
	draw("no image any more", th, 100, imageWork{1, 0})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	draw("removed", th, 100, imageWork{})
}

// Symbolic links and hardlinks inside the workspace are refused by treefile,
// and refused targets are cached so repeated render frames do not re-probe them.
func TestAKeptImageStaysInTheWorkspace(t *testing.T) {
	root, outside := t.TempDir(), filepath.Join(t.TempDir(), "o.png")
	writeFile(t, filepath.Join(root, "a.png"), makeMultimodalTestPNG(t, 8, 8))
	writeFile(t, outside, makeMultimodalTestPNG(t, 8, 8))
	link := filepath.Join(root, "l.png")
	for _, target := range []string{filepath.Join(root, "a.png"), outside} {
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		var c imageCache
		if _, err := c.load(root, "l.png"); !errors.Is(err, treefile.ErrRefused) {
			t.Errorf("symlink to %s: got %v, want treefile.ErrRefused", target, err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}

	// Hardlink trap is refused once and cached without repeated reads.
	hardlink := filepath.Join(root, "hard.png")
	if err := os.Link(outside, hardlink); err != nil {
		t.Fatal(err)
	}
	n := countImageWork(t)
	var c imageCache
	if _, err := c.load(root, "hard.png"); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("hardlink first load: got %v, want treefile.ErrRefused", err)
	}
	if got := n.take(); got.loads != 1 {
		t.Fatalf("hardlink first load did %+v, want 1 load", got)
	}
	for range 5 {
		if _, err := c.load(root, "hard.png"); !errors.Is(err, treefile.ErrRefused) {
			t.Fatalf("hardlink cached load: got %v, want treefile.ErrRefused", err)
		}
	}
	if got := n.take(); got.loads != 0 {
		t.Fatalf("cached hardlink refusal re-probed %d times, want 0", got.loads)
	}

	// UNC, mixed-slash, device, NT namespace, and four-slash file:// targets
	// are rejected by isRemoteImageURL and imageCache.load with zero loads.
	hazardous := []string{
		"//attacker.example/share/x.png",
		`\\attacker.example\share\x.png`,
		`/\attacker.example/share/x.png`,
		`\/attacker.example\share\x.png`,
		`\\?\UNC\attacker.example\share\x.png`,
		`\\.\pipe\x.png`,
		`\??\C:\x.png`,
		"file:////attacker.example/share/x.png",
	}
	if runtime.GOOS == "windows" {
		hazardous = append(hazardous, "CON.png")
	}
	for _, bad := range hazardous {
		if !isRemoteImageURL(bad) {
			t.Errorf("isRemoteImageURL(%q) = false, want true", bad)
		}
		if _, err := c.load(root, bad); err == nil {
			t.Errorf("c.load(%q) succeeded, want refusal", bad)
		}
	}
	if got := n.take(); got.loads != 0 {
		t.Fatalf("hazardous targets triggered %d loads, want 0", got.loads)
	}

	// A Windows device name is an ordinary file name on every other host.
	if runtime.GOOS != "windows" {
		writeFile(t, filepath.Join(root, "CON.png"), makeMultimodalTestPNG(t, 8, 8))
		if isRemoteImageURL("CON.png") {
			t.Error(`isRemoteImageURL("CON.png") = true, want false`)
		}
		if f, err := c.load(root, "CON.png"); err != nil || f.att.Width != 8 {
			t.Fatalf("c.load(CON.png): %v", err)
		}
		if got := n.take(); got.loads != 1 {
			t.Fatalf("loading CON.png did %d loads, want 1", got.loads)
		}
	}
}

func TestImageCacheIsBounded(t *testing.T) {
	th := colourTheme(render.GraphicsNone)
	root := t.TempDir()
	small := makeMultimodalTestPNG(t, 8, 8)
	var c imageCache
	load := func(name string, data []byte) *cachedImage {
		t.Helper()
		writeFile(t, filepath.Join(root, name), data)
		f, err := c.load(root, name)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	for i := range 2 * imageCacheFiles {
		f := load(fmt.Sprintf("%d.png", i), small)
		for w := 4; w < 20; w++ {
			c.preview(f, "", th, w)
		}
		if len(f.views) != imageCacheViews {
			t.Fatalf("%d drawings of one picture, want %d", len(f.views), imageCacheViews)
		}
	}
	if len(c.files) != imageCacheFiles {
		t.Errorf("%d pictures kept, want %d", len(c.files), imageCacheFiles)
	}
	big := append(bytes.Clone(small), make([]byte, ui.MaxImageBytes-len(small))...)
	for i := range 6 {
		load(fmt.Sprintf("big%d.png", i), big)
		held := 0
		for _, f := range c.files {
			held += f.size()
		}
		if held > imageCacheBytes {
			t.Fatalf("%d bytes kept, over %d", held, imageCacheBytes)
		}
	}
	if len(c.files) != imageCacheBytes/ui.MaxImageBytes {
		t.Errorf("%d of the largest pictures kept, want %d", len(c.files), imageCacheBytes/ui.MaxImageBytes)
	}
}

// Nothing is kept for a reply that has ended, laid out again or not.
func TestASettledReplyKeepsNoImages(t *testing.T) {
	th := colourTheme(render.GraphicsNone)
	th.WorkspaceRoot = t.TempDir()
	writeFile(t, filepath.Join(th.WorkspaceRoot, "a.png"), makeMultimodalTestPNG(t, 8, 8))
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindText, Text: "![a](a.png) and"})
	e := s.Entries()[0]
	e.Lines(th, 80)
	if len(e.images.files) != 1 {
		t.Fatalf("%d pictures kept while the reply grows, want 1", len(e.images.files))
	}
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "next"})
	e.Lines(th, 60)
	if len(e.images.files) != 0 {
		t.Errorf("%d pictures kept for a reply that has ended", len(e.images.files))
	}
}
