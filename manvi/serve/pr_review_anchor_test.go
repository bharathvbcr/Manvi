package serve

import (
	"slices"
	"testing"
)

func TestPRDiffAnchorsHoldOnlyShownNewSideLines(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\nindex 1..2 100644\n--- a/a.go\n+++ b/a.go\n" +
		"@@ -10,3 +10,3 @@ func A() {\n context\n-old\n+new\n tail\n" +
		"@@ -40 +40,2 @@\n+x\n+y\n" +
		"\n=== widened heading ===\n"
	a := prDiffAnchors(diff)
	want := map[int]string{10: "context", 11: "new", 12: "tail", 40: "x", 41: "y"}
	if len(a["a.go"]) != len(want) {
		t.Fatalf("anchors = %v, want %v", a["a.go"], want)
	}
	for n, text := range want {
		if a["a.go"][n] != text {
			t.Fatalf("line %d = %q, want %q (all: %v)", n, a["a.go"][n], text, a["a.go"])
		}
	}
	cases := []struct {
		path  string
		line  int
		quote string
		ok    bool
	}{
		{"a.go", 11, "", true},
		{"a.go", 11, "  new ", true},
		{"a.go", 11, "old", false},    // quotes the removed line
		{"a.go", 10, "con", false},    // too short to identify a line
		{"a.go", 10, "context", true}, // the whole line
		{"a.go", 0, "", false},        // used to be clamped to line 1
		{"a.go", 13, "", false},       // past the hunk
		{"b.go", 11, "", false},       // a file never shown
	}
	for _, c := range cases {
		if got := a.holds(c.path, c.line, c.quote); got != c.ok {
			t.Errorf("holds(%s, %d, %q) = %v, want %v", c.path, c.line, c.quote, got, c.ok)
		}
	}
}

// A comment on a guessed line is a wrong comment. Findings that point at no
// shown line, or quote something else, stay in the record and get none.
func TestPRReviewPlacesInlineCommentsOnlyOnShownLines(t *testing.T) {
	root, base, head1, _ := makeTestGitRepo(t)
	mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(idx int) string {
		if idx == 0 {
			return `{"summary":"s","findings":[` +
				`{"id":"ok","severity":"nit","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"anchored"},` +
				`{"id":"zero","severity":"nit","path":"a.go","line":0,"summary":"no line"},` +
				`{"id":"far","severity":"nit","path":"a.go","line":99,"summary":"past the file"}]}`
		}
		return `{"summary":"s","findings":[` +
			`{"id":"misquote","severity":"nit","path":"a.go","line":3,"quote":"func A() int { return 1 }","summary":"quotes the old line"},` +
			`{"id":"elsewhere","severity":"nit","path":"z.go","line":1,"summary":"never shown"}]}`
	})
	res := reviewOutcome(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head1})
	if len(res.Comments) != 1 || res.Comments[0].Line != 3 || res.Comments[0].Path != "a.go" {
		t.Fatalf("comments = %+v, want one on a.go:3", res.Comments)
	}
	if len(res.ReviewRecord.Findings) != 5 {
		t.Fatalf("record findings = %d, want all 5 kept", len(res.ReviewRecord.Findings))
	}
	anchoredID := ""
	for _, f := range res.ReviewRecord.Findings {
		if f.Summary == "anchored" {
			anchoredID = f.ID
		}
	}
	if len(res.UnanchoredFindings) != 4 || anchoredID == "" || slices.Contains(res.UnanchoredFindings, anchoredID) {
		t.Fatalf("unanchored = %v (record %+v)", res.UnanchoredFindings, res.ReviewRecord.Findings)
	}
}
