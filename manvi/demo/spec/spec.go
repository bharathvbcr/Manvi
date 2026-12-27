// Package spec is the contract of Manvi's Demo Studio: what a tour is, what a
// segment is, what a step answers, and what a recording holds.
//
// It performs nothing. The stage (manvi/demo/studio) plays steps against the
// real TUI with a fictional host, the shell (manvi/demo/shell) runs offline CLI
// commands in a throwaway workspace, and the exporters (manvi/demo/export) turn
// a Recording into files. They meet only here, so none of them imports another.
package spec

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Version is the tour format's version. A tour naming another one is refused.
const Version = 1

// Bounds on what a tour may ask for. A tour is a file somebody else may have
// written, and every one of these sizes an allocation or a loop.
const (
	MinCols      = 40
	MaxCols      = 240
	MinRows      = 12
	MaxRows      = 80
	MaxSteps     = 1000
	MaxStepText  = 4096
	MaxName      = 64
	MaxWait      = 30 * time.Second
	MaxRecording = 10 * time.Minute
	MaxTourBytes = 1 << 20
)

// Verb is what a step does.
type Verb string

// The verbs.
const (
	// VerbGoto opens a segment by id, from whatever is on screen.
	VerbGoto Verb = "goto"
	// VerbKey presses one key or chord, spelled as the binding table spells it.
	VerbKey Verb = "key"
	// VerbType types text into whatever has focus, one rune per frame.
	VerbType Verb = "type"
	// VerbWait lets virtual time pass, so animation and streaming play.
	VerbWait Verb = "wait"
	// VerbCaption shows a caption under the frame. Empty text clears it.
	VerbCaption Verb = "caption"
	// VerbMark names this moment as a chapter, and as a still for shoot.
	VerbMark Verb = "mark"
	// VerbExpect fails the tour unless the screen contains the text.
	VerbExpect Verb = "expect"
	// VerbResize changes the terminal size.
	VerbResize Verb = "resize"
	// VerbTheme switches palette: dark, light, terminal or plain.
	VerbTheme Verb = "theme"
)

// Verbs lists every verb, in documentation order.
func Verbs() []Verb {
	return []Verb{VerbGoto, VerbKey, VerbType, VerbWait, VerbCaption, VerbMark, VerbExpect, VerbResize, VerbTheme}
}

// Step is one instruction. Only the fields its verb reads may be set; Validate
// refuses the rest, so a misspelled intention is an error and not a no-op.
type Step struct {
	Do      Verb   `json:"do"`
	Segment string `json:"segment,omitzero"`
	Key     string `json:"key,omitzero"`
	Text    string `json:"text,omitzero"`
	Name    string `json:"name,omitzero"`
	MS      int    `json:"ms,omitzero"`
	Cols    int    `json:"cols,omitzero"`
	Rows    int    `json:"rows,omitzero"`
}

// Validate reports the first thing wrong with a step.
func (s Step) Validate() error {
	allowed := map[Verb][]string{
		VerbGoto: {"segment"}, VerbKey: {"key"}, VerbType: {"text"}, VerbWait: {"ms"},
		VerbCaption: {"text"}, VerbMark: {"name"}, VerbExpect: {"text"},
		VerbResize: {"cols", "rows"}, VerbTheme: {"name"},
	}
	fields, known := allowed[s.Do]
	if !known {
		return fmt.Errorf("unknown verb %q (one of %v)", s.Do, Verbs())
	}
	set := map[string]bool{
		"segment": s.Segment != "", "key": s.Key != "", "text": s.Text != "", "name": s.Name != "",
		"ms": s.MS != 0, "cols": s.Cols != 0, "rows": s.Rows != 0,
	}
	for _, field := range []string{"segment", "key", "text", "name", "ms", "cols", "rows"} {
		reads := slices.Contains(fields, field)
		if set[field] && !reads {
			return fmt.Errorf("%s does not read %q", s.Do, field)
		}
		if reads && !set[field] && s.Do != VerbCaption {
			return fmt.Errorf("%s needs %q", s.Do, field)
		}
	}
	if len(s.Text) > MaxStepText {
		return fmt.Errorf("%s text is %d bytes, the limit is %d", s.Do, len(s.Text), MaxStepText)
	}
	if s.Do == VerbWait && (s.MS < 0 || time.Duration(s.MS)*time.Millisecond > MaxWait) {
		return fmt.Errorf("wait of %dms is outside 1ms..%s", s.MS, MaxWait)
	}
	if s.Do == VerbResize {
		return ValidateSize(s.Cols, s.Rows)
	}
	if s.Do == VerbMark && !ValidName(s.Name) {
		return fmt.Errorf("mark %q must be up to %d lowercase letters, digits and dashes, because it names a file", s.Name, MaxName)
	}
	return nil
}

// ValidName reports whether a tour id or mark is safe as part of a file name.
// strings.Trim would only look at the ends, and "a/../b" has clean ends.
func ValidName(name string) bool {
	if name == "" || len(name) > MaxName {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// ValidateSize reports whether a terminal size is one the stage will draw.
func ValidateSize(cols, rows int) error {
	if cols < MinCols || cols > MaxCols || rows < MinRows || rows > MaxRows {
		return fmt.Errorf("size %dx%d is outside %dx%d..%dx%d", cols, rows, MinCols, MinRows, MaxCols, MaxRows)
	}
	return nil
}

// Tour is a named list of steps.
type Tour struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	// Labs marks a tour that shows Waylode Labs seams. Listings label it so.
	Labs  bool   `json:"labs,omitzero"`
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
	Theme string `json:"theme,omitzero"`
	Steps []Step `json:"steps"`
}

// Validate reports every problem with a tour. knownSegment may be nil when the
// caller has no registry to check ids against.
func (t Tour) Validate(knownSegment func(string) bool) error {
	var errs []error
	if t.Version != Version {
		errs = append(errs, fmt.Errorf("version is %d, this build reads %d", t.Version, Version))
	}
	if !ValidName(t.ID) {
		errs = append(errs, fmt.Errorf("id %q must be up to %d lowercase letters, digits and dashes, because it names a file", t.ID, MaxName))
	}
	if t.Title == "" {
		errs = append(errs, errors.New("title is empty"))
	}
	if err := ValidateSize(t.Cols, t.Rows); err != nil {
		errs = append(errs, err)
	}
	if len(t.Steps) == 0 || len(t.Steps) > MaxSteps {
		errs = append(errs, fmt.Errorf("%d steps, want 1..%d", len(t.Steps), MaxSteps))
	}
	marks := map[string]bool{}
	for i, s := range t.Steps {
		if err := s.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("step %d: %w", i+1, err))
			continue
		}
		if s.Do == VerbGoto && knownSegment != nil && !knownSegment(s.Segment) {
			errs = append(errs, fmt.Errorf("step %d: no segment %q; 'manvi demo segments' lists them", i+1, s.Segment))
		}
		if s.Do == VerbMark {
			if marks[s.Name] {
				errs = append(errs, fmt.Errorf("step %d: mark %q is already used, and marks name files", i+1, s.Name))
			}
			marks[s.Name] = true
		}
	}
	return errors.Join(errs...)
}

// ParseTour decodes a tour strictly: an unknown field is an error.
func ParseTour(raw []byte) (Tour, error) {
	if len(raw) > MaxTourBytes {
		return Tour{}, fmt.Errorf("tour is %d bytes, the limit is %d", len(raw), MaxTourBytes)
	}
	var t Tour
	if err := json.Unmarshal(raw, &t, json.RejectUnknownMembers(true)); err != nil {
		return Tour{}, fmt.Errorf("tour: %w", err)
	}
	return t, nil
}

// SegmentKind groups segments by the surface they show.
type SegmentKind string

// The segment kinds. The id prefix is the kind, as in "overlay:theme".
const (
	SegmentView    SegmentKind = "view"
	SegmentOverlay SegmentKind = "overlay"
	SegmentCommand SegmentKind = "slash"
	SegmentEvent   SegmentKind = "event"
	SegmentPolicy  SegmentKind = "policy"
	SegmentCLI     SegmentKind = "cli"
	SegmentLabs    SegmentKind = "labs"
)

// Segment is one thing the app can show, addressable by id.
type Segment struct {
	ID      string      `json:"id"`
	Kind    SegmentKind `json:"kind"`
	Title   string      `json:"title"`
	Summary string      `json:"summary"`
	Labs    bool        `json:"labs,omitzero"`
	// Fictional is true when what is shown is scripted fixture data. A CLI
	// segment is false: it is the real command's real output.
	Fictional bool `json:"fictional"`
}

// Receipt answers one step. OK false always carries a Code and a Message.
type Receipt struct {
	Step    int    `json:"step"`
	Do      Verb   `json:"do"`
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitzero"`
	Message string `json:"message,omitzero"`
	AtMS    int64  `json:"at_ms"`
	State   State  `json:"state"`
}

// The receipt codes.
const (
	CodeBadStep        = "bad_step"
	CodeUnknownSegment = "unknown_segment"
	CodeUnknownKey     = "unknown_key"
	CodeExpectFailed   = "expect_failed"
	CodeUnavailable    = "unavailable"
	CodeTooLong        = "too_long"
)

// State is what an agent needs to decide its next step without a picture.
type State struct {
	Segment   string `json:"segment,omitzero"`
	Mode      string `json:"mode"`
	Overlay   string `json:"overlay,omitzero"`
	Focus     string `json:"focus"`
	Sessions  int    `json:"sessions"`
	Session   string `json:"session,omitzero"`
	Busy      bool   `json:"busy"`
	Approvals int    `json:"approvals"`
	Theme     string `json:"theme"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// Frame is the screen at one moment. Buffer is a private copy.
type Frame struct {
	At     time.Duration
	Buffer *render.Buffer
	Cursor render.Cursor
	// ANSI is what the painter wrote to get here from the previous frame. The
	// first frame of a recording, and the first after a resize, repaints whole.
	ANSI    []byte
	Caption string
}

// Mark is a chapter, and the frame a still is taken from.
type Mark struct {
	Name  string
	At    time.Duration
	Frame int
}

// Recording is everything an exporter needs, in time order.
type Recording struct {
	Tour     Tour
	Frames   []Frame
	Marks    []Mark
	Receipts []Receipt
	Duration time.Duration
	// Background and Foreground are the theme's own, for cells that leave
	// theirs at the terminal's default.
	Background render.Color
	Foreground render.Color
}

// PlainText is a frame as text, one line per row, trailing blanks removed.
func PlainText(b *render.Buffer) string {
	if b == nil {
		return ""
	}
	lines := make([]string, 0, b.H)
	for y := range b.H {
		var line strings.Builder
		for x := range b.W {
			c := b.Cell(x, y)
			if c.IsContinuation() {
				continue
			}
			line.WriteRune(c.R)
			line.WriteString(c.Comb)
		}
		lines = append(lines, strings.TrimRight(line.String(), " "))
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}
