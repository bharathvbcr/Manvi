package export

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// castHeader is the first line of an asciicast v2 file, as
// https://docs.asciinema.org/manual/asciicast/v2/ describes it.
type castHeader struct {
	Version  int               `json:"version"`
	Width    int               `json:"width"`
	Height   int               `json:"height"`
	Duration float64           `json:"duration"`
	Title    string            `json:"title,omitzero"`
	Env      map[string]string `json:"env"`
	Theme    castTheme         `json:"theme"`
}

type castTheme struct {
	Fg      string `json:"fg"`
	Bg      string `json:"bg"`
	Palette string `json:"palette"`
}

// Cast writes the recording as asciicast v2: each frame's repaint as an output
// event, a resize event before any frame of a new size, and a marker event for
// each mark after the output it names.
func Cast(w io.Writer, rec spec.Recording) error {
	if err := Check(rec); err != nil {
		return err
	}
	out := &limited{w: w}
	line := func(v any) error {
		raw, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("export: cast: %w", err)
		}
		if _, err := out.Write(append(raw, '\n')); err != nil {
			return fmt.Errorf("export: cast: %w", err)
		}
		return nil
	}

	pal := paletteOf(rec)
	colors := make([]string, 16)
	for i := range colors {
		colors[i] = hexColor(render.ANSI(uint8(i)))
	}
	width, height := rec.Frames[0].Buffer.W, rec.Frames[0].Buffer.H
	if err := line(castHeader{
		Version: 2, Width: width, Height: height,
		Duration: seconds(rec.Duration),
		Title:    label(rec.Tour.Title),
		Env:      map[string]string{"TERM": "xterm-256color"},
		Theme:    castTheme{Fg: hexColor(pal.fg), Bg: hexColor(pal.bg), Palette: strings.Join(colors, ":")},
	}); err != nil {
		return err
	}

	event := func(at time.Duration, code, data string) error {
		return line([]any{seconds(at), code, data})
	}
	marks := rec.Marks
	last := time.Duration(0)
	// marksBefore writes the marks that fall strictly before a time.
	marksBefore := func(limit time.Duration) error {
		for len(marks) > 0 && marks[0].At < limit {
			last = max(last, marks[0].At)
			if err := event(last, "m", label(marks[0].Name)); err != nil {
				return err
			}
			marks = marks[1:]
		}
		return nil
	}
	for i, f := range rec.Frames {
		if err := marksBefore(f.At); err != nil {
			return err
		}
		last = max(last, f.At)
		if f.Buffer.W != width || f.Buffer.H != height {
			width, height = f.Buffer.W, f.Buffer.H
			if err := event(last, "r", strconv.Itoa(width)+"x"+strconv.Itoa(height)); err != nil {
				return err
			}
		}
		if len(f.ANSI) == 0 {
			continue
		}
		if !utf8.Valid(f.ANSI) {
			return fmt.Errorf("export: cast: frame %d repaint is not valid UTF-8", i)
		}
		if err := event(last, "o", string(f.ANSI)); err != nil {
			return err
		}
	}
	return marksBefore(rec.Duration + 1)
}

// seconds is a time as a cast states it, to the microsecond.
func seconds(d time.Duration) float64 { return float64(d.Microseconds()) / 1e6 }
