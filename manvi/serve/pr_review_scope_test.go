package serve

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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

// File names are used exactly as git lists them without trimming: a leading
// space is kept verbatim, while a trailing space is refused cross-platform as
// a Windows path-aliasing hazard (PROmitUnsafePath).
func TestPRReviewKeepsAFileNameWithATrailingSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name cannot end in a space on Windows")
	}
	root, base, _ := budgetRepo(t, 1, 1<<10)
	leading := " report.go"
	trailing := "report.go "
	if err := os.WriteFile(filepath.Join(root, leading), []byte("package main\n\nvar leadingSpaceMarker = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, trailing), []byte("package main\n\nvar trailingSpaceMarker = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "--", leading, trailing)
	gitIn(t, root, "commit", "-qm", "spaced names")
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
	if !slices.Contains(res.FilesReviewed, leading) {
		t.Fatalf("files_reviewed = %q, want %q", res.FilesReviewed, leading)
	}
	if !strings.Contains(promptOf(t, calls), "+var leadingSpaceMarker = 1") {
		t.Fatal("the leading-space file's diff did not reach the reviewers")
	}
	if slices.Contains(res.FilesReviewed, trailing) {
		t.Fatalf("files_reviewed = %q, must not include Windows-unsafe trailing-space path %q", res.FilesReviewed, trailing)
	}
	if !slices.Contains(res.FilesOmitted, PRFileOmission{Path: trailing, Reason: PROmitUnsafePath}) {
		t.Fatalf("files_omitted = %+v, want %+v", res.FilesOmitted, PRFileOmission{Path: trailing, Reason: PROmitUnsafePath})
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
		mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
		return mod.devmapImpactRunner(root, head2, false)(t.Context(), base).report
	}
	if r := run(head1); r.Status != PRDevMapImpactSkipped {
		t.Fatalf("a blast from head1 answering a question from base: status %s, want skipped", r.Status)
	}
	if r := run(base[:9]); r.Status != PRDevMapImpactUsed {
		t.Fatalf("a blast naming the asked-for start abbreviated: status %s (%s), want used", r.Status, r.Reason)
	}
	for got, want := range map[string]bool{base: true, base[:7]: true, base[:6]: false, "": false} {
		if prSameRevision(got, base) != want {
			t.Errorf("prSameRevision(%q, base) = %v, want %v", got, !want, want)
		}
	}
	// An uppercase abbreviation is not one git prints. A fixed SHA with letters
	// in its prefix, because the fixture's could be all digits.
	const lettered = "abcdef0123456789abcdef0123456789abcdef01"
	if prSameRevision(strings.ToUpper(lettered[:9]), lettered) {
		t.Error("an uppercase abbreviation matched")
	}
	if !prSameRevision(lettered[:9], lettered) {
		t.Error("the same abbreviation in lowercase did not match")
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
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
		AllowBuiltinRedaction: true,
	}, noGateRigor: true}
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

// A changed name that is not UTF-8 (git allows any bytes but NUL) is named in
// files_omitted Go-quoted rather than raw: raw, the JSON encoder refused it and
// the whole review came back as an internal error. The name is committed
// through the index, so no file system has to hold it.
func TestPRReviewNamesANonUTF8PathWithoutFailing(t *testing.T) {
	root, base, _ := budgetRepo(t, 1, 1<<10)
	if err := os.WriteFile(filepath.Join(root, "blob.txt"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	blob := gitIn(t, root, "hash-object", "-w", "blob.txt")
	if err := os.Remove(filepath.Join(root, "blob.txt")); err != nil {
		t.Fatal(err)
	}
	// No backslash: Git for Windows refuses one in an index path.
	bad := "bad\xffname.go"
	// The name goes to git on stdin, not as an argument: Windows converts
	// arguments to UTF-16 and would turn the 0xff byte into U+FFFD.
	// #nosec G204 -- the binary is the literal "git"; the arguments are this test's own.
	idx := exec.CommandContext(t.Context(), "git", "-C", root, "update-index", "-z", "--index-info")
	idx.Stdin = strings.NewReader("100644 " + blob + "\t" + bad + "\x00")
	if out, err := idx.CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v\n%s", err, out)
	}
	gitIn(t, root, "commit", "-qm", "non-UTF-8 name")
	head := gitIn(t, root, "rev-parse", "HEAD")

	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	want := PRFileOmission{Path: strconv.QuoteToASCII(bad), Reason: PROmitUnsafePath}
	if !slices.Contains(res.FilesOmitted, want) {
		t.Fatalf("files_omitted = %+v, want %+v", res.FilesOmitted, want)
	}
	if back, err := strconv.Unquote(want.Path); err != nil || back != bad {
		t.Fatalf("the quoted name does not give the bytes back: %q, %v", back, err)
	}
	if checkPRReviewRepoPath("ok\xff.go") == nil {
		t.Fatal("a non-UTF-8 name passed the path check")
	}
}

// The after-run checkout check runs git status, which runs the repository's
// clean filters. A filter that hangs must not hold the check past its own
// deadline: git and everything it started are killed together, and a check
// that could not finish answers "not clean".
func TestPRCheckoutCheckIsBoundedByItsDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filter is a shell command")
	}
	root, _, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	gitIn(t, root, "config", "filter.slow.clean", "sleep 30; cat")
	if err := os.WriteFile(filepath.Join(root, ".git", "info", "attributes"), []byte("*.go filter=slow\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Same size, different bytes: git cannot tell the edit from the stat
	// data and has to run the file through the filter to hash it.
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package main\n\n// A returns two.\nfunc A() int { return 3 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	clean := prCheckoutIsClean(ctx, root, head)
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the check took %v with a one-second deadline", took)
	}
	if clean {
		t.Fatal("a check that could not finish reported the checkout clean")
	}
}

// An incremental review that skips no file still reads only the new hunks of
// the files it re-reads: a.go's first change, reviewed earlier, is not in this
// run's diff. It cannot sign the PR clean on its own.
func TestPRReviewIncrementalWithNoSkippedFileIsNotCalledClean(t *testing.T) {
	root, base, _, head2 := makeTestGitRepo(t)
	a := "package main\n\nfunc A() int { return 10 }\n\n// A2 was added after the last review.\nfunc A2() int { return 11 }\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(a), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.go"), []byte("package main\n\nfunc B() int { return 21 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "commit", "-qam", "touch both again")
	head3 := gitIn(t, root, "rev-parse", "HEAD")

	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head3, LastReviewedSHA: head2})
	if len(res.FilesSkipped) != 0 || res.Attestation == nil || res.Attestation.IncrementalFromSHA != head2 {
		t.Fatalf("scope = skipped %v, attestation %+v; want incremental from %s skipping nothing", res.FilesSkipped, res.Attestation, head2)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns || !slices.ContainsFunc(res.Verdict.DecidedBy, func(s string) bool { return strings.Contains(s, "incremental review") }) {
		t.Fatalf("verdict = %+v, want needs_review naming the incremental scope", res.Verdict)
	}
}

// A last review at the PR base is no delta: the whole PR is the diff, so the
// run is a full review and is not labelled incremental.
func TestPRReviewFromTheBaseIsAFullReview(t *testing.T) {
	root, base, _, head2 := makeTestGitRepo(t)
	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2, LastReviewedSHA: base})
	if res.Attestation == nil || res.Attestation.IncrementalFromSHA != "" || len(res.FilesSkipped) != 0 {
		t.Fatalf("attestation %+v, skipped %v; want a full review", res.Attestation, res.FilesSkipped)
	}
	if res.Verdict != nil && slices.ContainsFunc(res.Verdict.DecidedBy, func(s string) bool { return strings.Contains(s, "incremental review") }) {
		t.Fatalf("verdict %+v names an incremental scope", res.Verdict)
	}
}

// A clean filter that leaves a background child holding git's stderr makes
// Wait return exec.ErrWaitDelay although git exited 0. The output is complete
// and is returned; before, it was dropped as a failure.
func TestRunGitKeepsOutputWhenAFilterChildHoldsStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filter is a shell command")
	}
	root, _, _ := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	gitIn(t, root, "config", "filter.lingers.clean", "(sleep 20 >&2 &); cat")
	if err := os.WriteFile(filepath.Join(root, ".git", "info", "attributes"), []byte("*.go filter=lingers\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Same size, so git has to run the filter to see the edit.
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package main\n\n// A returns two.\nfunc A() int { return 3 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, _, err := runGit(t.Context(), root, 1<<20, "diff", "HEAD", "--", "a.go")
	if err != nil {
		t.Fatalf("runGit: %v", err)
	}
	if !strings.Contains(string(out), "+func A() int { return 3 }") {
		t.Fatalf("diff = %q, want the edit", out)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("runGit took %v: it waited for the filter's child", took)
	}
}

// A changed file named ":!a.go" is a file. As a pathspec it excluded a.go and
// matched nothing, so both files fell out of the diff the reviewers read.
func TestPRReviewDiffTakesFileNamesLiterally(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name cannot hold a colon on Windows")
	}
	root, base, _ := budgetRepo(t, 1, 1<<10)
	for name, body := range map[string]string{":!a.go": "package main\n\nvar magicMarker = 1\n", "a.go": "package main\n\nvar plainMarker = 2\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-qm", "magic name")
	head := gitIn(t, root, "rev-parse", "HEAD")
	out, err := prReviewDiff(t.Context(), root, base, base, head, []string{":!a.go", "a.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"+var magicMarker = 1", "+var plainMarker = 2"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("diff lacks %q:\n%s", want, out)
		}
	}
}
