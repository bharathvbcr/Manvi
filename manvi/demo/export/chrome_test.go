package export

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

var (
	darkBg  = render.RGB(0x10, 0x14, 0x18)
	lightBg = render.RGB(0xff, 0xff, 0xff)
	darkFg  = render.RGB(0xd8, 0xde, 0xe9)
)

// themed is a recording that starts dark and switches to a light screen, as a
// tour with a theme step does, then back.
func themed() spec.Recording {
	screen := func(bg render.Color) *render.Buffer {
		b := render.NewBuffer(40, 12)
		b.Clear(render.Style{Fg: render.Default, Bg: bg})
		return b
	}
	rec := spec.Recording{Background: darkBg, Foreground: darkFg, Duration: 3 * time.Second}
	for i, bg := range []render.Color{render.Default, lightBg, lightBg, render.Default} {
		rec.Frames = append(rec.Frames, spec.Frame{At: time.Duration(i) * time.Second, Buffer: screen(bg), Caption: "c"})
	}
	return rec
}

func checkReadable(t *testing.T, c []string) {
	t.Helper()
	if len(c) != 4 {
		t.Fatalf("chrome %v", c)
	}
	for _, pair := range [][2]string{{c[1], c[0]}, {c[3], c[2]}} {
		if got := contrast(render.Hex(pair[0]), render.Hex(pair[1])); got < 4.5 {
			t.Errorf("%s on %s is %.2f:1", pair[0], pair[1], got)
		}
	}
}

func TestPlayerChromeFollowsTheFrame(t *testing.T) {
	_, d := player(t, themed())
	var got []string
	for _, f := range d.Frames {
		if f.Chrome != nil {
			checkReadable(t, f.Chrome)
			got = append(got, f.Chrome[0])
		}
	}
	// Carried only when it changes: the repeated light frame adds nothing.
	if want := []string{"#101418", "#ffffff", "#101418"}; !slices.Equal(got, want) {
		t.Errorf("surrounds %v, want %v", got, want)
	}
}

func TestSVGChromeFollowsTheFrame(t *testing.T) {
	rec := themed()
	_, d := player(t, rec)
	var out bytes.Buffer
	if err := SVG(&out, rec, 1, SVGOptions{Title: "t"}); err != nil {
		t.Fatal(err)
	}
	fills := map[string]string{}
	for _, e := range parseSVG(t, out.Bytes()) {
		if c := e.attrs["class"]; c != "" {
			fills[c] = e.attrs["fill"]
		}
	}
	got := []string{fills["window"], fills["title"], fills["bar"], fills["caption"]}
	if got[0] != "#ffffff" || !slices.Equal(got, d.Frames[1].Chrome) {
		t.Errorf("still %v, player %v", got, d.Frames[1].Chrome)
	}
	checkReadable(t, got)
	if fills["bg"] != "" {
		t.Error("cells the colour of the surround were drawn over it")
	}
}

func TestChromeMajorityAndTies(t *testing.T) {
	pal := paletteOf(themed())
	row := func(first render.Color, n int, second render.Color, m int) []run {
		return []run{{style: render.Plain.Background(first), w: n}, {style: render.Plain.Background(second), w: m}}
	}
	red, blue := render.RGB(200, 0, 0), render.RGB(0, 0, 200)
	for name, c := range map[string]struct {
		rows [][]run
		want string
	}{
		"majority":                  {[][]run{row(red, 3, blue, 4)}, "#0000c8"},
		"counted across rows":       {[][]run{row(red, 3, blue, 4), row(red, 2, red, 0)}, "#c80000"},
		"tie takes lowest":          {[][]run{row(red, 5, blue, 5)}, "#0000c8"},
		"tie takes recording's own": {[][]run{row(blue, 5, darkBg, 5)}, "#101418"},
		"no cells":                  {nil, "#101418"},
	} {
		// Repeated, because map order differs from one walk to the next.
		for range 50 {
			if got := chromeOf(pal, c.rows).bg; got != c.want {
				t.Fatalf("%s: %s, want %s", name, got, c.want)
			}
		}
	}
}

func TestChromeTextIsReadableOnAnyBackground(t *testing.T) {
	levels := []uint8{0, 60, 100, 117, 118, 119, 128, 150, 200, 255}
	for _, fg := range []render.Color{darkFg, lightBg, darkBg, render.RGB(128, 128, 128)} {
		for _, r := range levels {
			for _, g := range levels {
				for _, b := range levels {
					rows := [][]run{{{style: render.Plain.Background(render.RGB(r, g, b)), w: 1}}}
					c := chromeOf(palette{fg: fg, bg: darkBg}, rows)
					checkReadable(t, []string{c.bg, c.text, c.bar, c.barText})
					if t.Failed() {
						return
					}
				}
			}
		}
	}
}
