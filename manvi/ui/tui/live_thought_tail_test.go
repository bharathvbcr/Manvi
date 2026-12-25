package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// readBeforeThinking gives v a finished call, which folds the thinking after it
// into a capsule.
func readBeforeThinking(v *AgentView) {
	v.Scroll.StackWork = true
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", CallID: "1", Arguments: json.RawMessage(`{"path":"a.go"}`)})
	v.Apply(ui.Event{Kind: ui.KindToolResult, CallID: "1", Text: "one\ntwo"})
}

func TestLiveThoughtStripFollowsTheNewestWords(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	readBeforeThinking(v)
	for i := range 90 {
		v.Apply(ui.Event{Kind: ui.KindReasoning, Text: fmt.Sprintf("word%d ", i)})
		for _, width := range []int{40, 100} {
			if _, frame := renderAppText(a, width, 24); !strings.Contains(frame, fmt.Sprintf("word%d ", i)) {
				t.Fatalf("at %d columns the strip does not show word%d:\n%s", width, i, frame)
			}
		}
	}
}

const fencedThought = "Consider:\n```go\na()\nb()\nc()\nd()\n```\n\nSo **this** is `prose` now.\n- item **one**"

func liveThought(text string) *Entry {
	e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
	e.Body.WriteString(text)
	return e
}

func TestLiveThoughtTailKeepsFenceState(t *testing.T) {
	for name, text := range map[string]string{
		"labeled": fencedThought,
		"tildes":  strings.ReplaceAll(fencedThought, "```", "~~~~"),
		"nested": "````md\n" + "```go\na()\nb()\nc()\nd()\n```\nstill the example\n````\n" +
			"So **this** is prose.",
	} {
		t.Run(name, func(t *testing.T) {
			// Streamed a piece at a time, as it arrives and is drawn.
			e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
			for i := range len(text) {
				e.join(text[i : i+1])
				e.Invalidate()
				out := strings.Join(rowsOf(e, Dark(), 80), "\n")
				if i == len(text)-1 && (strings.Contains(out, "**") || !strings.Contains(out, "So this is")) {
					t.Fatalf("prose after a closed fence is drawn as code:\n%s", out)
				}
			}
		})
	}
}

func TestLiveThoughtTailInsideAFenceIsCodeWithoutASecondLabel(t *testing.T) {
	rows := strings.Join(rowsOf(liveThought("Consider:\n```go\na()\nb()\nc()\nd()\n// **e**\n\n// **f**"), unicodeDark(), 80), "\n")
	if strings.Contains(rows, "go\n") || !strings.Contains(rows, "// **f**") || strings.Count(rows, "│") != 6 {
		t.Fatalf("the tail of an open block is not six rows of code:\n%s", rows)
	}
}

// One line longer than the span moves the start of the slice into that line.
func TestLiveThoughtTailCutByBytesKeepsFenceState(t *testing.T) {
	long := strings.Repeat("**word** ", 2000)
	if rows := strings.Join(rowsOf(liveThought("```\n"+long), Dark(), 80), "\n"); !strings.Contains(rows, "**word**") {
		t.Fatalf("a long line of an open block is drawn as prose:\n%s", rows)
	}
	if rows := strings.Join(rowsOf(liveThought("```\na\n```\n"+long+"end"), Dark(), 80), "\n"); strings.Contains(rows, " **word** ") {
		t.Fatalf("a long line after a closed block is drawn as code:\n%s", rows)
	}
}

func TestLiveThoughtStripKeepsFenceState(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	readBeforeThinking(v)
	v.Apply(ui.Event{Kind: ui.KindReasoning, Text: fencedThought})
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "item one") {
		t.Fatalf("the strip draws prose after a closed fence as code:\n%s", frame)
	}
}

func TestThinkTabFollowsALongLiveThought(t *testing.T) {
	for name, line := range map[string]string{
		"many lines": "line %d of the thought\n",
		"many bytes": "line %d of the thought " + strings.Repeat("with more ", 10) + "\n",
		"one line":   "line %d of the thought ",
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newTestApp()
			a.Dispatch(ActionResize{W: 160, H: 24})
			v := currentView(t, a)
			v.SetBusy(true, "working")
			v.Inspector.Open, v.Inspector.Tab = true, TabThink
			pane := func() string {
				buf, _ := renderAppText(a, 160, 24)
				r := buf.Bounds()
				r.W = inspectorDrawerWidth(160)
				r.X = 160 - r.W
				return rectString(buf, r)
			}
			n := 0
			starts := map[int]bool{}
			for ; n < 5200; n++ {
				v.Apply(ui.Event{Kind: ui.KindReasoning, Text: fmt.Sprintf(line, n)})
				if n%100 == 99 {
					if out := pane(); !strings.Contains(out, fmt.Sprintf(" %d ", n)) {
						t.Fatalf("Think tab does not show line %d:\n%s", n, out)
					}
					starts[v.Inspector.cache.thinkStart] = true
				}
			}
			if len(starts) < 2 || len(starts) > 25 {
				t.Errorf("the window started at %d places over 52 frames, want a few large steps", len(starts))
			}
			first := v.Inspector.cache.thinkLines[0].Text()
			if !strings.Contains(first, "earlier line") || !strings.Contains(first, "not rendered") {
				t.Errorf("the cut is not announced: first row %q", first)
			}

			// A finished thought is read from its start again.
			v.Apply(ui.Event{Kind: ui.KindText, Text: "Done."})
			pane()
			if first := v.Inspector.cache.thinkLines[0].Text(); !strings.HasPrefix(first, "line 0 ") {
				t.Errorf("a settled thought starts at %q", first)
			}
		})
	}
}

func TestThinkTabWindowKeepsFenceState(t *testing.T) {
	ins := NewInspector()
	e := liveThought("```\n" + strings.Repeat("x **y** z\n", renderedMaxLines+10))
	lines := ins.cachedThinkLines(e, Dark(), 60)
	if len(lines) < 2 {
		t.Fatalf("%d rows drawn", len(lines))
		return
	}
	if got := lines[len(lines)-2].Text(); !strings.Contains(got, "**y**") {
		t.Errorf("a line of an open block is drawn as prose: %q", got)
	}
	e.join("```\nSo **this** is prose.")
	lines = ins.cachedThinkLines(e, Dark(), 60)
	if len(lines) == 0 {
		t.Fatal("nothing drawn")
		return
	}
	if got := lines[len(lines)-1].Text(); got != "So this is prose." {
		t.Errorf("prose after the block closed is drawn as %q", got)
	}
}

// A reader who scrolled back keeps their place when the head of the window goes.
func TestThinkTabKeepsTheReadersPlaceWhenItsWindowMoves(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: 160, H: 24})
	v := currentView(t, a)
	v.SetBusy(true, "working")
	v.Inspector.Open, v.Inspector.Tab = true, TabThink
	add := func(i int) {
		v.Apply(ui.Event{Kind: ui.KindReasoning, Text: fmt.Sprintf("line %d\n", i)})
	}
	n := 0
	for ; n < renderedMaxLines-5; n++ {
		add(n)
	}
	renderAppText(a, 160, 24)
	v.Inspector.ScrollBy(-100)
	top := func() string {
		renderAppText(a, 160, 24)
		return strings.TrimSpace(v.Inspector.bodyRows[v.Inspector.bodyScroll].line.Text())
	}
	before := top()
	for ; n < renderedMaxLines+20; n++ {
		add(n)
		top()
	}
	if v.Inspector.cache.thinkStart == 0 {
		t.Fatal("setup: the window did not move")
	}
	if after := top(); after != before {
		t.Errorf("the pane was at %q and is now at %q", before, after)
	}
}

// The first line of code decides how much indentation the block loses, also for
// a tail that starts below it.
func TestLiveThoughtTailKeepsMarginCodeIndent(t *testing.T) {
	src := "1. ```python\ndef f():\n" + strings.Repeat("    a = 1\n", 12) + "    return a"
	th := unicodeDark()
	rows := rowsOf(liveThought(src), th, 40)
	whole := renderReasoningMarkdown(src, th, 40-gutter, th.Muted())
	if len(rows) == 0 || len(whole) == 0 {
		t.Fatalf("%d live rows and %d whole ones", len(rows), len(whole))
	}
	if got, want := strings.TrimSpace(rows[len(rows)-1]), strings.TrimSpace(whole[len(whole)-1].Text()); got != want {
		t.Errorf("live tail ends %q, the whole thought %q", got, want)
	}
}
