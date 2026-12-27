// Package export turns a spec.Recording into files: an asciicast v2 cast, an SVG
// still, a self-contained HTML player and a plain text transcript.
//
// Every exporter validates the recording before it writes, so a recording that
// cannot be drawn is an error and not a half-made file.
//
// Two things are deliberately not reproduced. Hyperlinks (OSC 8) are drawn as
// their text, and native terminal images (Buffer.Images) are drawn in the SVG
// and the player as a labelled placeholder box, not as the picture. The cast
// carries whatever the painter wrote, so a player there decides for itself.
package export

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Bounds on what an exporter will take. A recording comes from a tour somebody
// else may have written, and each of these sizes an allocation or an output.
const (
	// MaxFrames is ten minutes at sixty frames a second.
	MaxFrames = 36_000
	// MaxMarks is one mark for every step a tour may have.
	MaxMarks = spec.MaxSteps
	// MaxFrameANSI bounds what one frame's repaint may carry into a cast.
	MaxFrameANSI = 8 << 20
	// MaxOutput bounds any one exported file.
	MaxOutput = 256 << 20
	// maxLabel bounds titles, mark names and captions.
	maxLabel = spec.MaxStepText
)

// Check reports the first reason a recording cannot be exported.
func Check(rec spec.Recording) error {
	if len(rec.Frames) == 0 {
		return errors.New("export: the recording has no frames")
	}
	if len(rec.Frames) > MaxFrames {
		return fmt.Errorf("export: %d frames, the limit is %d", len(rec.Frames), MaxFrames)
	}
	if len(rec.Marks) > MaxMarks {
		return fmt.Errorf("export: %d marks, the limit is %d", len(rec.Marks), MaxMarks)
	}
	if rec.Duration < 0 || rec.Duration > spec.MaxRecording {
		return fmt.Errorf("export: duration %s is outside 0..%s", rec.Duration, spec.MaxRecording)
	}
	if len(rec.Tour.Title) > maxLabel {
		return fmt.Errorf("export: title is %d bytes, the limit is %d", len(rec.Tour.Title), maxLabel)
	}
	for i, f := range rec.Frames {
		switch {
		case f.Buffer == nil:
			return fmt.Errorf("export: frame %d has no buffer", i)
		case f.Buffer.W < 1 || f.Buffer.H < 1 || f.Buffer.W > spec.MaxCols || f.Buffer.H > spec.MaxRows:
			return fmt.Errorf("export: frame %d is %dx%d, the limit is %dx%d", i, f.Buffer.W, f.Buffer.H, spec.MaxCols, spec.MaxRows)
		case f.At < 0 || f.At > rec.Duration:
			return fmt.Errorf("export: frame %d is at %s, outside 0..%s", i, f.At, rec.Duration)
		case i > 0 && f.At < rec.Frames[i-1].At:
			return fmt.Errorf("export: frame %d at %s is earlier than the frame before it", i, f.At)
		case len(f.Caption) > maxLabel:
			return fmt.Errorf("export: frame %d caption is %d bytes, the limit is %d", i, len(f.Caption), maxLabel)
		case len(f.ANSI) > MaxFrameANSI:
			return fmt.Errorf("export: frame %d repaint is %d bytes, the limit is %d", i, len(f.ANSI), MaxFrameANSI)
		}
	}
	for i, m := range rec.Marks {
		switch {
		case m.Frame < 0 || m.Frame >= len(rec.Frames):
			return fmt.Errorf("export: mark %d names frame %d of %d", i, m.Frame, len(rec.Frames))
		case m.At < 0 || m.At > rec.Duration:
			return fmt.Errorf("export: mark %d is at %s, outside 0..%s", i, m.At, rec.Duration)
		case i > 0 && m.At < rec.Marks[i-1].At:
			return fmt.Errorf("export: mark %d at %s is earlier than the mark before it", i, m.At)
		case len(m.Name) > maxLabel:
			return fmt.Errorf("export: mark %d name is %d bytes, the limit is %d", i, len(m.Name), maxLabel)
		}
	}
	return nil
}

// label makes caller text safe to show: valid UTF-8, one line, no control
// characters, bidi controls or code points XML cannot hold.
func label(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r) || r == 0xFFFE || r == 0xFFFF || !utf8.ValidRune(r):
			return -1
		}
		return r
	}, s)
	return render.StripFormatRunes(s)
}

// limited fails a write that would take a file past MaxOutput.
type limited struct {
	w    io.Writer
	used int
}

func (l *limited) Write(p []byte) (int, error) {
	if len(p) > MaxOutput-l.used {
		return 0, fmt.Errorf("export: output is past the %d byte limit", MaxOutput)
	}
	n, err := l.w.Write(p)
	l.used += n
	return n, err
}
