package tui

import (
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestNestedEmphasisShowsNoStars(t *testing.T) {
	for src, want := range map[string]string{
		"*italic with **bold** inside* and": "italic with bold inside and",
		"**bold with *italic*** and":        "bold with italic and",
		"*italic with **bold*** and":        "italic with bold and",
		"**a *b* c** and":                   "a b c and",
		"*a **b** c **d** e* f":             "a b c d e f",
		// What was read as text, or as one level, still is.
		"f(*args, **kwargs) is 3*4":  "f(*args, *kwargs) is 34",
		"*args and **kwargs":         "*args and **kwargs",
		"*.go and *.md":              "*.go and *.md",
		"2*3**4 and 5*6":             "234 and 56",
		"*a*** b":                    "a** b",
		"**use *.go** x":             "use *.go x",
		"a * b ** c":                 "a * b ** c",
		"**a** *b* ***c*** **d*e**f": "a b c d*ef",
	} {
		if got := drawnRows(src, 60); got != want {
			t.Errorf("%q: got %q want %q", src, got, want)
		}
	}
	row := parseInlineSpans("**bold *both***", unicodeDark(), render.Style{})
	if len(row) != 2 || row[0].Style.Attrs != render.Bold || row[1].Style.Attrs != render.Bold|render.Italic {
		t.Errorf("nested emphasis has the wrong attributes: %+v", row)
	}
}

// Whatever the scanner calls resolved is drawn the same however the line goes
// on, for every short line of the characters emphasis turns on.
func TestEmphasisResolvedIsResolvedForGood(t *testing.T) {
	th := unicodeDark()
	const letters = "*a "
	var lines []string
	level := []string{""}
	for range 9 {
		next := []string{}
		for _, s := range level {
			for _, c := range letters {
				next = append(next, s+string(c))
			}
		}
		lines, level = append(lines, next...), next
	}
	drawn := func(s string) (string, int) {
		line, spans, unresolved := scanInlineSpans(s, th, th.Base(), true)
		var b strings.Builder
		for i, sp := range line {
			// Only what comes wholly from before the unresolved byte.
			end := len(s)
			if spans != nil && spans[i].styled {
				end = spans[i].rawEnd
			}
			if spans != nil && spans[i].styled && end > unresolved {
				break
			}
			for j, c := range sp.Text {
				if spans == nil && j >= unresolved || spans != nil && !spans[i].styled && spans[i].rawStart+j >= unresolved {
					return b.String(), unresolved
				}
				b.WriteString(string(c) + strconv.Itoa(int(sp.Style.Attrs)))
			}
		}
		return b.String(), unresolved
	}
	for _, s := range lines {
		head := s[:len(s)-1]
		if head == "" {
			continue
		}
		was, _ := drawn(head)
		if now, _ := drawn(s); !strings.HasPrefix(now, was) {
			t.Fatalf("%q drew %q for good, then %q drew %q", head, was, s, now)
		}
	}
}

func TestEmphasisSearchIsLinear(t *testing.T) {
	th := unicodeDark()
	for _, unit := range []string{"*a **b ", "*a**b**", "**b", "**a *b ", "*a **b** ", "**a*b"} {
		cost := func(n int) float64 {
			s := "*a " + strings.Repeat(unit, n)
			return testing.AllocsPerRun(1, func() { scanInlineSpans(s, th, th.Base(), true) })
		}
		if small, big := cost(500), cost(5000); big > 20*small+200 {
			t.Errorf("%q: ten times the text took %.0f allocations, not %.0f", unit, big, small)
		}
		// Work without an allocation shows as time: 1.4 MB quadratic is minutes.
		scanInlineSpans("*a "+strings.Repeat(unit, 200_000), th, th.Base(), true)
	}
}

func TestStreamedEmphasisMatchesAWholeRender(t *testing.T) {
	src := strings.Repeat("words *italic with **bold** in* and **bold *italic***, f(*args, **kwargs) 3*4 ", 8)
	th := unicodeDark()
	e := &Entry{Event: ui.Event{Kind: ui.KindText}}
	for i := range len(src) {
		e.Body.WriteString(src[i : i+1])
		e.Invalidate()
		if got, want := lineText(e.Lines(th, 30)), lineText(wholeLines(e, th, 30)); got != want {
			t.Fatalf("after %q:\n got:\n%s\nwant:\n%s", src[max(0, i-20):i+1], got, want)
		}
	}
}
