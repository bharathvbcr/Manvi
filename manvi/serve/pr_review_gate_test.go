package serve

import (
	"context"
	"errors"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// forkedRepo has a pull request branched from base, after which the base
// branch gained a commit of its own. base_sha is that later base tip, as a
// pull request event reports it once the base branch has moved.
func forkedRepo(t *testing.T) (root, baseTip, forkPoint, head string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return gitIn(t, dir, args...)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet", "--initial-branch=main")
	write("a.go", "package main\n\nfunc A() int { return 1 }\n")
	write("b.go", "package main\n\nfunc B() int { return 2 }\n")
	git("add", ".")
	git("commit", "-m", "fork point")
	forkPoint = git("rev-parse", "HEAD")
	git("checkout", "--quiet", "-b", "feature")
	write("a.go", "package main\n\nfunc A() int { return prChange() }\n")
	git("commit", "-qam", "pr change")
	head = git("rev-parse", "HEAD")
	git("checkout", "--quiet", "main")
	write("b.go", "package main\n\nfunc B() int { return baseOnlyChange() }\n")
	git("commit", "-qam", "base moves on")
	baseTip = git("rev-parse", "HEAD")
	git("checkout", "--quiet", "feature")
	return dir, baseTip, forkPoint, head
}

// A pull request's change is merge-base..head. Diffing from the base tip
// showed the base branch's own later commit, reversed, as a change the pull
// request made.
func TestPRReviewDiffStartsAtTheMergeBase(t *testing.T) {
	root, baseTip, forkPoint, head := forkedRepo(t)
	mod, calls := reviewModuleWith(t, nil)
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: baseTip, HeadSHA: head})
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "prChange()") {
		t.Fatalf("the pull request's change is missing:\n%s", prompt)
	}
	if strings.Contains(prompt, "baseOnlyChange") {
		t.Fatalf("the base branch's own commit was shown as the pull request's:\n%s", prompt)
	}
	if !slices.Equal(res.FilesReviewed, []string{"a.go"}) {
		t.Fatalf("files_reviewed = %v, want [a.go]", res.FilesReviewed)
	}
	if res.PRGate == nil || res.PRGate.MergeBaseSHA != forkPoint {
		t.Fatalf("gate merge base = %+v, want %s", res.PRGate, forkPoint)
	}
}

// The review carries DevCouncil's gate report. With no dcverify configured
// the gate cannot verify the change, and the verdict says so rather than
// reading the silence as clean.
func TestPRReviewCarriesDevCouncilGateAndAMissingVerifierIsNotClean(t *testing.T) {
	root, base, _, head := makeTestGitRepo(t)
	mod, calls := reviewModuleWith(t, nil)
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if res.PRGate == nil || res.PRGate.Schema != prgate.SchemaVersion {
		t.Fatalf("pr_gate = %+v", res.PRGate)
	}
	if res.PRGate.Outcome != prgate.OutcomeError || res.PRGate.ErrorCode != verify.RangeErrDCVerifyMissing {
		t.Fatalf("gate outcome=%s error=%s, want error %s", res.PRGate.Outcome, res.PRGate.ErrorCode, verify.RangeErrDCVerifyMissing)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict cleared an unverified change: %+v", res.Verdict)
	}
	if !strings.Contains(promptOf(t, calls), "DevCouncil PR gate") {
		t.Fatal("the gate's findings never reached the reviewers")
	}
}

// dcverify reads the working tree, so a checkout that is not the reviewed
// head cannot be verified, and the gate says so.
func TestPRReviewGateRefusesACheckoutAtAnotherCommit(t *testing.T) {
	// makeTestGitRepo leaves the checkout at head2; head1 is reviewed.
	root, base, head1, _ := makeTestGitRepo(t)
	mod, _ := reviewModuleWith(t, nil)
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head1})
	if res.PRGate == nil || res.PRGate.ErrorCode != "checkout_head_mismatch" {
		t.Fatalf("checkout is not at the reviewed head, yet gate = %s/%s", res.PRGate.Outcome, res.PRGate.ErrorCode)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v", res.Verdict)
	}
}

// The checkout at the reviewed head is not enough: dcverify reads the working
// tree, so a tracked file edited on top of the head would be verified in place
// of the commit. Edited before the gate, DevCouncil's range check refuses it.
// Edited while the gate runs, the check after verification refuses it: here
// the reviewed head holds a stub, the checkout is edited to clean code
// mid-run, and the gate must not pass the commit on the edited bytes.
func TestPRReviewGateRefusesACheckoutEditedOnTopOfTheHead(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	clean := "package main\n\n// A returns two.\nfunc A() int { return 2 }\n"
	stub := "package main\n\n// A is not written yet.\nfunc A() int {\n\tpanic(\"not implemented\")\n}\n"
	review := func(t *testing.T, root, base, head string, mod *PRReviewModule) *prgate.Report {
		t.Helper()
		mod.noGateRigor = false
		res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
		if res.PRGate == nil {
			t.Fatal("no gate report")
		}
		return res.PRGate
	}
	blast := func(t *testing.T, root, base, head string) func(context.Context, string) DevmapClient {
		dm := &fakeBlastDevmap{data: blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "A", 0}}}.json(t)}
		return func(context.Context, string) DevmapClient { return dm }
	}
	t.Run("before", func(t *testing.T) {
		root, base, head := linearRepo(t, clean)
		if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(stub), 0o600); err != nil {
			t.Fatal(err)
		}
		mod, _ := reviewModuleWith(t, blast(t, root, base, head))
		if g := review(t, root, base, head, mod); g.Outcome != prgate.OutcomeError || g.ErrorCode != "dirty_worktree" {
			t.Fatalf("an edited checkout: gate = %s/%s, want error/dirty_worktree", g.Outcome, g.ErrorCode)
		}
	})
	t.Run("during", func(t *testing.T) {
		root, base, head := linearRepo(t, stub)
		mod, _ := reviewModuleWith(t, blast(t, root, base, head))
		// gateRigorSeen runs after the head check and before verification.
		mod.gateRigorSeen = func(string, time.Duration) {
			if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(clean), 0o600); err != nil {
				t.Error(err)
			}
		}
		if g := review(t, root, base, head, mod); g.ErrorCode != "checkout_head_mismatch" {
			t.Fatalf("a checkout edited during the gate: gate = %s/%s, want checkout_head_mismatch", g.Outcome, g.ErrorCode)
		}
	})
}

// A .gitattributes the pull request adds is a sensitive path to DevCouncil,
// and the review's verdict carries that.
func TestPRReviewGateFlagsAttributesThePullRequestAdds(t *testing.T) {
	root, base, head := prAttrRepo(t, "a.go -diff\n")
	mod, _ := reviewModuleWith(t, nil)
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if res.PRGate == nil || !slices.Contains(res.PRGate.SensitivePaths, ".gitattributes") {
		t.Fatalf("gate sensitive paths = %+v", res.PRGate)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v", res.Verdict)
	}
}

func TestPRVerdictDeterministicFactsSetAFloor(t *testing.T) {
	clean := prgate.Report{Outcome: prgate.OutcomeSuccess}
	if v := prVerdict(clean, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil); v.Recommendation != PRVerdictNoConcerns || len(v.DecidedBy) != 0 {
		t.Fatalf("clean = %+v", v)
	}
	failed := prgate.Report{Outcome: prgate.OutcomeFailure}
	failed.Summary.BlockingFindings = 1
	if v := prVerdict(failed, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil); v.Recommendation != PRVerdictChangesRequired {
		t.Fatalf("a failed gate was lifted by clean reviewers: %+v", v)
	}
	cases := map[string]PRReviewVerdict{
		"gate error":        prVerdict(prgate.Report{Outcome: prgate.OutcomeError}, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil),
		"reviewer failed":   prVerdict(clean, 1, 2, nil, 0, nil, 0, "", 0, nil, nil, nil),
		"files not shown":   prVerdict(clean, 2, 2, nil, 3, nil, 0, "", 0, nil, nil, nil),
		"sensitive path":    prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess, SensitivePaths: []string{".gitattributes"}}, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil),
		"major finding":     prVerdict(clean, 2, 2, []dc.ReviewFinding{{Severity: dc.SeverityMajor}}, 0, nil, 0, "", 0, nil, nil, nil),
		"degraded checking": prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess, Degraded: []prgate.DegradedItem{{Code: "x"}}}, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil),
		"lockfile changed":  prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess, DependencyPaths: []string{"go.sum"}}, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil),
		// A reviewer that filled the cap may have held findings back.
		"reviewer at cap": prVerdict(clean, 2, 2, nil, 0, nil, 1, "", 0, nil, nil, nil),
		// The gate passed, but its advisory findings are still findings.
		"advisory findings": prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess, Summary: prgate.SummaryCounts{AdvisoryFindings: 2}}, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil),
	}
	for name, v := range cases {
		if v.Recommendation != PRVerdictNeedsReview || len(v.DecidedBy) == 0 {
			t.Errorf("%s: %+v, want needs_review with a reason", name, v)
		}
	}
	if v := prVerdict(clean, 2, 2, []dc.ReviewFinding{{Severity: dc.SeverityBlocker}}, 0, nil, 0, "", 0, nil, nil, nil); v.Recommendation != PRVerdictChangesRequired {
		t.Fatalf("blocker = %+v", v)
	}
}

func TestReviewRecordVerdictFailClosed(t *testing.T) {
	cases := []struct {
		name     string
		verdict  PRReviewVerdict
		findings []dc.ReviewFinding
		want     dc.ReviewVerdict
	}{
		{
			name:    "no concerns and no findings passes",
			verdict: PRReviewVerdict{Recommendation: PRVerdictNoConcerns},
			want:    dc.VerdictPassed,
		},
		{
			name:    "no concerns with nit finding passes",
			verdict: PRReviewVerdict{Recommendation: PRVerdictNoConcerns},
			findings: []dc.ReviewFinding{
				{ID: "f-1", Severity: dc.SeverityNit, Resolution: dc.ResolutionOpen},
			},
			want: dc.VerdictPassed,
		},
		{
			name:    "no concerns with fixed or contested blocker passes",
			verdict: PRReviewVerdict{Recommendation: PRVerdictNoConcerns},
			findings: []dc.ReviewFinding{
				{ID: "f-1", Severity: dc.SeverityBlocker, Resolution: dc.ResolutionFixed},
				{ID: "f-2", Severity: dc.SeverityBlocker, Resolution: dc.ResolutionContested, Note: "false positive"},
			},
			want: dc.VerdictPassed,
		},
		{
			name:    "no concerns with open blocker fails closed",
			verdict: PRReviewVerdict{Recommendation: PRVerdictNoConcerns},
			findings: []dc.ReviewFinding{
				{ID: "f-1", Severity: dc.SeverityBlocker, Resolution: dc.ResolutionOpen},
			},
			want: dc.VerdictFailed,
		},
		{
			name:    "needs_review fails closed",
			verdict: PRReviewVerdict{Recommendation: PRVerdictNeedsReview},
			want:    dc.VerdictFailed,
		},
		{
			name:    "changes_required fails closed",
			verdict: PRReviewVerdict{Recommendation: PRVerdictChangesRequired},
			want:    dc.VerdictFailed,
		},
		{
			name:    "empty recommendation fails closed",
			verdict: PRReviewVerdict{},
			want:    dc.VerdictFailed,
		},
		{
			name:    "unknown recommendation fails closed",
			verdict: PRReviewVerdict{Recommendation: "approved"},
			want:    dc.VerdictFailed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewRecordVerdict(tc.verdict, tc.findings); got != tc.want {
				t.Fatalf("reviewRecordVerdict(%+v, %+v) = %q, want %q", tc.verdict, tc.findings, got, tc.want)
			}
		})
	}
}

// linearRepo commits a.go at base, then newA at head, and leaves the checkout
// clean at head, the state `devcouncil pr-gate` requires.
func linearRepo(t *testing.T, newA string) (root, base, head string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return gitIn(t, dir, args...)
	}
	git("init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package main\n\n// A returns one.\nfunc A() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "base")
	base = git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(newA), 0o600); err != nil {
		t.Fatal(err)
	}
	git("commit", "-qam", "head")
	return dir, base, git("rev-parse", "HEAD")
}

// The gate run for real: a built dcverify, a checkout clean at the reviewed
// head, and DevMap's blast measured at that head. The binary comes from
// testsupport, as the other verify tests get it, so a host without dcverify on
// PATH (a CI runner) runs the gate rather than skipping it.
func TestPRReviewGateRunsDCVerifyEndToEnd(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	cases := []struct {
		name, newA string
		want       []string // acceptable gate outcomes
		verdict    string
	}{
		{"clean", "package main\n\n// A returns two.\nfunc A() int { return 2 }\n", []string{prgate.OutcomeSuccess}, PRVerdictNoConcerns},
		{"stub", "package main\n\n// A is not written yet.\nfunc A() int {\n\tpanic(\"not implemented\")\n}\n", []string{prgate.OutcomeFailure}, PRVerdictChangesRequired},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, base, head := linearRepo(t, c.newA)
			if verify.RigorClient(root) == nil {
				t.Fatal("the gate found no dcverify although MANVI_VERIFY_BINARY names a built one")
			}
			dm := &fakeBlastDevmap{
				data: blastFixture{
					root: root, since: base, head: head, complete: true,
					seeds: []blastSym{{"a.go", "A", 0}},
				}.json(t),
				byKind: map[mapclient.QueryKind]string{
					devmapext.QueryClones:   `{"groups":{"hidden":0,"items":[]},"resolution":"Available"}`,
					devmapext.QuerySuspects: `{"complete":true,"suspects":[]}`,
				},
			}
			mod, _ := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
			mod.noGateRigor = false
			covPath := filepath.Join(t.TempDir(), "cover.out")
			if err := os.WriteFile(covPath, []byte("mode: set\na.go:1.1,5.1 1 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, CoveragePath: covPath})
			g := res.PRGate
			if g == nil {
				t.Fatal("no gate report")
			}
			t.Logf("gate outcome=%s error=%s gates=%v degraded=%+v findings=%+v verdict=%+v", g.Outcome, g.ErrorCode, g.GatesRun, g.Degraded, g.Findings, res.Verdict)
			if !slices.Contains(c.want, g.Outcome) {
				t.Fatalf("gate outcome = %s (error %q), want one of %v", g.Outcome, g.ErrorCode, c.want)
			}
			if len(g.GatesRun) == 0 {
				t.Fatal("the gate reports no rigor gate run")
			}
			if res.Verdict == nil || res.Verdict.Recommendation != c.verdict {
				t.Fatalf("verdict = %+v, want %s", res.Verdict, c.verdict)
			}
		})
	}
}

// The gate's dcverify runs under Manvi's deadline. DevCouncil's client, left
// with no Timeout, budgets one Lean step plus 60s, so a range with a Lean file
// would be killed mid-check; Manvi budgets every sequential step. A pinned
// host binary outside the checkout replaces what the resolver found; one
// inside the checkout does not.
func TestPRGateRunsDCVerifyUnderManvisDeadline(t *testing.T) {
	t.Setenv("DC_VERIFY_LEAN_KERNEL", "auto")
	t.Setenv("DC_LEAN_KERNEL_TIMEOUT_MS", "")
	tools := t.TempDir()
	stub := func(name string) string {
		p := filepath.Join(tools, programName(name))
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir must be executable
			t.Fatal(err)
		}
		return p
	}
	resolved, pinned := stub("dcverify-env"), stub("dcverify-pinned")
	// What is run is the file that was judged, so the pin is named with its links
	// followed.
	pinnedFile, err := filepath.EvalSymlinks(pinned)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_VERIFY_BINARY", resolved)
	root, base, _ := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	git := func(args ...string) string {
		t.Helper()
		return gitIn(t, root, args...)
	}
	if err := os.WriteFile(filepath.Join(root, "Spec.lean"), []byte("theorem t : True := trivial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "Spec.lean")
	git("commit", "-qm", "lean")
	head := git("rev-parse", "HEAD")
	diff := git("diff", base, head)
	want, lean := devcouncil.RigorLeanDeadline(diff)
	if !lean || want <= 240*time.Second {
		t.Fatalf("Manvi's deadline for a Lean range is %v; the test needs it past DevCouncil's 240s default", want)
	}
	for _, c := range []struct {
		name, verifier, wantBinary string
	}{
		{"pinned outside the checkout", pinned, pinnedFile},
		{"pinned inside the checkout is refused", filepath.Join(root, "a.go"), ""},
		{"not pinned", "", resolved},
	} {
		t.Run(c.name, func(t *testing.T) {
			mod, _ := reviewModuleWith(t, nil)
			mod.noGateRigor = false
			mod.Deps.VerifierBinary = c.verifier
			var gotBin string
			var gotTimeout time.Duration
			mod.gateRigorSeen = func(b string, d time.Duration) { gotBin, gotTimeout = b, d }
			mb := git("merge-base", base, head)
			mod.runPRGate(context.Background(), root, base, mb, head, "", nil, errors.New("no blast"), nil)
			// A refused pin leaves no verifier to set a deadline on.
			deadline := want
			if c.wantBinary == "" {
				deadline = 0
			}
			if gotBin != c.wantBinary || gotTimeout != deadline {
				t.Fatalf("gate dcverify = %q under %v, want %q under %v", gotBin, gotTimeout, c.wantBinary, deadline)
			}
		})
	}
}

// With the Lean kernel off, DevCouncil's client keeps its own default: Manvi's
// shorter one is sized for a task's diff, not a pull request's.
func TestPRGateKeepsDevCouncilsDeadlineWithoutLean(t *testing.T) {
	t.Setenv("DC_VERIFY_LEAN_KERNEL", "")
	stub := filepath.Join(t.TempDir(), "dcverify")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir must be executable
		t.Fatal(err)
	}
	t.Setenv("MANVI_VERIFY_BINARY", stub)
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	mod, _ := reviewModuleWith(t, nil)
	mod.noGateRigor = false
	seen := false
	var got time.Duration
	mod.gateRigorSeen = func(_ string, d time.Duration) { seen, got = true, d }
	mod.runPRGate(context.Background(), root, base, base, head, "", nil, errors.New("no blast"), nil)
	if !seen || got != 0 {
		t.Fatalf("seen=%v timeout=%v, want DevCouncil's default (0)", seen, got)
	}
}

// When DevCouncil's resolver finds no dcverify (override unset, none on PATH
// or in ~/.local/bin), a pinned host binary is not used on its own: Manvi
// cannot build DevCouncil's client without importing it, so the gate reports
// dcverify missing, an error and never a pass.
func TestPRGatePinnedVerifierWithoutAResolvedClientIsMissing(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	pinned := filepath.Join(t.TempDir(), "dcverify")
	if err := os.WriteFile(pinned, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir must be executable
		t.Fatal(err)
	}
	t.Setenv("MANVI_VERIFY_BINARY", "")
	t.Setenv("PATH", filepath.Dir(gitPath))
	t.Setenv("HOME", t.TempDir())
	if _, err := exec.LookPath("dcverify"); err == nil {
		t.Skip("dcverify sits beside git on this host; the resolver cannot be made to miss it")
	}
	mod, _ := reviewModuleWith(t, nil)
	mod.noGateRigor = false
	mod.Deps.VerifierBinary = pinned
	mod.gateRigorSeen = func(string, time.Duration) { t.Error("a client was built with no resolver answer") }
	g, _ := mod.runPRGate(context.Background(), root, base, base, head, "", nil, errors.New("no blast"), nil)
	if g.Outcome != prgate.OutcomeError || g.ErrorCode != "dcverify_missing" {
		t.Fatalf("gate = %s/%s, want error/dcverify_missing", g.Outcome, g.ErrorCode)
	}
}
