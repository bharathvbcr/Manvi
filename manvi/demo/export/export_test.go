package export

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

const hostile = `</script><script>alert(1)</script> & "q" 'a' <!--`

// sample draws a three-frame recording: styled and wide text with box lines,
// an edit, and a resize.
func sample(t testing.TB) spec.Recording {
	t.Helper()
	p := render.NewPainter(40, 12, render.TrueColor)
	rec := spec.Recording{
		Tour:       spec.Tour{Version: spec.Version, ID: "t", Title: "Tour " + hostile + "\x07\u202e"},
		Background: render.RGB(1, 2, 3),
		Foreground: render.RGB(200, 201, 202),
		Duration:   3 * time.Second,
	}
	shot := func(at time.Duration, caption string, cur render.Cursor) {
		var out bytes.Buffer
		if err := p.Flush(&out, cur); err != nil {
			t.Fatal(err)
		}
		// Flush swaps its buffers, so the frame is read back from what was drawn.
		w, h := p.Size()
		buf := render.NewBuffer(w, h)
		draw(buf, len(rec.Frames))
		rec.Frames = append(rec.Frames, spec.Frame{At: at, Buffer: buf, Cursor: cur, ANSI: out.Bytes(), Caption: caption})
	}
	draw(p.Buffer(), 0)
	shot(0, "", render.Cursor{})
	draw(p.Buffer(), 1)
	shot(time.Second, "cap "+hostile, render.Cursor{X: 3, Y: 4, Visible: true})
	p.Resize(50, 14)
	draw(p.Buffer(), 2)
	shot(2*time.Second, "", render.Cursor{})
	rec.Marks = []spec.Mark{
		{Name: "start", At: 0, Frame: 0},
		{Name: "typed", At: time.Second, Frame: 1},
		{Name: "late", At: 3 * time.Second, Frame: 2},
	}
	return rec
}

func draw(b *render.Buffer, stage int) {
	b.Clear(render.Plain)
	b.SetString(0, 0, "┌──┐╔═╗╭╮█▌░▖╌┼╳", render.Plain)
	b.SetString(0, 1, "漢字x é <&> </script>", render.Style{Fg: render.RGB(10, 20, 30), Bg: render.Default, Attrs: render.Bold | render.Italic})
	b.SetString(0, 2, "rev", render.Plain.With(render.Reverse))
	b.SetString(5, 2, "dim under strike", render.Plain.With(render.Dim|render.Underline|render.Strike))
	b.SetString(0, 3, "bg bg", render.Plain.Background(render.ANSI(1)))
	if stage > 0 {
		b.SetString(0, 4, "typed", render.Plain)
	}
}

func TestCheckRefusesWhatItCannotDraw(t *testing.T) {
	cases := map[string]func(*spec.Recording){
		"no frames":      func(r *spec.Recording) { r.Frames = nil },
		"nil buffer":     func(r *spec.Recording) { r.Frames[1].Buffer = nil },
		"huge buffer":    func(r *spec.Recording) { r.Frames[1].Buffer = render.NewBuffer(spec.MaxCols+1, 12) },
		"empty buffer":   func(r *spec.Recording) { r.Frames[1].Buffer = render.NewBuffer(0, 0) },
		"out of order":   func(r *spec.Recording) { r.Frames[2].At = 0 },
		"past the end":   func(r *spec.Recording) { r.Frames[2].At = r.Duration + 1 },
		"too long":       func(r *spec.Recording) { r.Duration = spec.MaxRecording + 1 },
		"mark frame":     func(r *spec.Recording) { r.Marks[0].Frame = len(r.Frames) },
		"mark order":     func(r *spec.Recording) { r.Marks[2].At = 0 },
		"caption size":   func(r *spec.Recording) { r.Frames[0].Caption = strings.Repeat("a", maxLabel+1) },
		"repaint size":   func(r *spec.Recording) { r.Frames[0].ANSI = make([]byte, MaxFrameANSI+1) },
		"too many marks": func(r *spec.Recording) { r.Marks = make([]spec.Mark, MaxMarks+1) },
	}
	for name, spoil := range cases {
		rec := sample(t)
		spoil(&rec)
		for kind, export := range map[string]func(io.Writer) error{
			"cast": func(w io.Writer) error { return Cast(w, rec) },
			"html": func(w io.Writer) error { return HTML(w, rec) },
			"text": func(w io.Writer) error { return Text(w, rec) },
			"svg":  func(w io.Writer) error { return SVG(w, rec, 0, SVGOptions{}) },
		} {
			var out bytes.Buffer
			if err := export(&out); err == nil || out.Len() != 0 {
				t.Errorf("%s/%s: err %v, wrote %d bytes", name, kind, err, out.Len())
			}
		}
	}
}

type failing struct{}

func (failing) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestWriteErrorsAreReturned(t *testing.T) {
	rec := sample(t)
	for kind, err := range map[string]error{
		"cast": Cast(failing{}, rec),
		"html": HTML(failing{}, rec),
		"text": Text(failing{}, rec),
		"svg":  SVG(failing{}, rec, 0, SVGOptions{}),
	} {
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

// as is a checked type assertion on decoded JSON.
func as[T any](t *testing.T, v any) T {
	t.Helper()
	got, ok := v.(T)
	if !ok {
		t.Fatalf("decoded value %v is a %T, want %T", v, v, got)
	}
	return got
}

func TestCast(t *testing.T) {
	rec := sample(t)
	var out bytes.Buffer
	if err := Cast(&out, rec); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	var head castHeader
	if err := json.Unmarshal([]byte(lines[0]), &head); err != nil {
		t.Fatal(err)
	}
	if head.Version != 2 || head.Width != 40 || head.Height != 12 || head.Theme.Bg != "#010203" {
		t.Fatalf("header %+v", head)
	}
	var got []string
	outputs := map[int]string{}
	last := 0.0
	for _, line := range lines[1:] {
		var ev []any
		if err := json.Unmarshal([]byte(line), &ev); err != nil || len(ev) != 3 {
			t.Fatalf("event %q: %v", line, err)
		}
		at, code, data := as[float64](t, ev[0]), as[string](t, ev[1]), as[string](t, ev[2])
		if at < last {
			t.Fatalf("time goes back at %q", line)
		}
		last = at
		if code == "o" {
			outputs[len(outputs)] = data
			data = ""
		}
		got = append(got, strconv.FormatFloat(at, 'f', -1, 64)+code+data)
	}
	want := []string{"0o", "0mstart", "1o", "1mtyped", "2r50x14", "2o", "3mlate"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("events\n got %q\nwant %q", got, want)
	}
	for i := range outputs {
		if outputs[i] != string(rec.Frames[i].ANSI) {
			t.Errorf("output %d differs from the frame's repaint", i)
		}
	}
	rec.Frames[0].ANSI = []byte{0xff, 0xfe}
	if err := Cast(io.Discard, rec); err == nil {
		t.Error("invalid UTF-8 was accepted")
	}
}

func TestText(t *testing.T) {
	rec := sample(t)
	var out bytes.Buffer
	if err := Text(&out, rec); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"== start (0.00s, 40x12) ==", "== late (3.00s, 50x14) ==", "漢字x é <&> </script>", "caption: cap "} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	if strings.ContainsAny(s, "\x07\x1b\u202e") {
		t.Error("control characters reached the transcript")
	}
	rec.Marks = nil
	out.Reset()
	if err := Text(&out, rec); err != nil || !strings.Contains(out.String(), "== end (2.00s, 50x14) ==") {
		t.Errorf("no marks: %v\n%s", err, out.String())
	}
}

type element struct {
	name  string
	attrs map[string]string
	text  string
}

func parseSVG(t *testing.T, raw []byte) []*element {
	t.Helper()
	d := xml.NewDecoder(bytes.NewReader(raw))
	var all []*element
	open := []*element{}
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			return all
		}
		if err != nil {
			t.Fatalf("not well formed: %v", err)
		}
		switch v := token.(type) {
		case xml.StartElement:
			e := &element{name: v.Name.Local, attrs: map[string]string{}}
			for _, a := range v.Attr {
				e.attrs[a.Name.Local] = a.Value
			}
			all, open = append(all, e), append(open, e)
		case xml.EndElement:
			open = open[:len(open)-1]
		case xml.CharData:
			if len(open) > 0 {
				open[len(open)-1].text += string(v)
			}
		}
	}
}

func TestSVG(t *testing.T) {
	rec := sample(t)
	rec.Frames[1].Buffer.AddImage(render.ImagePlacement{X: 10, Y: 6, Cols: 4, Rows: 2, MediaType: "image/png", Data: []byte("x")})
	var out bytes.Buffer
	if err := SVG(&out, rec, 1, SVGOptions{}); err != nil {
		t.Fatal(err)
	}
	texts := map[string]*element{}
	var classes []string
	paths, scripts := 0, 0
	for _, e := range parseSVG(t, out.Bytes()) {
		switch e.name {
		case "text":
			texts[e.text] = e
		case "path":
			paths++
		case "script":
			scripts++
		}
		if c := e.attrs["class"]; c != "" {
			classes = append(classes, c)
		}
	}
	if scripts != 0 {
		t.Fatal("caller text became markup")
	}
	// A wide rune is centred on its two columns, and what follows it keeps its column.
	if first, second := texts["漢"], texts["字"]; first == nil || second == nil || first.attrs["x"] != "10" || second.attrs["x"] != "30" {
		t.Errorf("wide runes misplaced: %+v %+v", first, second)
	}
	if e := texts["x"]; e == nil || e.attrs["x"] != "40" || e.attrs["font-weight"] != "bold" || e.attrs["font-style"] != "italic" || e.attrs["fill"] != "#0a141e" {
		t.Errorf("styled text after wide runes: %+v", e)
	}
	// rev swaps the theme's colours.
	if e := texts["rev"]; e == nil || e.attrs["fill"] != "#010203" {
		t.Errorf("reverse: %+v", e)
	}
	if e := texts["dim under strike"]; e == nil || e.attrs["textLength"] != "160" || e.attrs["fill"] == "#c8c9ca" {
		t.Errorf("dim run: %+v", e)
	}
	if texts["cap "+hostile] == nil {
		t.Error("caption missing")
	}
	if paths < 14 {
		t.Errorf("%d box and block paths", paths)
	}
	joined := strings.Join(classes, " ")
	for _, want := range []string{"bg", "rule", "cursor", "image", "caption"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %s element", want)
		}
	}
	out.Reset()
	if err := SVG(&out, rec, 1, SVGOptions{NoChrome: true, NoCaption: true}); err != nil {
		t.Fatal(err)
	}
	for _, e := range parseSVG(t, out.Bytes()) {
		if e.name == "circle" || e.attrs["class"] == "caption" {
			t.Errorf("chrome or caption drawn when asked not to: %+v", e)
		}
	}
	if err := SVG(&out, rec, 3, SVGOptions{}); err == nil {
		t.Error("a missing frame was accepted")
	}
}

// decoded is the player's data as a test reads it back.
type decoded struct {
	Duration int64              `json:"duration"`
	Styles   [][]any            `json:"styles"`
	Glyphs   map[string][]shape `json:"glyphs"`
	Marks    []playerMark       `json:"marks"`
	Frames   []struct {
		T    int64    `json:"t"`
		Size []int    `json:"size"`
		Rows [][2]any `json:"rows"`
		Cur  []int    `json:"cur"`
		Cap  *string  `json:"cap"`
		// Chrome is bg, text, caption bar, caption text.
		Chrome []string `json:"chrome"`
	} `json:"frames"`
}

var dataBlock = regexp.MustCompile(`(?s)<script type="application/json" id="demo-data">(.*?)</script>`)

func player(t *testing.T, rec spec.Recording) (string, decoded) {
	t.Helper()
	var out bytes.Buffer
	if err := HTML(&out, rec); err != nil {
		t.Fatal(err)
	}
	m := dataBlock.FindStringSubmatch(out.String())
	if m == nil {
		t.Fatal("no data block")
	}
	var d decoded
	if err := json.Unmarshal([]byte(m[1]), &d); err != nil {
		t.Fatal(err)
	}
	return out.String(), d
}

type cell struct {
	text  string
	style string
}

// expected is what a player should hold for a buffer.
func expected(pal palette, b *render.Buffer) [][]cell {
	rows := make([][]cell, b.H)
	for y := range b.H {
		for x := range b.W {
			c := b.Cell(x, y)
			l := pal.look(c.Style)
			text := ""
			if !c.IsContinuation() {
				text = string(c.R) + c.Comb
			}
			rows[y] = append(rows[y], cell{text, l.fg + l.bg + strconv.Itoa(l.flags)})
		}
	}
	return rows
}

func replay(t *testing.T, d decoded, ms int64) ([][]cell, []int, string) {
	t.Helper()
	rows := [][]cell{}
	var cur []int
	caption := ""
	for _, f := range d.Frames {
		if f.T > ms {
			break
		}
		if f.Size != nil {
			rows = make([][]cell, f.Size[1])
		}
		for _, r := range f.Rows {
			y := int(as[float64](t, r[0]))
			rows[y] = nil
			for _, raw := range as[[]any](t, r[1]) {
				run := as[[]any](t, raw)
				s := d.Styles[int(as[float64](t, run[0]))]
				style := as[string](t, s[0]) + as[string](t, s[1]) + strconv.Itoa(int(as[float64](t, s[2])))
				var cells []string
				switch v := run[1].(type) {
				case string:
					for _, c := range v {
						cells = append(cells, string(c))
					}
				case []any:
					for _, c := range v {
						cells = append(cells, as[string](t, c))
					}
				}
				for _, c := range cells {
					rows[y] = append(rows[y], cell{c, style})
				}
			}
		}
		if f.Cur != nil {
			cur = f.Cur
		}
		if f.Cap != nil {
			caption = *f.Cap
		}
	}
	return rows, cur, caption
}

func TestHTMLRebuildsEveryFrame(t *testing.T) {
	rec := sample(t)
	_, d := player(t, rec)
	pal := paletteOf(rec)
	for i, f := range rec.Frames {
		rows, cur, caption := replay(t, d, f.At.Milliseconds())
		want := expected(pal, f.Buffer)
		if len(rows) != len(want) {
			t.Fatalf("frame %d: %d rows, want %d", i, len(rows), len(want))
		}
		for y := range want {
			if len(rows[y]) != len(want[y]) {
				t.Fatalf("frame %d row %d: %d cells, want %d", i, y, len(rows[y]), len(want[y]))
			}
			for x := range want[y] {
				if rows[y][x] != want[y][x] {
					t.Fatalf("frame %d cell %d,%d: %+v, want %+v", i, x, y, rows[y][x], want[y][x])
				}
			}
		}
		wantCur := []int{}
		if f.Cursor.Visible {
			wantCur = []int{f.Cursor.X, f.Cursor.Y}
		}
		if len(cur) != len(wantCur) || (len(cur) == 2 && (cur[0] != wantCur[0] || cur[1] != wantCur[1])) {
			t.Errorf("frame %d cursor %v, want %v", i, cur, wantCur)
		}
		if caption != label(f.Caption) {
			t.Errorf("frame %d caption %q", i, caption)
		}
	}
	// The second frame changes one row, so only that row is carried.
	if n := len(d.Frames[1].Rows); n != 1 {
		t.Errorf("delta frame carries %d rows", n)
	}
	for _, g := range []string{"┌", "═", "╭", "█", "░", "▖", "╌", "╳"} {
		if len(d.Glyphs[g]) == 0 {
			t.Errorf("no drawing for %s", g)
		}
	}
	if d.Duration != 3000 || len(d.Marks) != 3 || d.Marks[1].T != 1000 {
		t.Errorf("duration %d marks %+v", d.Duration, d.Marks)
	}
}

func TestHTMLIsContained(t *testing.T) {
	rec := sample(t)
	page, _ := player(t, rec)
	if n := strings.Count(page, "</script>"); n != 2 {
		t.Errorf("%d closing script tags, want the page's own 2", n)
	}
	if strings.Contains(page, "<script>alert") {
		t.Error("caller text became a script")
	}
	for _, banned := range []string{"http://", "https://", "fetch(", "XMLHttpRequest", "eval(", "innerHTML", " style="} {
		if strings.Contains(page, banned) {
			t.Errorf("page contains %q", banned)
		}
	}
	for _, block := range []struct{ open, closing string }{{"<script>", "</script>"}, {"<style>", "</style>"}} {
		_, rest, ok := strings.Cut(page, block.open)
		body, _, ok2 := strings.Cut(rest, block.closing)
		sum := sha256.Sum256([]byte(body))
		if !ok || !ok2 || !strings.Contains(page, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
			t.Errorf("%s is not allowed by the policy", block.open)
		}
	}
	for _, want := range []string{"default-src 'none'", "window.manviDemo", "prefers-reduced-motion", "focus-visible", `aria-label="Position"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

// Validation elsewhere holds names to spec.ValidName, and a recording built by
// hand has passed none of it, so every exporter escapes them all the same.
func TestMarkNamesAreEscaped(t *testing.T) {
	rec := sample(t)
	rec.Marks[1].Name = hostile + "\x1b[2J\n\x07"
	page, d := player(t, rec)
	if n := strings.Count(page, "</script>"); n != 2 || !strings.HasPrefix(d.Marks[1].Name, hostile) {
		t.Errorf("%d closing tags, mark %q", n, d.Marks[1].Name)
	}
	var cast, text bytes.Buffer
	if err := errors.Join(Cast(&cast, rec), Text(&text, rec)); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(text.String(), "\x1b\x07") || strings.Contains(cast.String(), `\u001b[2J\n`) {
		t.Error("control characters from a mark name reached the output")
	}
}

func TestHTMLStaysSmallWhenNothingChanges(t *testing.T) {
	buf := render.NewBuffer(120, 40)
	buf.Fill(buf.Bounds(), 'a', render.Plain)
	rec := spec.Recording{Duration: 3 * time.Minute}
	for i := range 3000 {
		rec.Frames = append(rec.Frames, spec.Frame{At: time.Duration(i) * 60 * time.Millisecond, Buffer: buf})
	}
	page, d := player(t, rec)
	if len(d.Frames) != 1 || len(page) > 40_000 {
		t.Errorf("%d frames, %d bytes", len(d.Frames), len(page))
	}
}

func TestEveryBoxAndBlockRuneIsDrawn(t *testing.T) {
	for r := rune(0x2500); r <= 0x259F; r++ {
		shapes, ok := shapesFor(r)
		if !ok || len(shapes) == 0 || shapes[0].D == "" {
			t.Errorf("U+%04X is not drawn", r)
		}
	}
	if _, ok := shapesFor('a'); ok {
		t.Error("a letter was drawn as geometry")
	}
}
