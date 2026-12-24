package export

import (
	"crypto/sha256"
	_ "embed" // the player's script, style and page are files
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
)

//go:embed player.js
var playerJS string

//go:embed player.css
var playerCSS string

//go:embed player.html
var playerHTML string

// maxPayload bounds the data a player carries: a browser has to parse it whole.
const maxPayload = 64 << 20

// payload is what the player reads. Frames are deltas: each names only what
// differs from the one before it.
type payload struct {
	Version  int                `json:"v"`
	Title    string             `json:"title"`
	Duration int64              `json:"duration"`
	Bg       string             `json:"bg"`
	Fg       string             `json:"fg"`
	Cell     [2]int             `json:"cell"`
	Font     int                `json:"font"`
	Baseline int                `json:"baseline"`
	Family   string             `json:"family"`
	Styles   [][3]any           `json:"styles"`
	Glyphs   map[string][]shape `json:"glyphs"`
	Frames   []playerFrame      `json:"frames"`
	Marks    []playerMark       `json:"marks"`
}

type playerFrame struct {
	T    int64   `json:"t"`
	Size []int   `json:"size,omitzero"`
	Rows []any   `json:"rows,omitzero"`
	Cur  []int   `json:"cur,omitzero"`
	Cap  *string `json:"cap,omitzero"`
	Img  *[]any  `json:"img,omitzero"`
	// Chrome is the surround's background, its text, the caption bar and the
	// text on that.
	Chrome []string `json:"chrome,omitzero"`
}

type playerMark struct {
	Name string `json:"name"`
	T    int64  `json:"t"`
}

// encoder holds what the player has been told so far.
type encoder struct {
	pal     palette
	styles  map[look]int
	out     payload
	rows    []string
	size    [2]int
	cursor  []int
	caption string
	images  string
	chrome  chrome
	bytes   int
}

func (e *encoder) style(l look) int {
	i, ok := e.styles[l]
	if !ok {
		i = len(e.out.Styles)
		e.styles[l] = i
		e.out.Styles = append(e.out.Styles, [3]any{l.fg, l.bg, l.flags})
	}
	return i
}

// row encodes one row as [style, text] pairs. Text is a string when every
// character is one code point in one column, and otherwise one string per
// column, with an empty string under the right half of a wide character.
func (e *encoder) row(runs []run) []any {
	out := make([]any, 0, len(runs))
	for _, r := range runs {
		for _, g := range r.glyphs {
			first := []rune(g.text)
			if len(first) != 1 {
				continue
			}
			if shapes, ok := shapesFor(first[0]); ok {
				e.out.Glyphs[g.text] = shapes
			}
		}
		style := e.style(e.pal.look(r.style))
		if r.plain() {
			out = append(out, []any{style, r.text()})
			continue
		}
		cells := make([]string, 0, r.w)
		for _, g := range r.glyphs {
			cells = append(cells, g.text)
			if g.w == 2 {
				cells = append(cells, "")
			}
		}
		out = append(out, []any{style, cells})
	}
	return out
}

func (e *encoder) frame(f spec.Frame) error {
	b := f.Buffer
	d := playerFrame{T: int64(f.At / time.Millisecond)}
	changed := len(e.out.Frames) == 0
	if size := [2]int{b.W, b.H}; size != e.size {
		e.size, e.rows, changed = size, make([]string, b.H), true
		d.Size = []int{b.W, b.H}
	}
	rows := make([][]run, b.H)
	for y := range b.H {
		rows[y] = rowRuns(b, y)
		row := e.row(rows[y])
		raw, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("export: html: row %d: %w", y, err)
		}
		if string(raw) != e.rows[y] {
			e.rows[y], changed = string(raw), true
			d.Rows = append(d.Rows, []any{y, row})
			e.bytes += len(raw)
		}
	}
	if c := chromeOf(e.pal, rows); c != e.chrome {
		e.chrome, changed = c, true
		d.Chrome = []string{c.bg, c.text, c.bar, c.barText}
	}
	cursor := []int{}
	if c := f.Cursor; c.Visible && c.X >= 0 && c.Y >= 0 && c.X < b.W && c.Y < b.H {
		cursor = []int{c.X, c.Y}
	}
	if e.cursor == nil || !slices.Equal(cursor, e.cursor) {
		e.cursor, d.Cur, changed = cursor, cursor, true
	}
	if caption := label(f.Caption); caption != e.caption {
		e.caption, d.Cap, changed = caption, &caption, true
		e.bytes += len(caption)
	}
	images := []any{}
	for _, img := range b.Images() {
		images = append(images, []any{img.X, img.Y, img.Cols, img.Rows, label("image " + img.MediaType)})
	}
	if key := fmt.Sprint(images); key != e.images {
		if e.images != "" || len(images) > 0 {
			d.Img, changed = &images, true
		}
		e.images = key
	}
	if e.bytes > maxPayload {
		return fmt.Errorf("export: html: the recording needs more than %d bytes of player data", maxPayload)
	}
	if changed {
		e.out.Frames = append(e.out.Frames, d)
		e.bytes += 32
	}
	return nil
}

func encodePayload(rec spec.Recording) ([]byte, error) {
	pal := paletteOf(rec)
	e := &encoder{pal: pal, styles: map[look]int{}, images: "", out: payload{
		Version: 1, Title: label(rec.Tour.Title), Duration: int64(rec.Duration / time.Millisecond),
		Bg: hexColor(pal.bg), Fg: hexColor(pal.fg),
		Cell: [2]int{cellW, cellH}, Font: fontSize, Baseline: baseline, Family: fontStack,
		Glyphs: map[string][]shape{}, Marks: []playerMark{},
	}}
	for _, f := range rec.Frames {
		if err := e.frame(f); err != nil {
			return nil, err
		}
	}
	for _, m := range rec.Marks {
		e.out.Marks = append(e.out.Marks, playerMark{Name: label(m.Name), T: int64(m.At / time.Millisecond)})
	}
	// Escaping <, > and & keeps text such as </script> inside the data block.
	raw, err := json.Marshal(e.out, json.Deterministic(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return nil, fmt.Errorf("export: html: %w", err)
	}
	if len(raw) > maxPayload {
		return nil, fmt.Errorf("export: html: player data is %s bytes, the limit is %d", strconv.Itoa(len(raw)), maxPayload)
	}
	return raw, nil
}

// cspHash names an inline block in a Content-Security-Policy.
func cspHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// HTML writes a player in one file that asks the network for nothing. It never
// starts playing by itself. Opened with ?capture=1 it hides its controls, for
// scripts/demo/render-video.mjs, which drives window.manviDemo.
func HTML(w io.Writer, rec spec.Recording) error {
	if err := Check(rec); err != nil {
		return err
	}
	data, err := encodePayload(rec)
	if err != nil {
		return err
	}
	title := escapeXML(rec.Tour.Title)
	if title == "" {
		title = "Manvi demo"
	}
	policy := "default-src 'none'; script-src " + cspHash(playerJS) + "; style-src " + cspHash(playerCSS) +
		"; base-uri 'none'; form-action 'none'"
	page := strings.NewReplacer(
		"{{CSP}}", policy,
		"{{TITLE}}", title,
		"{{CSS}}", playerCSS,
		"{{DATA}}", string(data),
		"{{JS}}", playerJS,
	).Replace(playerHTML)
	out := &limited{w: w}
	if _, err := io.WriteString(out, page); err != nil {
		return fmt.Errorf("export: html: %w", err)
	}
	return nil
}
