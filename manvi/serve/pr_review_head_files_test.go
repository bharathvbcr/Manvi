package serve

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
)

// A range of a file can hold the middle of a key whose first line, the part
// redaction recognises, it does not hold: the whole file is redacted first.
func TestPRHeadFilesRedactTheWholeFile(t *testing.T) {
	key := "-----BEGIN RSA " + "PRIVATE KEY-----\n" + strings.Repeat("MIIEowIBAAKCAQEAx\n", 8) + "-----END RSA " + "PRIVATE KEY-----\n"
	root := scanRepo(t, map[string]string{"k.go": "package main\n\nconst k = `" + key + "`\n", "a.go": "package main\n"})
	scrubber, err := (&PRReviewModule{Deps: PRReviewDeps{AllowBuiltinRedaction: true}}).resolvePRReviewScrubber(root, PRReviewEndpointLoopback)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	files := newPRHeadFiles(root, strings.TrimSpace(gitIn(t, root, "rev-parse", "HEAD")), func(ctx context.Context, s string) (string, error) {
		reads++
		return scrubReviewToolOutput(ctx, s, scrubber, nil)
	})
	lines, err := files.lines(t.Context(), "k.go")
	if text := strings.Join(lines, "\n"); strings.Contains(text, "MIIEow") {
		t.Fatalf("key text is shown (err %v): %q", err, text)
	}
	// One reader out of time is not the file's answer for the next.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := files.lines(gone, "a.go"); err == nil {
		t.Fatal("read with a cancelled context")
	}
	for range 2 {
		if lines, err := files.lines(t.Context(), "a.go"); err != nil || len(lines) != 1 {
			t.Fatalf("a.go = %q, %v", lines, err)
		}
	}
	if reads != 2 {
		t.Errorf("redacted %d times, want once for each file", reads)
	}
}

func TestPRBareNameAndCallLines(t *testing.T) {
	for in, want := range map[string]string{"a/b.go::T.m": "m", "pkg.F": "F", "T::m()": "m", "a.go::init@412": "init", "@scope": "@scope", "f": "f"} {
		if got := prBareName(in); got != want {
			t.Errorf("prBareName(%q) = %q, want %q", in, got, want)
		}
	}
	body := []string{"func Use() {", "\t// Old() was here", "\tx := Older()", "\tOld(1)", "\tf := Old", "}"}
	if got := prCallLines(body, 10, "Use", []string{"Old"}); len(got) != 1 || got[0] != 13 {
		t.Errorf("call lines %v, want 13 alone", got)
	}
	if got := prCallLines(body[4:], 14, "Use", []string{"Old"}); len(got) != 1 || got[0] != 14 {
		t.Errorf("with no call, uses %v, want 14", got)
	}
}

// The summary is what reaches the pull request: it says what did not run, in
// words of its own, and nothing when all did.
func TestPRSeenSectionNamesGapsWithoutHostPaths(t *testing.T) {
	scope := prDiffScope{Impact: prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactFailed, Reason: "open /home/ci/devmap.sqlite"}}}
	gate := prgate.Report{Degraded: []prgate.DegradedItem{{Code: "impact_incomplete", Message: "/home/ci/x"}, {Code: "impact_incomplete"}}}
	ver := PRReviewVerification{Checks: []PRVerificationCheck{{Name: "dcgrep", Kind: "tool", Status: PRCheckNotRun, Reason: "/opt/x is not executable"}}}
	got := prSeenSection(PRReviewParams{}, scope, gate, prCallerView{}, PRDevMapContext{Dependents: &PRDevMapContextPart{Status: PRDevMapImpactFailed}}, ver)
	if strings.Contains(got, "/home") || strings.Contains(got, "/opt") || strings.Count(got, "impact_incomplete") != 1 ||
		!strings.Contains(got, "DevMap could not answer") || !strings.Contains(got, "dcgrep: not available") ||
		strings.Contains(got, "symbol lookup") || strings.Contains(got, "code that depends on the change") {
		t.Errorf("section: %s", got)
	}
	scope.Impact.report.Status = PRDevMapImpactUsed
	if got := prSeenSection(PRReviewParams{}, scope, prgate.Report{}, prCallerView{}, PRDevMapContext{}, PRReviewVerification{}); got != "" {
		t.Errorf("nothing is missing, yet: %s", got)
	}
	failed := PRDevMapContext{Dependents: &PRDevMapContextPart{Status: PRDevMapImpactFailed, Reason: "/home/ci"}, Dead: &PRDevMapContextPart{Status: PRDevMapImpactSkipped}}
	if got := prSeenSection(PRReviewParams{}, scope, prgate.Report{}, prCallerView{gap: prCallersRenamedFile}, failed, PRReviewVerification{}); !strings.Contains(got, "code that depends on the change: DevMap could not answer") ||
		!strings.Contains(got, "also renames") || strings.Contains(got, "unused") || strings.Contains(got, "/home") {
		t.Errorf("section: %s", got)
	}
}
