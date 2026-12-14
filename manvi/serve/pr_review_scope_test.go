package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func reviewResult(t *testing.T, params PRReviewParams) PRReviewResult {
	t.Helper()
	mod, _ := reviewModuleWith(t, nil)
	params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, LedgerPath: filepath.Join(t.TempDir(), "ledger.json")}
	resp := reviewRaw(t, mod, params)
	if !resp.OK {
		t.Fatalf("review failed: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

// A later commit with no file change (a rebase onto the same tree) leaves the
// incremental delta empty. Reviewing that delta would sign a clean review of
// an empty diff; the whole pull request is reviewed instead.
func TestPRReviewWithAnEmptyDeltaReviewsTheWholePullRequest(t *testing.T) {
	root, base, head := budgetRepo(t, 1, 1<<10)
	gitIn(t, root, "commit", "-q", "--allow-empty", "-m", "no change")
	later := gitIn(t, root, "rev-parse", "HEAD")

	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: later, LastReviewedSHA: head})
	if res.IncrementalFromSHA != "" {
		t.Errorf("incremental_from_sha = %q, want a full review", res.IncrementalFromSHA)
	}
	if !slices.Contains(res.FilesReviewed, "f00.go") || len(res.FilesSkipped) != 0 {
		t.Fatalf("reviewed %v, skipped %v; want the pull request's file reviewed", res.FilesReviewed, res.FilesSkipped)
	}
}

// git quotes a path holding a newline in line-separated output and in diff
// headers, so the review cannot use it. It is named as omitted, and the
// verdict asks for a person, rather than the change going missing.
func TestPRReviewNamesAChangedPathItCannotUse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name cannot hold a newline on Windows")
	}
	root, base, _ := budgetRepo(t, 1, 1<<10)
	odd := "odd\nname.go"
	if err := os.WriteFile(filepath.Join(root, odd), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "--", odd)
	gitIn(t, root, "commit", "-qm", "odd name")
	head := gitIn(t, root, "rev-parse", "HEAD")

	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if !slices.Contains(res.FilesOmitted, PRFileOmission{Path: odd, Reason: PROmitUnsafePath}) {
		t.Fatalf("files_omitted = %+v, want %q named as an unsafe path", res.FilesOmitted, odd)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v, want a person asked to look", res.Verdict)
	}
}

// An incremental review reads only what changed since the last review. It
// cannot see what that review found in the files it leaves out, so it does not
// sign no_concerns_found for the pull request, and its attestation signs the
// scope it actually had.
func TestPRReviewIncrementalScopeIsSignedAndNotCalledClean(t *testing.T) {
	root, base, head1, head2 := makeTestGitRepo(t)
	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2, LastReviewedSHA: head1})
	if !slices.Equal(res.FilesSkipped, []string{"a.go"}) {
		t.Fatalf("files_skipped = %v, want [a.go]", res.FilesSkipped)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v, want a person asked to combine it with the earlier review", res.Verdict)
	}
	a := res.Attestation
	if a == nil || a.IncrementalFromSHA != head1 || !slices.Equal(a.FilesSkipped, []string{"a.go"}) {
		t.Fatalf("attestation scope = %+v, want incremental from %s skipping [a.go]", a, head1)
	}
}

// File names are used exactly as git lists them: a trailing space is part of
// the name, and trimming it named a file git has no diff for.
func TestPRReviewKeepsAFileNameWithATrailingSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name cannot end in a space on Windows")
	}
	root, base, _ := budgetRepo(t, 1, 1<<10)
	spaced := "report.go "
	if err := os.WriteFile(filepath.Join(root, spaced), []byte("package main\n\nvar trailingSpaceMarker = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "--", spaced)
	gitIn(t, root, "commit", "-qm", "spaced name")
	head := gitIn(t, root, "rev-parse", "HEAD")

	mod, calls := reviewModuleWith(t, nil)
	params := PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head}
	params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, LedgerPath: filepath.Join(t.TempDir(), "ledger.json")}
	resp := reviewRaw(t, mod, params)
	if !resp.OK {
		t.Fatalf("review failed: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.FilesReviewed, spaced) {
		t.Fatalf("files_reviewed = %q, want %q", res.FilesReviewed, spaced)
	}
	if !strings.Contains(promptOf(t, calls), "+var trailingSpaceMarker = 1") {
		t.Fatal("the spaced file's diff did not reach the reviewers")
	}
}

// --attr-source needs git 2.41. The version check that explains a failed diff
// reads git's own output, including vendor suffixes, and refuses what it
// cannot read rather than guessing.
func TestGitVersionAtLeast(t *testing.T) {
	for out, want := range map[string]bool{
		"git version 2.56.1\n":               true,
		"git version 2.41.0":                 true,
		"git version 2.40.1 (Apple Git-143)": false,
		"git version 2.39.5.windows.1":       false,
		"git version 3.0.0":                  true,
		"git version 1.99":                   false,
		"something else entirely":            false,
		"git version unknown":                false,
	} {
		if got, _ := gitVersionAtLeast(out, 2, 41); got != want {
			t.Errorf("%q: got %v, want %v", out, got, want)
		}
	}
}

// A blast answer is used only for the change it was asked about. One measured
// from another start (here the delta from head1, returned to a question about
// the whole pull request from base) describes another diff and is skipped; an
// abbreviation of the asked-for start, which is how devmap names it, is the
// same start.
func TestPRBlastFromAnotherStartIsNotUsed(t *testing.T) {
	root, base, head1, head2 := makeTestGitRepo(t)
	run := func(since string) PRDevMapImpact {
		dm := &fakeBlastDevmap{data: blastFixture{root: root, since: since, head: head2, complete: true, seeds: []blastSym{{"b.go", "B", 0}}}.json(t)}
		mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(string) DevmapClient { return dm }}}
		return mod.devmapImpactRunner(root, head2)(t.Context(), base).report
	}
	if r := run(head1); r.Status != PRDevMapImpactSkipped {
		t.Fatalf("a blast from head1 answering a question from base: status %s, want skipped", r.Status)
	}
	if r := run(base[:9]); r.Status != PRDevMapImpactUsed {
		t.Fatalf("a blast naming the asked-for start abbreviated: status %s (%s), want used", r.Status, r.Reason)
	}
	for got, want := range map[string]bool{base: true, base[:7]: true, base[:6]: false, "": false, strings.ToUpper(base[:9]): false} {
		if prSameRevision(got, base) != want {
			t.Errorf("prSameRevision(%q, base) = %v, want %v", got, !want, want)
		}
	}
}

// Duplicates are judged once each quote is resolved. Two reviewers reporting
// the same finding on the same quoted line make one finding, at the stronger
// severity whichever came first; a report whose quote resolves nowhere is kept
// apart and cannot hide one that anchors.
func TestPRReviewDeduplicatesResolvedFindingsKeepingTheStrongest(t *testing.T) {
	root, base, _, head2 := makeTestGitRepo(t)
	replies := []string{
		`{"summary":"r0","findings":[` +
			`{"severity":"nit","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"A changed"},` +
			`{"severity":"major","path":"b.go","line":3,"quote":"no such line","summary":"B changed"}]}`,
		`{"summary":"r1","findings":[` +
			`{"severity":"blocker","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"A changed"},` +
			`{"severity":"major","path":"b.go","line":3,"quote":"func B() int { return 20 }","summary":"B changed"}]}`,
	}
	srv, _ := startFakeBedrock(t, func(i int, _ recordedBedrockCall) string {
		if i < len(replies) {
			return replies[i]
		}
		return `{"summary":"ok","findings":[]}`
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{NewBedrock: func() llm.Provider { return fakeBedrockProvider(srv) }}, noGateRigor: true}
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2})

	var aFindings []dc.ReviewFinding
	for _, f := range res.ReviewRecord.Findings {
		if f.Summary == "A changed" {
			aFindings = append(aFindings, f)
		}
	}
	if len(aFindings) != 1 || aFindings[0].Severity != dc.SeverityBlocker {
		t.Fatalf("A findings = %+v, want one, at blocker", aFindings)
	}
	anchoredB := slices.ContainsFunc(res.Comments, func(c PRInlineComment) bool { return c.Path == "b.go" && c.Line == 3 })
	if !anchoredB {
		t.Fatalf("the anchored B report was hidden by the unanchored one: inline comments %+v", res.Comments)
	}
}

// A call is fitted to what the ledger will actually admit, and the ledger
// counts reservations still in flight (another review on the same ledger, say).
// Fitting against settled spend alone let a call pass here at its full
// allowance and then be refused, when a smaller one would have run.
func TestFitOneCallAllowanceCountsReservationsInFlight(t *testing.T) {
	srv, _ := startFakeBedrock(t, func(int, recordedBedrockCall) string { return `{"summary":"ok","findings":[]}` })
	const model = "us.anthropic.claude-opus-5-5"
	req := llm.Request{
		Model:     model,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "fix this"}}}},
		MaxTokens: prReviewOutputTokens(model, 0),
	}
	probe := &budget.Provider{Inner: fakeBedrockProvider(srv)}
	full, err := probe.Estimate(req)
	if err != nil {
		t.Fatal(err)
	}
	ceiling := full + full/10
	ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.json"), ceiling)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Reserve(t.Context(), budget.ReserveRequest{Provider: "bedrock", Model: model, AmountNanoUSD: full / 2}); err != nil {
		t.Fatal(err)
	}
	provider := &budget.Provider{Inner: fakeBedrockProvider(srv), Ledger: ledger}
	fitted := req
	fits, err := fitOneCallAllowance(t.Context(), ledger, provider, ceiling, &fitted)
	if err != nil {
		t.Fatal(err)
	}
	if fits && fitted.MaxTokens >= req.MaxTokens {
		t.Fatalf("with half the ceiling reserved in flight, the call kept its full %d-token allowance", fitted.MaxTokens)
	}
	if fits {
		if n, err := provider.Estimate(fitted); err != nil || n > ceiling-full/2 {
			t.Fatalf("fitted call reserves %d, more than the %d the ledger has left (%v)", n, ceiling-full/2, err)
		}
	}
}
