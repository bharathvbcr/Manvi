package serve

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestPRCategoryAliasesMeanOneOfTheListedCategories(t *testing.T) {
	// The names the prompt asks reviewers to use.
	_, list, ok := strings.Cut(prQuoteRequirement, "defect category (such as ")
	if !ok {
		t.Fatal("the prompt no longer lists categories where this test reads them")
	}
	list, _, _ = strings.Cut(list, ")")
	var listed []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(list, -1) {
		listed = append(listed, m[1])
		if got := prCanonicalCategory(m[1]); got != m[1] {
			t.Errorf("%q, which the prompt lists, became %q", m[1], got)
		}
	}
	for alias, canonical := range prCategoryAliases {
		if !slices.Contains(listed, canonical) {
			t.Errorf("alias %q means %q, which the prompt does not list (%v)", alias, canonical, listed)
		}
		if slices.Contains(listed, alias) {
			t.Errorf("%q is a listed category, not an alias", alias)
		}
	}
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"error-handling", "Error handling", true},
		{"error_handling", "exception-handling", true},
		{"race-condition", "concurrency", true},
		{"thread safety", "race", true},
		{"resource leak", "resource_leak", true}, // unlisted, but spelled two ways
		{"security", "correctness", false},
		{"performance", "maintainability", false},
		{"deadlock", "concurrency", false},
		{"injection", "security", false},
		{"bug", "correctness", false},
		{"", "", false},
		{"", "security", false},
		{"-", "_", false},
	} {
		if got := prSameCategory(c.a, c.b); got != c.same {
			t.Errorf("prSameCategory(%q, %q) = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}

// Two reviewers naming one category two ways on the line they both quote make
// one finding. Anything less than that stays two.
func TestPRReviewMergesCategoryAliasesOnTheSameQuotedLine(t *testing.T) {
	repoDir, baseSHA, _, _ := makeTestGitRepo(t)
	body := "package main\n\nfunc A() int {\n\tx := 10\n\ty := x + 1\n\treturn y\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repoDir, "add", "a.go")
	gitIn(t, repoDir, "commit", "-q", "-m", "multiline a.go")
	head := gitIn(t, repoDir, "rev-parse", "HEAD")

	const (
		x4 = `"path":"a.go","line":4,"quote":"\tx := 10"`
		// The reviewer miscounts; the quote is still line 4.
		x4Miscounted = `"path":"a.go","line":6,"quote":"\tx := 10"`
		y5           = `"path":"a.go","line":5,"quote":"\ty := x + 1"`
		nowhere      = `"path":"a.go","line":4,"quote":"no such line"`
	)
	finding := func(severity, category, where, summary string) string {
		return `{"id":"i","severity":"` + severity + `","category":"` + category + `","confidence":"medium",` + where + `,"summary":"` + summary + `"}`
	}
	review := func(t *testing.T, security, correctness []string) PRReviewResult {
		t.Helper()
		srv, _ := startFakeBedrock(t, func(_ int, call recordedBedrockCall) string {
			findings := correctness
			if fakeReviewerSlot(call, 0) == 0 {
				findings = security
			}
			return `{"summary":"s","findings":[` + strings.Join(findings, ",") + `]}`
		})
		mod := &PRReviewModule{Deps: PRReviewDeps{NewBedrock: func() llm.Provider { return fakeBedrockProvider(srv) }, AllowBuiltinRedaction: true}, noGateRigor: true}
		return runReview(t, mod, PRReviewParams{CheckoutPath: repoDir, BaseSHA: baseSHA, HeadSHA: head})
	}

	t.Run("merged at the stronger severity", func(t *testing.T) {
		res := review(t, []string{finding("nit", "race-condition", x4, "unlocked write")}, []string{finding("blocker", "Concurrency", x4Miscounted, "x is written without the lock")})
		if len(res.ReviewRecord.Findings) != 1 || len(res.Comments) != 1 {
			t.Fatalf("findings %+v, comments %+v; want one of each", res.ReviewRecord.Findings, res.Comments)
		}
		f, c := res.ReviewRecord.Findings[0], res.Comments[0]
		if f.Severity != dc.SeverityBlocker || f.Summary != "x is written without the lock" || f.Location != "a.go:4" {
			t.Errorf("finding = %+v, want the blocker's text at a.go:4", f)
		}
		if c.Severity != string(dc.SeverityBlocker) || c.Line != 4 {
			t.Errorf("comment = %+v, want the blocker on line 4", c)
		}
		for _, persona := range []string{"security-auditor", "correctness-reviewer"} {
			if !strings.Contains(f.Persona, persona) || !strings.Contains(c.Persona, persona) {
				t.Errorf("personas %q / %q, want %s named in both", f.Persona, c.Persona, persona)
			}
		}
	})

	for _, tc := range []struct {
		name                  string
		security, correctness []string
	}{
		{"different categories on one line", []string{finding("major", "security", x4, "one")}, []string{finding("major", "correctness", x4, "two")}},
		{"an alias on a neighbouring line", []string{finding("major", "race-condition", x4, "one")}, []string{finding("major", "concurrency", y5, "two")}},
		{"an alias from the same reviewer", []string{finding("major", "race-condition", x4, "one"), finding("major", "concurrency", x4, "two")}, nil},
		{"an alias whose quote resolves nowhere", []string{finding("major", "race-condition", nowhere, "one")}, []string{finding("major", "concurrency", x4, "two")}},
		{"two aliases whose quotes resolve nowhere", []string{finding("major", "race-condition", nowhere, "one")}, []string{finding("major", "concurrency", nowhere, "two")}},
		{"no category on either", []string{finding("major", "", x4, "one")}, []string{finding("major", "", x4, "two")}},
	} {
		t.Run(tc.name+" stays two", func(t *testing.T) {
			if res := review(t, tc.security, tc.correctness); len(res.ReviewRecord.Findings) != 2 {
				t.Errorf("findings = %+v, want both kept", res.ReviewRecord.Findings)
			}
		})
	}

	// An equal category three lines away is matched first, as before, even
	// when an alias sits on the line itself.
	t.Run("an equal category wins over an alias", func(t *testing.T) {
		res := review(t, []string{finding("major", "race", x4, "alias"), finding("major", "concurrency", y5, "equal")}, []string{finding("nit", "concurrency", x4, "third")})
		if n := len(res.ReviewRecord.Findings); n != 2 {
			t.Fatalf("%d findings, want 2: %+v", n, res.ReviewRecord.Findings)
		}
		for _, f := range res.ReviewRecord.Findings {
			if merged := strings.Contains(f.Persona, "correctness-reviewer"); merged != (f.Category == "concurrency") {
				t.Errorf("finding %+v: the third report should have joined the equal category", f)
			}
		}
	})
}
