package serve

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// errNoIndex is what the pinned DevCouncil answers for a checkout with no index.
var errNoIndex = errors.New(`devmap query is not ready (schema_relation="missing" reader_ready=false query_ready=false)`)

// unindexedDevmap has no index until something builds one. queryErr, when set,
// is what a blast answers even after that. indexed starts it with an index, and
// keepsFailing leaves it without one whatever is built.
type unindexedDevmap struct {
	fakeFullPRDevmap
	indexed, keepsFailing bool
	firstErr, queryErr    error
	blasts                int
}

func (d *unindexedDevmap) Extended(ctx context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	if q.Kind == devmapext.QueryBlast {
		d.blasts++
		if !d.indexed && (d.buildCalls == 0 || d.keepsFailing) {
			return mapclient.AdvancedResult{}, d.firstErr
		}
		if d.queryErr != nil {
			return mapclient.AdvancedResult{}, d.queryErr
		}
	}
	return d.fakeFullPRDevmap.Extended(ctx, q)
}

// deterministicReview runs a review with no consent, no triage model and
// nothing but local-only mode, the one a repository with no key gets.
func deterministicReview(t *testing.T, dm DevmapClient, params PRReviewParams) PRReviewResult {
	t.Helper()
	mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, nil)
	if dm != nil {
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
	}
	params.LappiMode = PRTriageModeLocalOnly
	params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1}
	res, rpcErr := mod.RunPRReview(context.Background(), params)
	if rpcErr != nil {
		t.Fatalf("a review with no key and no consent failed: %+v", rpcErr)
	}
	if len(*calls) != 0 {
		t.Fatalf("a local-only review called a model %d time(s)", len(*calls))
	}
	return res
}

func TestPRReviewBuildsAMissingIndexOnlyWhenAsked(t *testing.T) {
	root, base, head, _ := cloneRepo(t)
	blastAt := func(indexed string) string {
		return blastFixture{root: root, since: base, head: indexed, complete: true, seeds: []blastSym{{"a.go", "Clamp", 0}}}.json(t)
	}
	cases := []struct {
		name          string
		refresh       bool
		firstErr      error
		queryErr      error
		buildErr      error
		indexed       string
		wantStatus    string
		wantRefreshed bool
		wantBuilds    int
		wantBlasts    int
		wantReason    []string
	}{
		{name: "opted in: built once, asked once more", refresh: true, firstErr: errNoIndex, indexed: head,
			wantStatus: PRDevMapImpactUsed, wantRefreshed: true, wantBuilds: 1, wantBlasts: 2},
		{name: "not opted in: nothing is written", firstErr: errNoIndex, indexed: head,
			wantStatus: PRDevMapImpactFailed, wantBlasts: 1, wantReason: []string{"query is not ready"}},
		{name: "the build fails", refresh: true, firstErr: errNoIndex, buildErr: errors.New("disk is full"), indexed: head,
			wantStatus: PRDevMapImpactFailed, wantBuilds: 1, wantBlasts: 1, wantReason: []string{"disk is full", "query is not ready"}},
		{name: "the query fails again", refresh: true, firstErr: errNoIndex, queryErr: errors.New("index is corrupt"), indexed: head,
			wantStatus: PRDevMapImpactFailed, wantBuilds: 1, wantBlasts: 2, wantReason: []string{"index is corrupt", "query is not ready"}},
		{name: "another error builds nothing", refresh: true, firstErr: errors.New("devmap timed out"), indexed: head,
			wantStatus: PRDevMapImpactFailed, wantBlasts: 1, wantReason: []string{"devmap timed out"}},
		{name: "a built index at another commit is not built twice", refresh: true, firstErr: errNoIndex, indexed: base,
			wantStatus: PRDevMapImpactSkipped, wantBuilds: 1, wantBlasts: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dm := &unindexedDevmap{firstErr: c.firstErr, queryErr: c.queryErr}
			dm.blastSeq, dm.buildErr = []string{blastAt(c.indexed)}, c.buildErr
			res := deterministicReview(t, dm, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, RefreshDevMapIndex: c.refresh})
			got := res.DevMapImpact
			if got == nil || got.Status != c.wantStatus || got.Refreshed != c.wantRefreshed {
				t.Fatalf("impact = %+v, want status %s refreshed %v", got, c.wantStatus, c.wantRefreshed)
			}
			if dm.buildCalls != c.wantBuilds || dm.blasts != c.wantBlasts {
				t.Fatalf("builds=%d blasts=%d, want %d and %d", dm.buildCalls, dm.blasts, c.wantBuilds, c.wantBlasts)
			}
			if c.wantBuilds == 0 && len(dm.seedCalls)+len(dm.buildSeedFromCalls) != 0 {
				t.Fatal("an index was seeded without being asked for")
			}
			for _, w := range c.wantReason {
				if !strings.Contains(got.Reason, w) {
					t.Fatalf("reason %q does not say %q", got.Reason, w)
				}
			}
			if c.wantStatus != PRDevMapImpactUsed {
				if res.Verdict == nil || res.Verdict.Recommendation != PRVerdictNeedsReview ||
					!slices.ContainsFunc(res.Verdict.DecidedBy, func(s string) bool { return strings.Contains(strings.ToLower(s), "devmap") }) {
					t.Fatalf("verdict = %+v, want needs_review naming DevMap", res.Verdict)
				}
			}
		})
	}
}

// An incremental review asks DevMap twice, from the last review and from the
// merge base. A build or refresh that failed for the first is not run again for
// the second: each can take the whole minute.
func TestPRReviewBuildsAnIndexOnceForAllItsQuestions(t *testing.T) {
	root, base, last := linearRepo(t, "package main\n\n// A returns a number.\nfunc A() int { return 1 }\n")
	if err := os.WriteFile(filepath.Join(root, "b.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-qm", "more")
	head := gitIn(t, root, "rev-parse", "HEAD")
	stale := blastFixture{root: root, since: last, head: last, complete: true}.json(t)

	for name, dm := range map[string]*unindexedDevmap{
		"missing": {firstErr: errNoIndex},
		"stale":   {indexed: true},
	} {
		t.Run(name, func(t *testing.T) {
			dm.blastSeq, dm.buildErr = []string{stale, stale, stale, stale}, errors.New("timed out after 1m0s")
			dm.keepsFailing = name == "missing"
			res := deterministicReview(t, dm, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, LastReviewedSHA: last, RefreshDevMapIndex: true})
			if res.IncrementalFromSHA != last || dm.blasts != 2 {
				t.Fatalf("since %q after %d question(s), want an incremental review that asks two", res.IncrementalFromSHA, dm.blasts)
			}
			if dm.buildCalls != 1 {
				t.Fatalf("%d builds, want 1", dm.buildCalls)
			}
			if !strings.Contains(res.DevMapImpact.Reason, "timed out after 1m0s") {
				t.Fatalf("impact = %+v", res.DevMapImpact)
			}
		})
	}
}

// A review no model took part in says so, in its first line, its kind, its
// signed attestation and its reviewer run, and never finds "no concerns".
func TestPRReviewSaysWhatReadTheChange(t *testing.T) {
	repo, base, head := initAblationTestRepo(t)
	answer := func(o lappi.PRTriageOutcome) PRLappiTriager {
		return &mockLappiTriager{callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome { return o }}
	}
	escalated := lappi.PRTriageDecisionEscalate
	cases := []struct {
		name      string
		triager   PRLappiTriager
		mode      string
		kind      PRReviewKind
		status    dc.ReviewerStatus
		firstLine string
	}{
		{"no triage model", nil, PRTriageModeLocalOnly, PRReviewKindDeterministic, dc.ReviewerFailed,
			"Deterministic checks only. No AI model read this change."},
		{"triage model unavailable", answer(lappi.PRTriageOutcome{Reading: lappi.Unavailable, Decision: escalated, Escalate: true, Reason: "connection_refused"}),
			PRTriageModeLocalOnly, PRReviewKindDeterministic, dc.ReviewerFailed,
			"Deterministic checks only. No AI model read this change."},
		{"triage model abstained", answer(lappi.PRTriageOutcome{Reading: lappi.ModelAbstained, Decision: escalated, Escalate: true, Reason: "abstained"}),
			PRTriageModeLocalOnly, PRReviewKindDeterministic, dc.ReviewerFailed,
			"Deterministic checks only. The local triage model was asked about this change and gave no answer."},
		{"triage model escalated", answer(lappi.PRTriageOutcome{Reading: lappi.ModelAnswered, Decision: escalated, Escalate: true, Reason: "model_escalated"}),
			PRTriageModeLocalOnly, PRReviewKindLappiTriage, dc.ReviewerCompleted, "Lappi-PR local-only triage escalated"},
		{"triage model passed", &mockLappiTriager{}, PRTriageModeEnforce, PRReviewKindLappiTriage, dc.ReviewerCompleted,
			"Lappi-PR first-pass triage passed"},
		{"reviewers read it", nil, PRTriageModeOff, PRReviewKindAgent, dc.ReviewerCompleted, "Completed "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pub, priv, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			dm := &countingPRDevmapClient{
				blastJSON: blastFixture{root: repo, since: base, head: head, complete: true}.json(t),
			}
			mod, _ := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, c.triager)
			mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
			mod.Deps.SigningKeyID, mod.Deps.SigningKey = "kind-test-key", priv
			res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
				CheckoutPath: repo, BaseSHA: base, HeadSHA: head, LappiMode: c.mode,
				DisableDevCouncil: true,
				EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
				BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			})
			if rpcErr != nil {
				t.Fatalf("%+v", rpcErr)
			}
			if res.ReviewKind != c.kind {
				t.Fatalf("review_kind = %q, want %q", res.ReviewKind, c.kind)
			}
			if !strings.HasPrefix(res.Summary, c.firstLine) {
				t.Fatalf("summary starts %q, want %q", strings.SplitN(res.Summary, "\n", 2)[0], c.firstLine)
			}
			run := res.ReviewRecord.Reviewers[0]
			if run.Status != c.status || (run.Error == "") != (c.status == dc.ReviewerCompleted) {
				t.Fatalf("reviewer run = %+v, want status %s", run, c.status)
			}
			if c.kind == PRReviewKindDeterministic {
				if res.Verdict.Recommendation != PRVerdictNeedsReview || !slices.Contains(res.Verdict.DecidedBy, "1 of 1 reviewer(s) did not complete") {
					t.Fatalf("verdict = %+v", res.Verdict)
				}
				if res.ReviewRecord.Verdict != dc.VerdictFailed {
					t.Fatalf("the signed record of a review nobody did says %s", res.ReviewRecord.Verdict)
				}
			}
			wantSigned := c.kind
			if c.kind == PRReviewKindAgent {
				wantSigned = ""
			}
			if res.Attestation.ReviewKind != wantSigned {
				t.Fatalf("attested review_kind = %q, want %q", res.Attestation.ReviewKind, wantSigned)
			}
			if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
				t.Fatal(err)
			}
			forged := *res.Attestation
			forged.ReviewKind = PRReviewKindAgent
			if VerifyPRReviewAttestation(forged, res.ReviewRecord.Signature, *res.PRGate, pub) == nil {
				t.Fatal("a changed review_kind still verifies")
			}
		})
	}
}

// A fast pass is only ever the triage model's own answer. If one ever arrived
// without it, it must not read as a review.
func TestPRReviewLappiNoAnswer(t *testing.T) {
	if got := prLappiNoAnswer(PRLappiFirstPass{Reading: lappi.ModelAnswered.String()}); got != "" {
		t.Fatalf("an answer reads as none: %q", got)
	}
	d := PRTriageDecision{Route: PRTriageRouteFastPass, FirstPass: PRLappiFirstPass{Reading: lappi.NotAsked.String()}}
	if prReviewKind(d, 0) != PRReviewKindDeterministic || prLappiNoAnswer(d.FirstPass) == "" {
		t.Fatal("a fast pass with no answer counts as a triage model's review")
	}
}

func TestPRReviewKindHeadlineNamesALocalModel(t *testing.T) {
	run := func(model string, status dc.ReviewerStatus) dc.ReviewerRun {
		return dc.ReviewerRun{Model: model, Status: status}
	}
	d := PRTriageDecision{Route: PRTriageRouteEscalateLLM}
	runs := []dc.ReviewerRun{run("local-a", dc.ReviewerCompleted), run("local-a", dc.ReviewerCompleted), run("local`b\n", dc.ReviewerCompleted), run("local-dead", dc.ReviewerFailed)}
	got := prReviewKindHeadline(PRReviewKindAgent, d, PRReviewEndpointLoopback, runs)
	if got != "Reviewed by a local model (`local-a`, `localb`)." {
		t.Fatalf("headline = %q", got)
	}
	if got := prReviewKindHeadline(PRReviewKindAgent, d, PRReviewEndpointAWSBedrock, runs); got != "" {
		t.Fatalf("a remote provider's review is headlined %q", got)
	}
}

// deadProvider is a model server that is not there.
type deadProvider struct{ *stubBYOKProvider }

func (deadProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, errors.New("dial tcp 127.0.0.1:8000: connect: connection refused")
}

// Reviewers that were asked and did not finish read nothing for this review. Its
// first line, kind and signed attestation say so.
func TestPRReviewWithNoReviewerFinishedIsNotAModelsReview(t *testing.T) {
	repo, base, head, _ := makeTestGitRepo(t)
	run := func(t *testing.T, mode string, triager PRLappiTriager) PRReviewResult {
		t.Helper()
		dm := &countingPRDevmapClient{
			blastJSON: blastFixture{root: repo, since: base, head: head, complete: true}.json(t),
		}
		mod := &PRReviewModule{Deps: PRReviewDeps{
			LappiTriage: triager,
			Devmap:      func(context.Context, string) DevmapClient { return dm },
			NewProvider: func(context.Context) (llm.Provider, string, error) {
				return deadProvider{&stubBYOKProvider{name: "local"}}, "qwen", nil
			},
		}, noGateRigor: true}
		res, rpcErr := mod.RunPRReview(t.Context(), PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head,
			DisableDevCouncil: true,
			LappiMode:         mode, BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1_000_000}})
		if rpcErr != nil {
			t.Fatalf("%+v", rpcErr)
		}
		return res
	}
	for _, c := range []struct {
		name, mode string
		triager    PRLappiTriager
		kind       PRReviewKind
		firstLine  string
	}{
		{"no triage", PRTriageModeOff, nil, PRReviewKindDeterministic,
			"No reviewer finished, so no AI review of this change is in this result. Deterministic checks only."},
		{"a triage model answered first", PRTriageModeEnforce, &mockLappiTriager{callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome {
			return lappi.PRTriageOutcome{Reading: lappi.ModelAnswered, Decision: lappi.PRTriageDecisionEscalate, Escalate: true, Reason: "model_escalated"}
		}}, PRReviewKindLappiTriage,
			"No reviewer finished. Only the local triage model read this change."},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := run(t, c.mode, c.triager)
			if res.OK || res.ReviewKind != c.kind || res.Attestation.ReviewKind != c.kind {
				t.Fatalf("ok %v, review_kind %q, attested %q, want %q", res.OK, res.ReviewKind, res.Attestation.ReviewKind, c.kind)
			}
			if !strings.HasPrefix(res.Summary, c.firstLine+"\n\nCompleted 0/2 independent reviewer personas") {
				t.Fatalf("summary = %s", res.Summary)
			}
			if res.Verdict.Recommendation != PRVerdictNeedsReview {
				t.Fatalf("verdict = %+v", res.Verdict)
			}
		})
	}
}

// A host posts so many comments and no more. What it drops is the least, and of
// two alike the gate's, which the summary lists as well.
func TestPRReviewCommentsAreOrderedBySeverity(t *testing.T) {
	c := func(severity dc.FindingSeverity, source, body string) PRInlineComment {
		return PRInlineComment{Severity: string(severity), Source: source, Body: body}
	}
	got := prMergeComments(
		[]PRInlineComment{c(dc.SeverityBlocker, PRCommentSourceGate, "gate blocker"), c(dc.SeverityMajor, PRCommentSourceGate, "gate major"), c(dc.SeverityNit, PRCommentSourceGate, "gate nit")},
		[]PRInlineComment{c(dc.SeverityNit, "", "nit"), c(dc.SeverityMajor, "", "major 1"), c(dc.SeverityBlocker, "", "blocker"), c(dc.SeverityMajor, "", "major 2")},
	)
	var order []string
	for _, x := range got {
		order = append(order, x.Body)
	}
	if want := []string{"blocker", "gate blocker", "major 1", "major 2", "gate major", "nit", "gate nit"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestPRGateFindingsReachTheSummaryAndTheirLines(t *testing.T) {
	diff := fileDiff("a.go", "-x\n+y\n")
	gate := prgate.Report{
		Outcome: prgate.OutcomeFailure,
		Summary: prgate.SummaryCounts{BlockingFindings: 1, AdvisoryFindings: 3},
		Findings: []prgate.FindingItem{
			{ID: "1", GapType: "missing_test", Severity: "low", Path: "a.go", Line: 1, Message: "no test"},
			{ID: "2", GapType: "stub", Severity: "high", Blocking: true, Path: "a.go", Line: 1, Message: "panics", EvidenceRedacted: "EVIDENCE"},
			{ID: "3", GapType: "stub", Severity: "high", Blocking: true, Path: "a.go", Line: 1, Message: "panics again"},
			{ID: "4", GapType: "stub", Severity: "high", Path: "a.go", Line: 40, Message: "off the diff"},
			{ID: "5", GapType: "stub", Severity: "high", Path: "b`.go\n# x", Line: 3, Message: "odd\nname"},
			{ID: "6", GapType: prSARIFGapType, Severity: "high", Path: "a.go", Line: 1, Message: "scanner says"},
		},
	}
	comments := prGateComments(gate, diff)
	var got []string
	for _, c := range comments {
		if c.Source != PRCommentSourceGate || c.Persona != prGatePersona || c.Side != "RIGHT" || c.Quote != "" {
			t.Fatalf("comment = %+v", c)
		}
		if strings.Contains(strings.ToLower(c.Persona+c.Body), "devcouncil") {
			t.Fatalf("a comment from Manvi's own checks is signed as DevCouncil's: %+v", c)
		}
		got = append(got, fmt.Sprintf("%s:%d %s %s", c.Path, c.Line, c.Category, c.Severity))
	}
	if want := []string{"a.go:1 stub blocker", "a.go:1 missing_test nit"}; !slices.Equal(got, want) {
		t.Fatalf("comments = %v, want %v", got, want)
	}

	sum := prGateSummarySection(gate)
	for _, w := range []string{
		"Checks Manvi ran itself for this review: failure, 1 blocking and 3 advisory finding(s)",
		"A separate DevCouncil gate on the pull request may run more and decides on its own.",
		"\n- `a.go:1` stub (blocking): panics\n",
		"\n- `a.go:40` stub: off the diff",
		"\n- `b'.go # x:3` stub: odd name",
		"1 finding(s) from external scanners",
	} {
		if !strings.Contains(sum, w) {
			t.Fatalf("summary lacks %q:\n%s", w, sum)
		}
	}
	// DevCouncil's own gate can block a pull request these checks passed.
	if strings.Contains(sum, "DevCouncil gate:") {
		t.Fatalf("the summary states a result for DevCouncil's gate:\n%s", sum)
	}
	if strings.Contains(sum, "EVIDENCE") || strings.Contains(sum, "scanner says") {
		t.Fatalf("summary repeats evidence or a scanner's finding:\n%s", sum)
	}
	if strings.Index(sum, "panics") > strings.Index(sum, "no test") {
		t.Fatalf("a blocking finding is listed after an advisory one:\n%s", sum)
	}

	var many prgate.Report
	for i := range maxPRGateListedFindings + 5 {
		many.Findings = append(many.Findings, prgate.FindingItem{GapType: fmt.Sprintf("g%d", i), Path: "a.go", Line: 1})
	}
	if s := prGateSummarySection(many); !strings.Contains(s, "\n- 5 more not listed") || strings.Count(s, "`a.go:1`") != maxPRGateListedFindings {
		t.Fatalf("a long list is not capped and counted:\n%s", s)
	}
	if n := len(prGateComments(many, diff)); n != maxPRGateListedFindings {
		t.Fatalf("%d comments, want no more than the %d listed", n, maxPRGateListedFindings)
	}
}

// The gate for real, with no model: the finding a reader needs is on its line.
// With reviewers and auto-fix on, the gate's comment is not a target to patch.
func TestPRReviewStubIsCommentedOnAndNeverAutoFixed(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	root, base, head := linearRepo(t, "package main\n\n// A is not written yet.\nfunc A() int {\n\tpanic(\"not implemented\")\n}\n")
	covPath := filepath.Join(t.TempDir(), "cover.out")
	if err := os.WriteFile(covPath, []byte("mode: set\na.go:1.1,6.1 1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dm := &fakeBlastDevmap{
		data: blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "A", 0}}}.json(t),
		byKind: map[mapclient.QueryKind]string{
			devmapext.QueryClones:   `{"groups":{"hidden":0,"items":[]},"resolution":"Available"}`,
			devmapext.QuerySuspects: `{"complete":true,"suspects":[]}`,
		},
	}
	run := func(t *testing.T, params PRReviewParams) PRReviewResult {
		t.Helper()
		mod, _ := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, nil)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
		mod.noGateRigor = false
		params.CheckoutPath, params.BaseSHA, params.HeadSHA, params.CoveragePath = root, base, head, covPath
		res, rpcErr := mod.RunPRReview(context.Background(), params)
		if rpcErr != nil {
			t.Fatalf("%+v", rpcErr)
		}
		stubs := 0
		for _, c := range res.Comments {
			if c.Source == PRCommentSourceGate && strings.Contains(c.Category, "stub") {
				stubs++
				if c.Path != "a.go" || c.Line != 5 {
					t.Fatalf("stub comment on %s:%d, want a.go:5", c.Path, c.Line)
				}
			}
		}
		if stubs != 1 {
			t.Fatalf("%d stub comment(s), want 1: %+v (gate %+v)", stubs, res.Comments, res.PRGate.Findings)
		}
		if !strings.Contains(res.Summary, "`a.go:5`") {
			t.Fatalf("the summary does not name the stub:\n%s", res.Summary)
		}
		if res.Verdict.Recommendation != PRVerdictChangesRequired {
			t.Fatalf("verdict = %+v", res.Verdict)
		}
		if len(res.ReviewRecord.Findings) != 0 {
			t.Fatalf("a gate finding was signed as a reviewer's: %+v", res.ReviewRecord.Findings)
		}
		return res
	}

	t.Run("no model", func(t *testing.T) {
		if res := run(t, PRReviewParams{LappiMode: PRTriageModeLocalOnly, BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1}}); res.ReviewKind != PRReviewKindDeterministic {
			t.Fatalf("review_kind = %q", res.ReviewKind)
		}
	})
	t.Run("auto-fix", func(t *testing.T) {
		res := run(t, PRReviewParams{
			LappiMode:      PRTriageModeOff,
			AutoFix:        &PRReviewAutoFixConfig{Enabled: true},
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if res.AutoFix == nil || !strings.Contains(res.AutoFix.SkippedReason, "no qualifying") {
			t.Fatalf("auto-fix took a gate comment as its target: %+v", res.AutoFix)
		}
	})
}
