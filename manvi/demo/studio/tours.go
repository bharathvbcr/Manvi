package studio

import (
	"embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
)

//go:embed tours/*.json
var tourFiles embed.FS

// embeddedTours is the order listings use.
func embeddedTours() []string {
	return []string{"overview", "policy", "approvals", "sessions", "commands", "themes", "labs"}
}

// Tours reads the embedded tours. The cli and all tours are generated from a
// segment list, because they promise to show every segment there is: see
// ToursFor.
func Tours() ([]spec.Tour, error) {
	var out []spec.Tour
	for _, id := range embeddedTours() {
		raw, err := tourFiles.ReadFile("tours/" + id + ".json")
		if err != nil {
			return nil, fmt.Errorf("tour %q: %w", id, err)
		}
		t, err := spec.ParseTour(raw)
		if err != nil {
			return nil, fmt.Errorf("tour %q: %w", id, err)
		}
		if t.ID != id {
			return nil, fmt.Errorf("tour file %q names itself %q", id, t.ID)
		}
		out = append(out, t)
	}
	return out, nil
}

// ToursFor lists the embedded tours, then the ones generated from segments:
// cli, when there are CLI segments, and all.
func ToursFor(segments []spec.Segment) ([]spec.Tour, error) {
	out, err := Tours()
	if err != nil {
		return nil, err
	}
	var cli []spec.Segment
	for _, seg := range segments {
		if seg.Kind == spec.SegmentCLI {
			cli = append(cli, seg)
		}
	}
	if len(cli) > 0 {
		t, err := walk("cli", "The command line", "Every CLI segment, with the commands' real output.", cli)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	t, err := walk("all", "Everything", "Every segment the studio has, one after another.", segments)
	if err != nil {
		return nil, err
	}
	return append(out, t), nil
}

// walk builds a tour that opens each segment, names it, holds it and marks it.
func walk(id, title, summary string, segments []spec.Segment) (spec.Tour, error) {
	if len(segments) == 0 {
		return spec.Tour{}, errors.New("there are no segments to tour")
	}
	// A segment takes about two seconds to open. What is left of the limit is
	// shared out as time to read it, between half a second and two.
	const opening = 2 * time.Second
	hold := spec.MaxRecording*9/10/time.Duration(len(segments)) - opening
	hold = min(max(hold, 500*time.Millisecond), 2*time.Second)

	t := spec.Tour{Version: spec.Version, ID: id, Title: title, Summary: summary, Cols: DefaultCols, Rows: DefaultRows, Theme: "dark"}
	for _, seg := range segments {
		t.Labs = t.Labs || seg.Labs
		t.Steps = append(t.Steps,
			spec.Step{Do: spec.VerbCaption, Text: seg.Title + ". " + seg.Summary},
			spec.Step{Do: spec.VerbGoto, Segment: seg.ID},
			spec.Step{Do: spec.VerbWait, MS: int(hold.Milliseconds())},
			// After the wait, so the still shows what the script ended on.
			spec.Step{Do: spec.VerbMark, Name: MarkName(seg.ID)},
		)
	}
	if len(t.Steps) > spec.MaxSteps {
		return spec.Tour{}, fmt.Errorf("a tour of %d segments needs %d steps, the limit is %d", len(segments), len(t.Steps), spec.MaxSteps)
	}
	// Two ids can shorten to one mark name, and a still would be lost.
	if err := t.Validate(nil); err != nil {
		return spec.Tour{}, fmt.Errorf("the %s tour: %w", id, err)
	}
	return t, nil
}

// MarkName turns a segment id into a mark name, which has to be safe in a file
// name: "event:tool.start" becomes "event-tool-start".
func MarkName(id string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r - 'A' + 'a'
		}
		return '-'
	}, id)
	return name[:min(len(name), spec.MaxName)]
}
