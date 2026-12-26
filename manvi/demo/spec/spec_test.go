package spec

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func valid() Tour {
	return Tour{Version: Version, ID: "t-1", Title: "T", Cols: 100, Rows: 30, Steps: []Step{{Do: VerbWait, MS: 100}}}
}

func TestValidateRefusesWhatAStepWouldIgnore(t *testing.T) {
	cases := map[string]struct {
		step Step
		want string
	}{
		"unknown verb":        {Step{Do: "click"}, "unknown verb"},
		"missing field":       {Step{Do: VerbGoto}, "needs \"segment\""},
		"field of another":    {Step{Do: VerbKey, Key: "f1", MS: 5}, "does not read \"ms\""},
		"negative wait":       {Step{Do: VerbWait, MS: -1}, "outside"},
		"wait past the cap":   {Step{Do: VerbWait, MS: int(MaxWait.Milliseconds()) + 1}, "outside"},
		"oversized text":      {Step{Do: VerbType, Text: strings.Repeat("x", MaxStepText+1)}, "limit"},
		"mark leaves the dir": {Step{Do: VerbMark, Name: "a/../../b"}, "names a file"},
		"size past the grid":  {Step{Do: VerbResize, Cols: MaxCols + 1, Rows: MinRows}, "outside"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.step.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	if err := (Step{Do: VerbCaption}).Validate(); err != nil {
		t.Fatalf("an empty caption clears the caption, got %v", err)
	}
}

func TestTourValidateReportsEveryProblem(t *testing.T) {
	if err := valid().Validate(nil); err != nil {
		t.Fatalf("a valid tour was refused: %v", err)
	}
	bad := valid()
	bad.Version, bad.ID, bad.Cols = 9, "../escape", 1
	bad.Steps = []Step{{Do: VerbGoto, Segment: "nope"}, {Do: VerbMark, Name: "a"}, {Do: VerbMark, Name: "a"}}
	err := bad.Validate(func(string) bool { return false })
	if err == nil {
		t.Fatal("a tour with five problems was accepted")
	}
	for _, want := range []string{"version is 9", "../escape", "size 1x30", "no segment \"nope\"", "already used"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not mention %q:\n%v", want, err)
		}
	}
}

func TestValidNameLooksAtTheMiddle(t *testing.T) {
	for _, bad := range []string{"", "a/b", "a/../b", "a b", "A", "a.b", strings.Repeat("a", MaxName+1)} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true", bad)
		}
	}
	if !ValidName("labs-policy-2") {
		t.Error("an ordinary name was refused")
	}
}

func TestParseTourIsStrict(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown field": `{"version":1,"idd":"x"}`,
		"trailing data": `{"version":1} {}`,
		"duplicate key": `{"id":"a","id":"b"}`,
		"oversized":     strings.Repeat(" ", MaxTourBytes+1),
	} {
		if _, err := ParseTour([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPlainTextSkipsWideContinuations(t *testing.T) {
	b := render.NewBuffer(8, 2)
	b.SetString(0, 0, "日本 ok", render.Plain)
	if got := PlainText(b); got != "日本 ok" {
		t.Fatalf("PlainText = %q", got)
	}
}
