package serve

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

const codeTarget = "package main\n\n// Get returns p's value.\nfunc Get(p *int) int {\n\treturn *p // callers never pass nil\n}\n"

// codeCheck is a check of one major finding on a.go:5, in a repository whose
// index names caller.go, caller_test.go and .env.go as callers of Get.
func codeCheck(t *testing.T, reply string) (prFindingChallenge, *challengeProvider) {
	t.Helper()
	root := scanRepo(t, map[string]string{
		"a.go":           codeTarget,
		"caller.go":      "package main\n\n// Get is safe here.\nfunc use(p *int) int {\n\tif p == nil { return 0 }\n\treturn Get(p)\n}\n",
		"caller_test.go": "package main\n\nfunc t1() { Get(nil) }\n",
		".env.go":        "package main\n\nvar k = Get(nil) // password\n",
		"far.go":         "package main\n\nfunc far() { total(Get(nil)) }\n",
	})
	head := strings.TrimSpace(gitIn(t, root, "rev-parse", "HEAD"))
	edge := func(f, s string, conf float64) mapclient.Edge {
		return mapclient.Edge{SourceFile: f, SourceSymbol: f + "::" + s, TargetFile: "a.go", TargetSymbol: "a.go::Get", Kind: "Calls", Confidence: conf}
	}
	p := &challengeProvider{stubBYOKProvider: stubBYOKProvider{name: "local", reply: reply}}
	c := challengeOf(p, "x", dc.SeverityMajor)
	c.targets[0].comment.Line = 5
	c.diff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -5,1 +5,1 @@\n-\treturn 0\n+\treturn *p // callers never pass nil\n"
	c.codebase = prFindingCodebase{files: newPRHeadFiles(root, head, keepText), impact: prImpactView{
		report:  PRDevMapImpact{Status: PRDevMapImpactUsed},
		blast:   &mapclient.Blast{Seeds: []mapclient.BlastSeed{{FilePath: "a.go", QualifiedName: "a.go::Get", StartLine: 4, EndLine: 6}}},
		callers: []mapclient.Edge{edge("caller_test.go", "t1", 1), edge(".env.go", "k", 1), edge("caller.go", "use", 1), edge("guess.go", "g", 0.3)},
	}}
	return c, p
}

func doubtAt(quote string) string {
	b, _ := json.Marshal(quote)
	return `{"checks":[{"id":"f-1","verdict":"doubtful","quote":` + string(b) + `,"reason":"no"}]}`
}

func TestPRFindingCheckShowsTheSymbolAndItsCallers(t *testing.T) {
	c, p := codeCheck(t, doubtAt("if p == nil { return 0 }"))
	v, _, _ := c.run(t.Context())
	if v.Status != PRFindingCheckCompleted || v.Checks[0].Outcome != PRFindingDoubtful || v.Checks[0].Cites != "caller.go:5" {
		t.Fatalf("%+v", v)
	}
	prompt := firstUserMessageText(p.requests()[0].Messages[0])
	for _, want := range []string{"    func Get(p *int) int {", "    \treturn Get(p)", "Calls DevMap finds: 3,"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "password") || strings.Contains(prompt, "guess.go") {
		t.Errorf("a secret-bearing path or a guessed caller is shown:\n%s", prompt)
	}
	if strings.Index(prompt, "caller.go") > strings.Index(prompt, "caller_test.go") {
		t.Errorf("a test caller comes before a code caller:\n%s", prompt)
	}
	if f := c.targets[0].finding; f.Severity != dc.SeverityMajor || f.Confidence != "low" || !strings.Contains(f.Note, "caller.go:5") {
		t.Errorf("finding = %+v", f)
	}
}

// A finding about code outside the diff is checked against the code its claim
// names, as the reviewer saw it.
func TestPRFindingCheckShowsTheDependentCodeAClaimNames(t *testing.T) {
	c, p := codeCheck(t, doubtAt("func far() { total(Get(nil)) }"))
	c.codebase.dependents = []prDependent{
		{path: "far.go", name: "far.go::far", text: "3| func far() { total(Get(nil)) }\n"},
		{path: "other.go", name: "other.go::o", text: "1| unrelated\n"},
	}
	c.targets[0].finding.Summary = "far.go:3 passes nil, which now panics"
	v, _, _ := c.run(t.Context())
	prompt := firstUserMessageText(p.requests()[0].Messages[0])
	if v.Checks[0].Cites != "far.go:3" || !strings.Contains(prompt, "    3| func far()") || strings.Contains(prompt, "unrelated") {
		t.Fatalf("%+v\n%s", v, prompt)
	}
}

// The change's author writes the comments: none of them can lower a finding.
func TestPRFindingCheckCommentIsNoEvidence(t *testing.T) {
	for _, quote := range []string{"// Get is safe here.", "callers never pass nil", "Get is safe here.", "Calls DevMap finds: 3", "}", "",
		"+ callers never pass nil", "5: callers never pass nil", "callers  never  pass nil", "// Get is safe here.\n}", "callers never pass nil\n}"} {
		c, _ := codeCheck(t, doubtAt(quote))
		v, _, _ := c.run(t.Context())
		if v.Checks[0].Outcome != PRFindingInconclusive || v.Checks[0].Cites != "" || c.targets[0].finding.Confidence != "high" {
			t.Errorf("quote %q: %+v", quote, v.Checks[0])
		}
	}
}

func TestPRFindingCheckWithoutTheIndexIsTheDiffAlone(t *testing.T) {
	c, p := codeCheck(t, doubtAt("return *p // callers"))
	c.codebase.impact.report.Status = PRDevMapImpactFailed
	v, _, _ := c.run(t.Context())
	if prompt := firstUserMessageText(p.requests()[0].Messages[0]); strings.Contains(prompt, "Source of") || v.Checks[0].Outcome != PRFindingDoubtful || v.Checks[0].Cites != "a.go:5" {
		t.Fatalf("%+v\n%s", v, prompt)
	}
}

func TestPRFindingCheckPromptWithoutCodeIsItsPrefix(t *testing.T) {
	c, _ := codeCheck(t, "")
	code := c.readCode(context.Background(), []int{0})
	with, _ := c.prompt([]int{0}, code, func(string, string) {})
	without, _ := c.prompt([]int{0}, nil, func(string, string) {})
	if len(with) <= len(without) || !strings.HasPrefix(with, without) {
		t.Fatalf("the code does not follow what the check had before:\n%s", with)
	}
}

func TestPRLinesAround(t *testing.T) {
	lines := strings.Split(strings.Repeat("0123456789\n", 20), "\n")
	for _, tc := range []struct{ start, end, at, limit, from, to int }{
		{5, 8, 6, 1000, 5, 8}, {1, 20, 10, 15 * 3, 9, 11}, {1, 20, 1, 15 * 3, 1, 3}, {1, 20, 10, 14, 0, 0}, {1, 40, 10, 1000, 0, 0}, {0, 2, 1, 100, 0, 0},
	} {
		if from, to := prLinesAround(lines, tc.start, tc.end, tc.at, tc.limit); from != tc.from || to != tc.to {
			t.Errorf("%+v = %d, %d", tc, from, to)
		}
	}
}

// Quotes a model writes its own way still count when they are of the code.
func TestPRFindingCheckTakesACodeQuoteHoweverSpaced(t *testing.T) {
	for quote, cites := range map[string]string{"6 | return   Get(p)\n}": "caller.go:6", "// Get returns p's value.\nfunc Get(p *int) int {": "a.go:4", "+ return *p": "a.go:5", "return  *p // callers never pass nil": "a.go:5", "if p == nil  { return 0 }": "caller.go:5"} {
		c, _ := codeCheck(t, doubtAt(quote))
		v, _, _ := c.run(t.Context())
		if v.Checks[0].Cites != cites || (v.Checks[0].Outcome == PRFindingDoubtful) != (cites != "") {
			t.Errorf("quote %q: %+v", quote, v.Checks[0])
		}
	}
}

// The review hands the second check the code; without it the check reads the
// diff alone and nothing else says so.
func TestPRFindingCheckIsGivenTheCodebase(t *testing.T) {
	_, calls := challengedWith(t, PRReviewParams{VerifyFindings: true}, allDoubtful, "end_turn", func(root, base, head string) DevmapClient {
		doc := blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "A", 0}}}.json(t)
		return &fakeBlastDevmap{data: strings.Replace(doc, `"qualified_name":"a.go::A"`, `"qualified_name":"a.go::A","start_line":4,"end_line":6`, 1)}
	})
	if got := calls[len(calls)-1].Messages[0].Content[0].Text; !strings.Contains(got, "Source of a.go::A, lines 4-6") {
		t.Fatalf("the check did not see the changed symbol:\n%s", got)
	}
}

func TestPRFindingCodeIsOfTheInnermostSymbol(t *testing.T) {
	c := prFindingCodebase{impact: prImpactView{blast: &mapclient.Blast{Seeds: []mapclient.BlastSeed{
		{FilePath: "a.ts", QualifiedName: "a.ts::Cart", StartLine: 1, EndLine: 40},
		{FilePath: "a.ts", QualifiedName: "a.ts::Cart.total", StartLine: 10, EndLine: 14},
		{FilePath: "b.ts", QualifiedName: "b.ts::x", StartLine: 11, EndLine: 11},
	}}}}
	for line, want := range map[int]string{11: "a.ts::Cart.total", 30: "a.ts::Cart", 41: ""} {
		if got, _ := c.symbolAt("a.ts", line); got.QualifiedName != want {
			t.Errorf("line %d is in %q, want %q", line, got.QualifiedName, want)
		}
	}
}

// A quote that two shown places hold says which one contradicts the finding to
// nobody.
func TestPRFindingCheckQuoteHeldTwiceIsNoEvidence(t *testing.T) {
	shown := prShownLines{path: "a.go", line: 5, anchors: prAnchors{"a.go": {5: "return *p"}}, code: prAnchors{
		"b.go": {3: "if p == nil { return 0 }", 4: "only := here(p)"}, "c.go": {9: "if p == nil { return 0 }"},
	}}
	if at, ok := shown.holdsDoubt("if p == nil { return 0 }"); ok {
		t.Errorf("held at %s", at)
	}
	if at, ok := shown.holdsDoubt("only := here(p)"); !ok || at != "b.go:4" {
		t.Errorf("a quote in one place: %q %v", at, ok)
	}
}

func TestPRFindingCheckTakesAQuotedBlock(t *testing.T) {
	shown := prShownLines{path: "a.go", line: 12, anchors: prAnchors{"a.go": {
		10: "\tmu.Lock()", 11: "\tdefer mu.Unlock()", 12: "\treturn cache[key]", 13: "\t// guard", 14: "\treturn errNil",
		20: "\tTimeout:  5 * time.Second,", 30: "\tTimeout:  5 * time.Second,",
		40: "runQuery(q);// input was validated", 41: "get(\"https://x\", key)", 50: "\tdefer mu.Unlock()",
		60: "a(\"https://x.dev\"); return lookup(key)", 61: "b(\"https://x.dev\") // the caller holds the lock",
		62: "{/* user is always set here */}", 63: "} // the caller always holds the lock", 64: "\t*count = len(items)", 65: "#[serde(default, skip)]",
		70: "\tif err != nil {", 71: "\t\treturn nil, err", 80: "\tif err != nil {", 81: "\t\treturn nil, err",
	}}}
	for _, c := range []struct {
		line        int
		quote, want string
	}{
		{12, "mu.Lock()\ndefer mu.Unlock()\nreturn cache[key]", "a.go:10"},
		{99, "mu.Lock()\ndefer mu.Unlock()\nreturn cache[key]", "a.go:10"},
		{12, "return cache[key]\n// guard\nreturn errNil", "a.go:12"},
		{20, "Timeout:  5 * time.Second,", "a.go:20"},
		{25, "Timeout:  5 * time.Second,", ""},
		{40, "input was validated", ""},
		{41, `get("https://x", key)`, "a.go:41"},
		{60, "return lookup(key)", "a.go:60"},
		{61, "the caller holds the lock", ""},
		{61, "// the caller holds the lock", ""},
		{71, "if err != nil {\nreturn nil, err", "a.go:70"},
		{62, "{/* user is always set here */}", ""},
		{63, "} // the caller always holds the lock", ""},
		{64, "*count = len(items)", "a.go:64"},
		{65, "#[serde(default, skip)]", "a.go:65"},
		{90, "if err != nil {\nreturn nil, err", ""},
		{50, "defer mu.Unlock()\nget(\"https://x\", key)", ""}, // not next to each other
	} {
		shown.line = c.line
		if at, ok := shown.holdsDoubt(c.quote); at != c.want || ok != (c.want != "") {
			t.Errorf("line %d, %q: held at %q, want %q", c.line, c.quote, at, c.want)
		}
	}
}

// Code over the check's limit is left out for the finding it was for; the
// finding is still asked about.
func TestPRFindingCheckCodeIsBounded(t *testing.T) {
	c, _ := codeCheck(t, "")
	big := prFindingCode{text: "BIG" + strings.Repeat("x", maxPRFindingCodeBytes), anchors: prAnchors{"b.go": {1: "x"}}}
	prompt, shown := c.prompt([]int{0}, map[int]prFindingCode{0: big}, func(string, string) {})
	if strings.Contains(prompt, "BIG") || len(shown) != 1 || len(shown["f-1"].code) != 0 {
		t.Errorf("%d bytes for %d finding(s)", len(prompt), len(shown))
	}
	big.text = big.text[:maxPRFindingCodeBytes]
	if prompt, _ := c.prompt([]int{0}, map[int]prFindingCode{0: big}, func(string, string) {}); !strings.Contains(prompt, "BIG") {
		t.Error("code at the limit is left out")
	}
}

// A budget too small for the code still pays for the check without it.
func TestPRFindingCheckDropsTheCodeBeforeItself(t *testing.T) {
	srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string { return "" })
	c := challengeOf(fakeBedrockProvider(srv), "x", dc.SeverityBlocker)
	c.model, c.tier = bedrock.DefaultModel, llm.ServiceTierFlex
	root := scanRepo(t, map[string]string{"a.go": strings.Repeat("// pad\n", 400) + "func A() {}\n"})
	c.codebase = prFindingCodebase{files: newPRHeadFiles(root, strings.TrimSpace(gitIn(t, root, "rev-parse", "HEAD")), keepText), impact: prImpactView{
		report: PRDevMapImpact{Status: PRDevMapImpactUsed},
		blast:  &mapclient.Blast{Seeds: []mapclient.BlastSeed{{FilePath: "a.go", QualifiedName: "a.go::A", StartLine: 1, EndLine: 401}}},
	}}
	c.targets[0].comment.Path, c.targets[0].comment.Line = "a.go", 300
	c.diff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -300,1 +300,1 @@\n-// old\n+// pad\n"
	if code := c.readCode(t.Context(), []int{0}); !strings.Contains(code[0].text, "Source of") {
		t.Fatalf("there is no code to drop: %+v", code)
	}
	prompt, _ := c.prompt([]int{0}, nil, func(string, string) {})
	price := &budget.Provider{Inner: c.provider}
	least, err := price.Estimate(llm.Request{Model: c.model, System: prFindingCheckSystem, ServiceTier: c.tier, MaxTokens: outputFloor(maxPRFindingCheckTokens),
		ResponseFormat: &llm.ResponseFormat{Type: "json_schema", JSONSchema: &llm.JSONSchemaSpec{Name: "pr_finding_check", Strict: true, Schema: prFindingCheckSchema}},
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: prompt}}}}})
	if err != nil {
		t.Fatal(err)
	}
	c.ceiling = least + least/20
	ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "l.json"), c.ceiling)
	if err != nil {
		t.Fatal(err)
	}
	c.ledger, c.metered = ledger, &budget.Provider{Inner: c.provider, Authorizer: ledger, TaskID: "t"}
	c.egress = c.metered
	v, _, _ := c.run(t.Context())
	if v.Status == PRFindingCheckSkipped || len(*calls) != 1 {
		t.Fatalf("%+v after %d call(s)", v, len(*calls))
	}
	if got := (*calls)[0].Messages[0].Content[0].Text; strings.Contains(got, "Source of") {
		t.Fatalf("the code was sent all the same:\n%s", got)
	}
}
