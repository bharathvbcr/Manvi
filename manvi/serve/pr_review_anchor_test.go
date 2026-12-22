package serve

import (
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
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
		{"a.go", 11, "", false}, // the prompt asks for the quote; none is no proof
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

// The diff shows reviewers no line numbers, so they count from the hunk header
// and miss by a few. The quote is the evidence: when it names exactly one shown
// line of the file, the finding moves there. A quote that could be several lines
// is settled only by a strictly nearest one, and otherwise proves nothing.
func TestPRDiffAnchorsLocateAMisnumberedFindingByItsQuote(t *testing.T) {
	diff := "diff --git a/k.rs b/k.rs\nnew file mode 100644\n--- /dev/null\n+++ b/k.rs\n" +
		"@@ -0,0 +1,9 @@\n" +
		"+fn walk() {\n" + // 1
		"+    let mut steps = 0usize;\n" + // 2
		"+    loop {\n" + // 3
		"+        steps += 1;\n" + // 4
		"+        if steps.is_multiple_of(512) { break; }\n" + // 5
		"+    }\n" + // 6
		"+    let total = steps + 1;\n" + // 7
		"+    let total = steps + 1;\n" + // 8
		"+}\n" // 9
	a := prDiffAnchors(diff)
	cases := []struct {
		name  string
		line  int
		quote string
		want  int
		ok    bool
	}{
		{"exact line kept", 4, "steps += 1;", 4, true},
		{"off by two, unique quote", 2, "if steps.is_multiple_of(512)", 5, true},
		{"cites a blank or missing line", 40, "let mut steps = 0usize;", 2, true},
		{"cites line zero", 0, "steps.is_multiple_of(512) { break; }", 5, true},
		{"repeated quote, nearest below", 9, "let total = steps + 1;", 8, true},
		{"repeated quote, nearest above", 0, "let total = steps + 1;", 7, true},
		{"too short to identify", 1, "steps", 0, false},
		{"quote not on any shown line", 3, "let removed = 1;", 0, false},
		{"empty quote", 4, "", 0, false},
	}
	for _, c := range cases {
		got, ok := a.locate("k.rs", c.line, c.quote)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s: locate(%d, %q) = %d, %v; want %d, %v", c.name, c.line, c.quote, got, ok, c.want, c.ok)
		}
	}
	if _, ok := a.locate("other.rs", 2, "let mut steps = 0usize;"); ok {
		t.Error("a quote is only looked for in the file the finding names")
	}
	// Reviewers quote blocks as often as lines. A block holds where its lines
	// run consecutively on shown lines, and the finding keeps its cited line
	// when that lies inside the block, else moves to the block's first line.
	blocks := []struct {
		name  string
		line  int
		quote string
		want  int
		ok    bool
	}{
		{"block containing the cited line", 4, "    loop {\n        steps += 1;\n        if steps.is_multiple_of(512) { break; }", 4, true},
		{"block away from the cited line", 30, "    loop {\n        steps += 1;", 3, true},
		{"block with blank lines and CRLF", 1, "\r\n    loop {\r\n\r\n        steps += 1;\r\n", 3, true},
		{"block partial at its ends", 9, "is_multiple_of(512) { break; }\n    }\n    let total = steps", 5, true},
		{"block out of order", 3, "        steps += 1;\n    loop {", 0, false},
		{"block with a line not shown", 3, "    loop {\n        steps += 2;", 0, false},
		{"block of braces only", 6, "    }\n}", 0, false},
		{"block running past the hunk", 8, "    let total = steps + 1;\n}\nfn after() {}", 0, false},
	}
	for _, c := range blocks {
		got, ok := a.locate("k.rs", c.line, c.quote)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s: locate(%d) = %d, %v; want %d, %v", c.name, c.line, got, ok, c.want, c.ok)
		}
	}
	// A genuine tie: the same text two lines either side of the cited line.
	tie := prDiffAnchors("diff --git a/t.go b/t.go\n--- a/t.go\n+++ b/t.go\n@@ -0,0 +1,5 @@\n" +
		"+return errSomethingBad\n+a\n+b\n+c\n+return errSomethingBad\n")
	if got, ok := tie.locate("t.go", 3, "return errSomethingBad"); ok {
		t.Errorf("an equidistant tie chose line %d; it must prove nothing", got)
	}
}

// A caller's persona prompt may spell out its own finding format, and a format
// without `quote` was measured to get no quote back from any reviewer, which
// leaves every finding unanchored. The quote is this op's own contract, so the
// request states it whatever the persona says, and states it last.
func TestPRReviewRequestAlwaysAsksForTheQuote(t *testing.T) {
	custom := PRReviewPersona{
		ID: "c", Persona: "custom", Model: "m", MaxTokens: 10,
		SystemPrompt: `Return ONLY JSON {"findings":[{"path":"...","line":1,"summary":"..."}]}.`,
	}
	req := prReviewRequest(custom, "diff")
	if !strings.HasPrefix(req.System, custom.SystemPrompt) {
		t.Fatalf("the persona's own prompt must lead: %q", req.System)
	}
	if !strings.HasSuffix(strings.TrimSpace(req.System), prQuoteRequirement) || !strings.Contains(prQuoteRequirement, `"quote"`) {
		t.Fatalf("system prompt does not end with the quote requirement: %q", req.System)
	}
	for _, p := range defaultPRReviewPersonas() {
		if n := strings.Count(prReviewRequest(p, "diff").System, prQuoteRequirement); n != 1 {
			t.Fatalf("persona %s: requirement appears %d times", p.ID, n)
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

// A file whose redaction kept its line numbering answers for the redacted
// text; one where redaction joined lines is left out rather than misnumbered.
func TestPRRedactedAnchorsKeepOnlyFilesWhoseNumberingSurvived(t *testing.T) {
	raw := prDiffAnchors("diff --git a/k.go b/k.go\n--- a/k.go\n+++ b/k.go\n@@ -0,0 +1,2 @@\n+const key = \"AKIASECRETSECRET1234\"\n+func K() {}\n" +
		"diff --git a/p.pem b/p.pem\n--- a/p.pem\n+++ b/p.pem\n@@ -0,0 +1,4 @@\n+-----BEGIN KEY-----\n+abc\n+-----END KEY-----\n+tail line here\n")
	redacted := "diff --git a/k.go b/k.go\n--- a/k.go\n+++ b/k.go\n@@ -0,0 +1,2 @@\n+const key = \"[REDACTED:aws-key]\"\n+func K() {}\n" +
		"diff --git a/p.pem b/p.pem\n--- a/p.pem\n+++ b/p.pem\n@@ -0,0 +1,4 @@\n+[REDACTED:private-key]\n+tail line here\n"
	got := prRedactedAnchors(raw, redacted)
	if line, ok := got.locate("k.go", 1, `const key = "[REDACTED:aws-key]"`); !ok || line != 1 {
		t.Fatalf("redacted quote located at %d (ok %v), want line 1", line, ok)
	}
	if _, ok := got["p.pem"]; ok {
		t.Fatalf("p.pem's redaction joined lines, so its numbering cannot be trusted: %v", got["p.pem"])
	}
}

func TestPRDiffAnchorsRelaxedPrefixesWhitespaceAndShortCitedQuotes(t *testing.T) {
	diff := "diff --git a/retry.py b/retry.py\n--- a/retry.py\n+++ b/retry.py\n" +
		"@@ -10,4 +10,5 @@ def wait_exponential(attempt):\n" +
		" def wait_exponential(attempt):\n" + // 10
		"-    return 2 ** attempt\n" +
		"+    exp = 2 ** (attempt - 1)\n" + // 11
		"+    if   exp   <   0:\n" + // 12
		"+        return 0  # underflow guard\n" + // 13
		"+    return exp\n" // 14
	a := prDiffAnchors(diff)

	cases := []struct {
		name  string
		line  int
		quote string
		want  int
		ok    bool
	}{
		{"plus-prefixed quote", 11, "+    exp = 2 ** (attempt - 1)", 11, true},
		{"numbered plus-prefixed quote", 11, "L11: +    exp = 2 ** (attempt - 1)", 11, true},
		{"bare line number prefix quote", 11, "11: +    exp = 2 ** (attempt - 1)", 11, true},
		{"pipe line number prefix quote", 11, "11 | exp = 2 ** (attempt - 1)", 11, true},
		{"internal whitespace normalized", 12, "if exp < 0:", 12, true},
		{"short quote unique on exact cited line", 13, "return 0", 13, true},
		{"short quote on wrong cited line rejected", 10, "return 0", 0, false},
		{"short quote ambiguous across lines rejected", 13, "return", 0, false},
		{"short quote too short rejected", 11, "exp", 0, false},
		{"removed line with plus prefix still rejected", 11, "+    return 2 ** attempt", 0, false},
		{"empty quote after stripping prefix rejected", 11, "L11: +", 0, false},
		{"multiline block with diff and line prefixes", 12, "L11: +    exp = 2 ** (attempt - 1)\nL12: +    if exp < 0:", 12, true},
	}
	for _, c := range cases {
		got, ok := a.locate("retry.py", c.line, c.quote)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s: locate(%d, %q) = %d, %v; want %d, %v", c.name, c.line, c.quote, got, ok, c.want, c.ok)
		}
	}
}

func TestBuildIsolatedPersonaPromptRendersNumberedDiffLines(t *testing.T) {
	rawDiff := "diff --git a/a.go b/a.go\nindex 1..2 100644\n--- a/a.go\n+++ b/a.go\n" +
		"@@ -10,3 +10,3 @@ func A() {\n context\n-old\n+new\n tail\n"
	scope := prDiffScope{DiffText: rawDiff}
	prompt := buildIsolatedPersonaPrompt(PRReviewPersona{Persona: "p"}, prResolvedRubric{}, PRReviewParams{}, scope, prgate.Report{}, prContextView{}, "")

	if scope.DiffText != rawDiff {
		t.Fatalf("buildIsolatedPersonaPrompt mutated scope.DiffText")
	}
	for _, want := range []string{"L10:  context", "\n-old\n", "L11: +new", "L12:  tail"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing expected numbered diff line %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "L10: -old") || strings.Contains(prompt, "L11: -old") {
		t.Errorf("removed line should not carry a new-side line number:\n%s", prompt)
	}
	if !strings.Contains(prQuoteRequirement, "L42:") {
		t.Errorf("prQuoteRequirement should explain the L<line>: numbered diff format: %q", prQuoteRequirement)
	}
}

func TestPRReviewAnchorsBPrefixedPathsAndPlusPrefixedQuotes(t *testing.T) {
	root, base, head1, _ := makeTestGitRepo(t)
	mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(idx int) string {
		if idx == 0 {
			return `{"summary":"s","findings":[` +
				`{"id":"f1","severity":"major","category":"correctness","confidence":"high","path":"b/a.go","line":3,"quote":"+func A() int { return 10 }","summary":"b-prefixed path and plus-prefixed quote"}]}`
		}
		return `{"summary":"s","findings":[` +
			`{"id":"f2","severity":"nit","category":"maintainability","confidence":"medium","path":"./a.go","line":3,"quote":"return 10","summary":"short unique quote on exact cited line"}]}`
	})
	res := reviewOutcome(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head1})
	if len(res.UnanchoredFindings) != 0 {
		t.Fatalf("expected 0 unanchored findings, got %v (record: %+v)", res.UnanchoredFindings, res.ReviewRecord.Findings)
	}
	if len(res.Comments) != 2 {
		t.Fatalf("expected 2 anchored inline comments, got %+v", res.Comments)
	}
	for _, c := range res.Comments {
		if c.Path != "a.go" || c.Line != 3 {
			t.Errorf("comment = %+v, want Path=a.go Line=3", c)
		}
	}
}
