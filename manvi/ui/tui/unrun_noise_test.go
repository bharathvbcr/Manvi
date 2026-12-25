package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

const staleGraph = "code graph index is stale"

func always(checks ...string) func(int) []string { return func(int) []string { return checks } }

// noisySession is a turn of twenty reads, each with the missing checks caveat
// gives it.
func noisySession(t *testing.T, a *App, w, h int, caveat func(i int) []string) *AgentView {
	t.Helper()
	a.Dispatch(ActionResize{W: w, H: h})
	send := func(ev ui.Event) { a.Dispatch(ActionEvent{SessionID: "S1", Event: ev}) }
	send(ui.Event{Kind: ui.KindSessionStart, Posture: "dev", Model: "claude-opus", WorkspaceRoot: "/home/u/proj", GitBranch: "main",
		Weakened: []string{"harness.posture=dev (env)"}})
	send(ui.Event{Kind: ui.KindTurnStart, Text: "fix the bug"})
	for i := range 20 {
		id := fmt.Sprint("c", i)
		send(ui.Event{Kind: ui.KindToolStart, CallID: id, Tool: "devcouncil_read_file", Arguments: fmt.Appendf(nil, `{"path":"pkg/f%d.go"}`, i)})
		if deg := caveat(i); len(deg) > 0 {
			send(ui.Event{Kind: ui.KindPolicy, CallID: id, Tool: "devcouncil_read_file", QualificationKind: ui.QualificationDegraded, Degraded: deg})
		}
		send(ui.Event{Kind: ui.KindToolResult, CallID: id, Tool: "devcouncil_read_file", Text: "package x\nfunc a() {}\n"})
	}
	send(ui.Event{Kind: ui.KindText, Text: "All done."})
	v := currentView(t, a)
	v.Scroll.StackWork = true
	return v
}

func unrunRows(a *App, v *AgentView) string {
	return strings.Join(renderAllRows(v.Scroll, a.Theme, 100), "\n")
}

func TestRepeatedUnrunCheckIsDrawnOnceWithCount(t *testing.T) {
	for _, vb := range []Verbosity{VerbosityQuiet, VerbosityVerbose} {
		a, _ := newTestApp()
		v := noisySession(t, a, 100, 30, always(staleGraph))
		v.Scroll.Verbosity = vb
		text := unrunRows(a, v)
		if strings.Count(text, staleGraph) != 1 || !strings.Contains(text, "checks that did not run: "+staleGraph+" ×20") {
			t.Errorf("%v: want one full row counted ×20:\n%s", vb, text)
		}
		if !strings.Contains(text, "20 unchecked") {
			t.Errorf("%v: the capsule header does not count the unchecked calls:\n%s", vb, text)
		}
	}
}

// Everything the counted row stands for is still there: unfolded in place, and
// in the open capsule one row per call.
func TestRepeatedUnrunCheckReachesEveryCall(t *testing.T) {
	a, _ := newTestApp()
	v := noisySession(t, a, 100, 30, always("diff_coverage", "secret_scan"))
	s := v.Scroll
	if text := unrunRows(a, v); strings.Count(text, "did not run") != 1 || !strings.Contains(text, "2 caveats") || !strings.Contains(text, "×20") {
		t.Fatalf("want one counted row:\n%s", text)
	}
	first, header := -1, -1
	for i, e := range s.entries {
		if s.capsuleOf(i) == i {
			header = i
		}
		if e.Event.Kind == ui.KindPolicy && first < 0 {
			first = i
		}
	}
	for i, e := range s.entries {
		if e.Event.Kind == ui.KindPolicy && s.stopSelectable(i, false) != (i == first) {
			t.Fatalf("entry %d: the keyboard must stop on the counted row and no hidden one", i)
		}
	}
	s.selected, s.selectedHeader = first, false
	if !s.ToggleFold() {
		t.Fatal("the counted row does not unfold")
	}
	if text := unrunRows(a, v); strings.Count(text, "secret_scan") != 1 || strings.Count(text, "diff_coverage") != 1 || !strings.Contains(text, "×20") {
		t.Fatalf("unfolded, the row must name each check once and keep its count:\n%s", text)
	}
	s.ToggleFold()
	if !s.ToggleCapsule(header) {
		t.Fatal("the capsule does not open")
	}
	s.selected, s.selectedHeader = first, false
	s.ToggleFold()
	if text := unrunRows(a, v); strings.Count(text, "secret_scan") != 20 {
		t.Fatalf("the open capsule must reach every call:\n%s", text)
	}
	s.ToggleFold()
	if text := unrunRows(a, v); strings.Count(text, "did not run") != 1 || !strings.Contains(text, "×20") {
		t.Fatalf("folded again, want one counted row:\n%s", text)
	}
}

// Only the same words from the same agent are one row.
func TestDistinctUnrunChecksKeepTheirRows(t *testing.T) {
	a, _ := newTestApp()
	v := noisySession(t, a, 100, 30, func(i int) []string { return []string{fmt.Sprintf("commit.scan.skipped: f%d.go", i%4)} })
	v.Scroll.Append(ui.Event{Kind: ui.KindToolStart, CallID: "x", Tool: "devcouncil_read_file"})
	for _, ev := range []ui.Event{
		{Agent: "reader", Degraded: []string{staleGraph}},
		{Agent: "tests", Degraded: []string{staleGraph}},
		{Rule: "verify.check", Severity: "soft", Degraded: []string{staleGraph}},
		{GrantID: "G-1", GrantedBy: "operator", Degraded: []string{staleGraph}},
		{Weakened: []string{"sandbox=off"}, Degraded: []string{staleGraph}},
		{Text: "a stage panicked", Degraded: []string{staleGraph}},
	} {
		ev.Kind = ui.KindPolicy
		v.Scroll.Append(ev)
	}
	text := unrunRows(a, v)
	for i := range 4 {
		if want := fmt.Sprintf("commit.scan.skipped: f%d.go ×5", i); !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
	if n := strings.Count(text, staleGraph); n != 6 {
		t.Errorf("%d rows for 6 different decisions:\n%s", n, text)
	}
}

func TestInspectorStepsCountsARepeatedUnrunCheck(t *testing.T) {
	a, _ := newTestApp()
	v := noisySession(t, a, 100, 30, always(staleGraph))
	ins := NewInspector()
	ins.Open, ins.Tab = true, TabSteps
	r := render.Rect{W: 70, H: 60}
	b := render.NewBuffer(r.W, r.H)
	ins.Draw(b, r, a.Theme, v, true)
	if frame := rectString(b, r); strings.Count(frame, staleGraph) != 1 || !strings.Contains(frame, "×20") {
		t.Fatalf("Steps must count the repeats on one row:\n%s", frame)
	}
}

func TestFoldedUnrunPolicyHasNoBlankHeadline(t *testing.T) {
	th := unicodeDark()
	for _, tc := range []struct {
		name  string
		ev    ui.Event
		folds bool
	}{
		{"one check", ui.Event{Degraded: []string{staleGraph}}, false},
		{"a list", ui.Event{Degraded: []string{staleGraph, "secret_scan"}}, true},
		{"a child's", ui.Event{Agent: "reader", Degraded: []string{"secret scan could not run: dcverify was not found"}}, false},
		{"a grant", ui.Event{GrantID: "G-1", GrantedBy: "operator"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.ev.Kind = ui.KindPolicy
			s := NewScrollback()
			s.StackWork = true
			s.Append(tc.ev)
			rows := renderAllRows(s, th, 44)
			if len(rows) == 0 || !strings.ContainsAny(rows[0], "abcdefghijklmnopqrstuvwxyz") {
				t.Fatalf("the headline is blank: %q", rows)
			}
			if got := strings.Contains(rows[0], th.Glyphs().Collapsed+" "); got != tc.folds {
				t.Errorf("fold mark drawn = %v, want %v: %q", got, tc.folds, rows)
			}
			if strings.Contains(strings.Join(rows, ""), "…") {
				t.Errorf("the check is cut: %q", rows)
			}
		})
	}
}

func TestStrictBannerKeepsUnrunCountWhenNarrow(t *testing.T) {
	for _, w := range []int{100, 80, 60, 40} {
		a, _ := newTestApp()
		v := noisySession(t, a, w, 24, always(staleGraph))
		v.Status.Weakened = append(v.Status.Weakened, "sandbox=off")
		var row string
		for _, r := range screen(a, w, 24) {
			if strings.Contains(r, "not a strict run") || strings.Contains(r, "not strict") {
				row = r
			}
		}
		if !strings.Contains(row, "1 check") {
			t.Errorf("width %d: banner lost the unrun check: %q", w, row)
		}
		if w >= 60 && !strings.Contains(row, "not a strict run") {
			t.Errorf("width %d: %q", w, row)
		}

		b := render.NewBuffer(w, 1)
		DrawStrictBanner(b, b.Bounds(), Dark(), Status{Posture: "yolo", Degraded: []string{staleGraph}, Weakened: []string{"sandbox=off"}, Grants: 1})
		if row := rectString(b, b.Bounds()); !strings.Contains(row, "1 check") || !strings.Contains(row, "all gates off") {
			t.Errorf("width %d: yolo banner = %q", w, row)
		}
	}
}

func TestUnrunCountIsChecksNotWordings(t *testing.T) {
	a, _ := newTestApp()
	v := noisySession(t, a, 100, 30, func(i int) []string {
		return []string{fmt.Sprintf("%d unrecorded site(s) in code graph", 119-(i+10)%20)}
	})
	if _, why := v.Status.StrictSummary(); !strings.Contains(why, "1 check could not run") {
		t.Fatalf("one check with a varying number is counted per wording: %q", why)
	}
	if d := v.Status.Degraded; len(d) != 1 || !strings.HasPrefix(d[0], "119 ") {
		t.Fatalf("the largest count must be the one kept: %q", d)
	}
	// A number anywhere else may be what tells two checks apart.
	a, _ = newTestApp()
	v = noisySession(t, a, 100, 30, func(i int) []string { return []string{fmt.Sprintf("commit.scan.oversized: v%d.bin", i%3)} })
	if d := v.Status.Degraded; len(d) != 3 {
		t.Fatalf("distinct checks were merged: %q", d)
	}
}

func TestCheckThatRanAndFailedIsNotCalledUnrun(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindNotice,
		Text:     "the end-of-turn check failed on this turn's changes — the work is not verified",
		Degraded: []string{"end-of-turn check failed"}}})
	v := currentView(t, a)
	text := unrunRows(a, v)
	strict, why := v.Status.StrictSummary()
	if strings.Contains(text, "did not run") || strings.Contains(why, "could not run") {
		t.Fatalf("a check that ran and failed is reported as not run:\n%s\nbanner: %s", text, why)
	}
	if strict || !strings.Contains(why, "1 caveat") || !strings.Contains(text, "not a clean result: end-of-turn check failed") {
		t.Fatalf("the failure must still disqualify the run:\n%s\nbanner: %s", text, why)
	}

	// Beside a check that did not run, each keeps its own label and count.
	v.Apply(ui.Event{Kind: ui.KindNotice, Text: "mixed", Degraded: []string{"secret_scan", "tool call arguments repaired"}})
	if _, why = v.Status.StrictSummary(); !strings.Contains(why, "1 check could not run; 2 caveats") {
		t.Fatalf("banner: %s", why)
	}
	text = unrunRows(a, v)
	for _, want := range []string{"checks that did not run: 1 caveat", "not a clean result: 1 caveat"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
}

func TestNarrowFooterKeepsAKeyHint(t *testing.T) {
	a, _ := newTestApp()
	noisySession(t, a, 40, 12, always())
	rows := screen(a, 40, 12)
	if foot := rows[len(rows)-1]; !strings.Contains(foot, "F1") || !strings.Contains(foot, "dev") {
		t.Fatalf("the footer must name a key and the posture: %q", foot)
	}
}
