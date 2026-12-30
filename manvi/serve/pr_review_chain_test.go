package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	chainClean = `{"summary":"ok","findings":[]}`
	// chainBlocker is about a.go's own change in chainRepo.
	chainBlocker = `{"summary":"bad","findings":[{"severity":"blocker","path":"a.go","line":4,"quote":"func A() int { return 2 }","summary":"A returns the wrong number.","category":"logic","confidence":"high"}]}`
	chainNit     = `{"summary":"ok","findings":[{"severity":"nit","path":"a.go","line":4,"quote":"func A() int { return 2 }","summary":"A could be a constant.","category":"style","confidence":"high"}]}`
)

// chainDevmap answers a blast from whatever commit it is asked about, as a
// chained review asks from two: the gate's from the merge base, the reviewers'
// from the earlier review's head.
type chainDevmap struct {
	fakeBlastDevmap
	blast func(since string) string
}

func (c *chainDevmap) Extended(ctx context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	if q.Kind == devmapext.QueryDiffCheck { // every review gets a client of its own
		c.mu.Lock()
		c.last = c.blast(q.Since)
		c.mu.Unlock()
	}
	if q.Kind != devmapext.QueryBlast {
		return c.fakeBlastDevmap.Extended(ctx, q)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return mapclient.AdvancedResult{Data: json.RawMessage(c.blast(q.Since)), Index: &mapclient.Status{GenerationID: 7}}, nil
}

// chainRepo is a pull request that changes a.go, over a base that also has b.go.
// Later pushes are made with push.
type chainRepo struct {
	root, base, head string
	mod              *PRReviewModule
	// srv and calls are the last review's reviewers.
	srv   *httptest.Server
	calls *[]recordedBedrockCall
	// reply is what every reviewer answers.
	reply string
	// blast changes what DevMap says of the range since a commit.
	blast func(*blastFixture)
	cover string
}

func newChainRepo(t *testing.T) *chainRepo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the dcredact stand-in is a shell script")
	}
	r := &chainRepo{reply: chainClean, cover: writeCover(t, "a.go", "b.go", "c.go")}
	r.root, r.base, r.head = linearRepo(t, "package main\n\n// A returns one.\nfunc A() int { return 1 }\n\nvar _ = 0\n")
	// linearRepo has one file; the base is made again with two.
	r.write(t, "a.go", "package main\n\n// A returns a number.\nfunc A() int { return 1 }\n")
	r.write(t, "b.go", "package main\n\n// B returns a number.\nfunc B() int { return 1 }\n")
	r.base = r.commit(t)
	r.push(t, "a.go", "package main\n\n// A returns a number.\nfunc A() int { return 2 }\n")

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	r.mod = &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock:   func() llm.Provider { return fakeBedrockProvider(r.srv) },
		RedactBinary: makeFakeDCRedactForServe(t, "", 0), RequireRedactBinary: true,
		SigningKeyID: "chain-test-key", SigningKey: priv,
		Devmap: func(context.Context, string) DevmapClient {
			return &chainDevmap{
				fakeBlastDevmap: fakeBlastDevmap{byKind: map[mapclient.QueryKind]string{
					devmapext.QueryClones:   `{"groups":{"hidden":0,"items":[]},"resolution":"Available"}`,
					devmapext.QuerySuspects: `{"complete":true,"suspects":[]}`,
				}},
				blast: func(since string) string {
					f := blastFixture{root: r.root, since: since, head: r.head, complete: true}
					for name := range strings.FieldsSeq(gitIn(t, r.root, "diff", "--name-only", "--diff-filter=AM", since, r.head)) {
						f.seeds = append(f.seeds, blastSym{name, strings.ToUpper(strings.TrimSuffix(name, ".go")), 0})
					}
					if r.blast != nil {
						r.blast(&f)
					}
					return f.json(t)
				},
			}
		},
	}, noGateRigor: true}
	return r
}

func (r *chainRepo) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.root, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *chainRepo) commit(t *testing.T) string {
	t.Helper()
	gitIn(t, r.root, "add", "-A")
	gitIn(t, r.root, "commit", "-qm", "change")
	r.head = gitIn(t, r.root, "rev-parse", "HEAD")
	return r.head
}

func (r *chainRepo) push(t *testing.T, name, body string) {
	t.Helper()
	r.write(t, name, body)
	r.commit(t)
}

func (r *chainRepo) pushB(t *testing.T) {
	t.Helper()
	r.push(t, "b.go", "package main\n\n// B returns a number.\nfunc B() int { return 2 }\n")
}

func (r *chainRepo) params(prior *PRPriorReview) PRReviewParams {
	return PRReviewParams{CheckoutPath: r.root, BaseSHA: r.base, HeadSHA: r.head, Repository: "o/r", PullNumber: 7,
		LappiMode: PRTriageModeOff, CoveragePath: r.cover, PriorReview: prior}
}

func (r *chainRepo) review(t *testing.T, prior *PRPriorReview, change ...func(*PRReviewParams)) PRReviewResult {
	t.Helper()
	r.srv, r.calls = startFakeBedrock(t, func(int, recordedBedrockCall) string { return r.reply })
	params := r.params(prior)
	for _, c := range change {
		c(&params)
	}
	return runReview(t, r.mod, params)
}

// resign puts a changed review under the host's own key again, for the
// conditions that are about what a genuine review said.
func (r *chainRepo) resign(t *testing.T, p *PRPriorReview) {
	t.Helper()
	if err := p.ReviewRecord.Sign(r.mod.Deps.SigningKeyID, r.mod.Deps.SigningKey); err != nil {
		t.Fatal(err)
	}
	p.Attestation.RecordSignature = p.ReviewRecord.Signature
	if err := signPRReviewAttestation(&p.Attestation, r.mod.Deps.SigningKeyID, r.mod.Deps.SigningKey); err != nil {
		t.Fatal(err)
	}
}

func priorOf(t *testing.T, res PRReviewResult) *PRPriorReview {
	t.Helper()
	if res.Attestation == nil || res.PRGate == nil {
		t.Fatalf("no attestation or gate report to pass on: %+v", res)
	}
	return &PRPriorReview{ReviewRecord: res.ReviewRecord, Attestation: *res.Attestation, PRGate: *res.PRGate}
}

// wantChained checks that a.go was left to the earlier review.
func wantChained(t *testing.T, res PRReviewResult, priorHead string, depth, carried int) {
	t.Helper()
	want := PRReviewChain{Used: true, PriorHeadSHA: priorHead, Depth: depth, CarriedFindings: carried}
	if res.ReviewChain == nil || *res.ReviewChain != want {
		t.Fatalf("review_chain = %+v, want %+v", res.ReviewChain, want)
	}
	if res.IncrementalFromSHA != priorHead || len(res.FilesSkipped) == 0 {
		t.Fatalf("since %q, skipped %v", res.IncrementalFromSHA, res.FilesSkipped)
	}
}

// wantFull checks that the whole pull request was read, and that nothing in the
// attestation says otherwise.
func wantFull(t *testing.T, res PRReviewResult, why string) {
	t.Helper()
	c := res.ReviewChain
	if c == nil || c.Used || c.Depth != 0 || c.CarriedFindings != 0 || !strings.Contains(c.FallbackReason, why) {
		t.Fatalf("review_chain = %+v, want a full review because %q", c, why)
	}
	if res.IncrementalFromSHA != "" || len(res.FilesSkipped) != 0 || !slices.Contains(res.FilesReviewed, "a.go") {
		t.Fatalf("not a full review: since %q, reviewed %v, skipped %v", res.IncrementalFromSHA, res.FilesReviewed, res.FilesSkipped)
	}
	if a := res.Attestation; a.PriorRecordSignature != "" || a.ChainDepth != 0 || a.CarriedFindings != 0 || a.IncrementalFromSHA != "" {
		t.Fatalf("a full review signed a chain: %+v", a)
	}
	// Only reviewers who read it all make it a full review.
	want := "this is a full review: "
	if res.ReviewKind != PRReviewKindAgent {
		want = "still to come: "
		if !decidedBy(res, "no reviewer read the whole change in its place") {
			t.Fatalf("verdict = %+v", res.Verdict)
		}
	}
	if !strings.Contains(res.Summary, want+c.FallbackReason) {
		t.Fatalf("the summary does not say why:\n%s", res.Summary)
	}
}

func decidedBy(res PRReviewResult, part string) bool {
	return slices.ContainsFunc(res.Verdict.DecidedBy, func(s string) bool { return strings.Contains(s, part) })
}

// The case the chain is for, with the real gate: a clean signed review, then a
// clean push to another file. The verdict is clean, says what it rests on, and
// the signed scope names it. The next push chains to that review in turn.
func TestPRReviewChainOfCleanReviewsReachesNoConcerns(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	r := newChainRepo(t)
	r.mod.noGateRigor = false
	first := r.review(t, nil)
	if first.ReviewChain != nil || first.Verdict.Recommendation != PRVerdictNoConcerns {
		t.Fatalf("the first review: chain %+v, verdict %+v", first.ReviewChain, first.Verdict)
	}
	firstHead := r.head

	r.pushB(t)
	second := r.review(t, priorOf(t, first))
	wantChained(t, second, firstHead, 1, 0)
	if second.Verdict.Recommendation != PRVerdictNoConcerns || !decidedBy(second, "chained review since "+firstHead+": 1 unchanged file(s)") {
		t.Fatalf("verdict = %+v", second.Verdict)
	}
	if !slices.Equal(second.FilesSkipped, []string{"a.go"}) || !slices.Equal(second.FilesReviewed, []string{"b.go"}) {
		t.Fatalf("reviewed %v, skipped %v", second.FilesReviewed, second.FilesSkipped)
	}
	a := second.Attestation
	if a.PriorRecordSignature != first.ReviewRecord.Signature || a.ChainDepth != 1 || a.IncrementalFromSHA != firstHead || !slices.Equal(a.FilesSkipped, []string{"a.go"}) {
		t.Fatalf("attestation = %+v", a)
	}
	pub, ok := r.mod.Deps.SigningKey.Public().(ed25519.PublicKey)
	if !ok {
		t.Fatal("no public key")
	}
	if err := VerifyPRReviewAttestation(*a, second.ReviewRecord.Signature, *second.PRGate, pub); err != nil {
		t.Fatal(err)
	}
	changed := *a
	changed.ChainDepth = 0
	if VerifyPRReviewAttestation(changed, second.ReviewRecord.Signature, *second.PRGate, pub) == nil {
		t.Fatal("the chain depth is not signed")
	}
	if !strings.Contains(second.ReviewRecord.Isolation.Detail, firstHead) {
		t.Fatalf("the record alone does not say what this run read: %q", second.ReviewRecord.Isolation.Detail)
	}
	if prompt := promptOf(t, r.calls); strings.Contains(prompt, "return 2 }\n") && strings.Contains(prompt, "+func A()") {
		t.Fatal("the skipped file's diff was sent to the reviewers")
	}

	secondHead := r.head
	r.push(t, "c.go", "package main\n\n// C returns a number.\nfunc C() int { return 1 }\n")
	third := r.review(t, priorOf(t, second))
	wantChained(t, third, secondHead, 2, 0)
	if !slices.Equal(third.FilesSkipped, []string{"a.go", "b.go"}) || !slices.Equal(third.FilesReviewed, []string{"c.go"}) {
		t.Fatalf("reviewed %v, skipped %v", third.FilesReviewed, third.FilesSkipped)
	}
	if third.Verdict.Recommendation != PRVerdictNoConcerns || strings.Count(strings.Join(third.Verdict.DecidedBy, "\n"), "chained review") != 1 {
		t.Fatalf("verdict = %+v", third.Verdict)
	}
}

// Without DevMap nothing says whether an unread file calls the changed code, so
// the review is not a complete chain: it asks for a person, and signs nothing a
// later review could rest on.
func TestPRReviewChainWithoutImpactIsNotCalledClean(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	for name, blast := range map[string]func(*blastFixture){
		"skipped":    func(f *blastFixture) { f.head = f.since },
		"incomplete": func(f *blastFixture) { f.complete, f.unattributed = false, 1 },
	} {
		t.Run(name, func(t *testing.T) {
			r := newChainRepo(t)
			r.mod.noGateRigor = false
			prior, priorHead := priorOf(t, r.review(t, nil)), r.head
			r.pushB(t)
			r.blast = blast
			res := r.review(t, prior)
			wantChained(t, res, priorHead, 1, 0)
			if name == "skipped" && res.DevMapImpact.Status != PRDevMapImpactSkipped {
				t.Fatalf("impact = %+v", res.DevMapImpact)
			}
			if res.Verdict.Recommendation != PRVerdictNeedsReview || !decidedBy(res, "incremental review since "+priorHead) {
				t.Fatalf("verdict = %+v", res.Verdict)
			}
			if a := res.Attestation; a.ChainDepth != 0 || a.PriorRecordSignature != "" || a.IncrementalFromSHA != priorHead {
				t.Fatalf("attestation = %+v", a)
			}
			r.blast = nil
			r.push(t, "c.go", "package main\n")
			wantFull(t, r.review(t, priorOf(t, res)), "incremental review")
		})
	}
}

// Everything a chain rests on is checked, and what does not hold gives a full
// review rather than an error or an incremental one.
func TestPRReviewChainRefusesAPriorReviewItCannotRelyOn(t *testing.T) {
	r := newChainRepo(t)
	r.reply = chainNit
	good, priorHead := priorOf(t, r.review(t, nil)), r.head
	r.pushB(t)
	wantChained(t, r.review(t, good), priorHead, 1, 1)

	for _, c := range []struct {
		name, why string
		sign      bool
		// run makes the whole review, for the conditions checked during one and
		// one of each other kind. The rest are asked of the check itself.
		run    bool
		prior  func(*PRPriorReview)
		params func(*PRReviewParams)
	}{
		{name: "edited record under its old signature", run: true, why: "review record", prior: func(p *PRPriorReview) { p.ReviewRecord.Findings = nil }},
		{name: "edited finding under its old signature", why: "review record", prior: func(p *PRPriorReview) { p.ReviewRecord.Findings[0].Resolution = dc.ResolutionFixed }},
		{name: "edited attestation", run: true, why: "attestation", prior: func(p *PRPriorReview) { p.Attestation.HeadSHA = r.base }},
		{name: "edited gate report", why: "attestation", prior: func(p *PRPriorReview) { p.PRGate.Outcome = prgate.OutcomeSuccess + "!" }},
		{name: "another pull request", run: true, why: "another pull request", params: func(p *PRReviewParams) { p.PullNumber = 8 }},
		{name: "another repository", why: "another pull request", params: func(p *PRReviewParams) { p.Repository = "o/other" }},
		{name: "no pull request named", why: "names no repository", params: func(p *PRReviewParams) { p.PullNumber = 0 }},
		{name: "another criterion", why: "another acceptance criterion", params: func(p *PRReviewParams) {
			p.AcceptanceCriterionID, p.CriterionSHA256 = "AC-2", strings.Repeat("0", 64)
		}},
		{name: "same head", why: "same commit", sign: true, prior: func(p *PRPriorReview) { p.Attestation.HeadSHA = r.head }},
		{name: "unknown head", why: "not in this checkout", sign: true, prior: func(p *PRPriorReview) { p.Attestation.HeadSHA = strings.Repeat("a", 40) }},
		{name: "built-in redaction", run: true, why: "without dcredact", sign: true, prior: func(p *PRPriorReview) { p.Attestation.Redaction = "builtin" }},
		{name: "no independent reviewers", why: "did not all complete", sign: true, prior: func(p *PRPriorReview) {
			p.Attestation.ReviewKind = PRReviewKindDeterministic
		}},
		{name: "file not shown", why: "not shown the whole change", sign: true, prior: func(p *PRPriorReview) {
			p.Attestation.FilesOmitted = []PRFileOmission{{Path: "a.go", Reason: PROmitBudget}}
		}},
		{name: "findings cap", why: "findings cap", sign: true, prior: func(p *PRPriorReview) { p.Attestation.ReviewersAtCap = 1 }},
		{name: "findings over cap", why: "findings cap", sign: true, prior: func(p *PRPriorReview) { p.Attestation.FindingsOverCap = 1 }},
		{name: "unanchored major", why: "tied to no line", sign: true, prior: func(p *PRPriorReview) {
			p.ReviewRecord.Findings[0].Severity = dc.SeverityMajor
			p.Attestation.UnanchoredFindings = []string{p.ReviewRecord.Findings[0].ID}
		}},
		{name: "degraded", why: "less than it asked for", sign: true, prior: func(p *PRPriorReview) {
			p.Attestation.Degraded = []PRReviewDegradation{{Code: PRReviewDegradedResponseFormatDropped}}
		}},
		{name: "plain incremental", why: "incremental review", sign: true, prior: func(p *PRPriorReview) { p.Attestation.IncrementalFromSHA = r.base }},
		{name: "other model", run: true, why: "reviewers or their models", sign: true, prior: func(p *PRPriorReview) { p.ReviewRecord.Reviewers[0].Model += "-other" }},
		{name: "other learnings", run: true, why: "learnings have changed", sign: true, prior: func(p *PRPriorReview) { p.Attestation.LearningsSHA256 = strings.Repeat("0", 64) }},
		{name: "other rubric", run: true, why: "rubric has changed", sign: true, prior: func(p *PRPriorReview) { p.ReviewRecord.Rubric.SHA256 = strings.Repeat("0", 64) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw, err := json.Marshal(good)
			if err != nil {
				t.Fatal(err)
			}
			var prior PRPriorReview
			if err := json.Unmarshal(raw, &prior); err != nil {
				t.Fatal(err)
			}
			if c.prior != nil {
				c.prior(&prior)
			}
			if c.sign {
				r.resign(t, &prior)
			}
			params := r.params(&prior)
			if c.params != nil {
				c.params(&params)
			}
			if c.run {
				wantFull(t, r.review(t, &prior, func(p *PRReviewParams) { *p = params }), c.why)
				return
			}
			if why := r.mod.prPriorReviewRefusal(t.Context(), r.root, r.base, params); !strings.Contains(why, c.why) {
				t.Fatalf("refused because %q, want %q", why, c.why)
			}
		})
	}

	t.Run("last_reviewed_sha is no fallback", func(t *testing.T) {
		wantFull(t, r.review(t, &PRPriorReview{}, func(p *PRReviewParams) { p.LastReviewedSHA = priorHead }), "review record")
	})
	t.Run("merge base", func(t *testing.T) {
		wantFull(t, r.review(t, good, func(p *PRReviewParams) { p.BaseSHA = gitIn(t, r.root, "rev-parse", r.base+"^") }), "merge base")
	})
	t.Run("a review no reviewer made", func(t *testing.T) {
		head := r.head
		defer func() { r.head = head }()
		r.head = priorHead
		local := priorOf(t, r.review(t, nil, func(p *PRReviewParams) { p.LappiMode = PRTriageModeLocalOnly }))
		r.head = head
		wantFull(t, r.review(t, local), "did not all complete")
	})
	t.Run("a prior review the caller could not read", func(t *testing.T) {
		params := r.params(nil)
		params.PriorReviewError = "the file is not there"
		scope, chain, err := r.mod.prReviewScope(t.Context(), r.root, r.base, params, nil, nil, nil)
		if err != nil || chain.used() || chain.result().FallbackReason != "the file is not there" || len(scope.FilesSkipped) != 0 {
			t.Fatalf("chain %+v, skipped %v, err %v", chain.result(), scope.FilesSkipped, err)
		}
	})
	t.Run("wrong key", func(t *testing.T) {
		defer func(was *PRReviewModule) { r.mod = was }(r.mod)
		r.mod = &PRReviewModule{Deps: r.mod.Deps, noGateRigor: true}
		_, r.mod.Deps.SigningKey, _ = ed25519.GenerateKey(nil)
		wantFull(t, r.review(t, good), "review record")
	})
	t.Run("ephemeral key", func(t *testing.T) {
		defer func(was *PRReviewModule) { r.mod = was }(r.mod)
		r.mod = &PRReviewModule{Deps: r.mod.Deps, noGateRigor: true}
		r.mod.Deps.SigningKeyID, r.mod.Deps.SigningKey = "", nil
		unpinned := priorOf(t, r.review(t, nil))
		wantFull(t, r.review(t, unpinned), "no review signing key")
		wantFull(t, r.review(t, good), "no review signing key")
	})
}

// A finding in a file nobody reads again is still open: it is in the new record
// at its own severity, decides the verdict, and is named in the summary without
// a second inline comment.
func TestPRReviewChainCarriesABlockerInAnUnchangedFile(t *testing.T) {
	r := newChainRepo(t)
	r.reply = chainBlocker
	first, priorHead := r.review(t, nil), r.head
	if len(first.ReviewRecord.Findings) != 1 || len(first.Comments) == 0 {
		t.Fatalf("the first review: %+v", first.ReviewRecord.Findings)
	}
	r.reply = chainClean
	r.pushB(t)
	res := r.review(t, priorOf(t, first))
	wantChained(t, res, priorHead, 1, 1)
	if res.Verdict.Recommendation != PRVerdictChangesRequired || !decidedBy(res, "1 blocker finding(s)") {
		t.Fatalf("verdict = %+v", res.Verdict)
	}
	if len(res.ReviewRecord.Findings) != 1 {
		t.Fatalf("findings = %+v", res.ReviewRecord.Findings)
	}
	f, was := res.ReviewRecord.Findings[0], first.ReviewRecord.Findings[0]
	if f.Severity != dc.SeverityBlocker || f.Resolution != dc.ResolutionOpen || f.Location != "a.go:4" || f.Summary != was.Summary ||
		f.Persona != was.Persona || f.Note != "Carried from the review of "+priorHead+"." {
		t.Fatalf("carried finding = %+v, was %+v", f, was)
	}
	for _, c := range res.Comments {
		if c.Path == "a.go" && c.Source != PRCommentSourceGate {
			t.Fatalf("the carried finding was commented on again: %+v", c)
		}
	}
	if !strings.Contains(res.Summary, "\n- `a.go:4` blocker: A returns the wrong number.") {
		t.Fatalf("the summary does not name the carried finding:\n%s", res.Summary)
	}
	if res.Attestation.CarriedFindings != 1 {
		t.Fatalf("attestation = %+v", res.Attestation)
	}

	// Carried again, it still names the review that made it.
	r.push(t, "c.go", "package main\n")
	again := r.review(t, priorOf(t, res))
	if len(again.ReviewRecord.Findings) != 1 || again.ReviewRecord.Findings[0].Note != f.Note {
		t.Fatalf("findings = %+v", again.ReviewRecord.Findings)
	}
}

// In a file that is read again, the quote decides. Found, the finding is
// carried to where it is now even though no reviewer repeated it, and is one
// finding when one did. Gone, a blocker makes the review a full one, because a
// moved line loses its quote as surely as a fixed one; a nit stays, tied to no
// line.
func TestPRReviewChainLocatesFindingsInAFileReadAgain(t *testing.T) {
	moved := "package main\n\n// Z is new.\nvar Z = 1\n\n// A returns a number.\nfunc A() int { return 2 }\n"
	gone := "package main\n\n// A returns a number.\nfunc A() int { return 3 }\n"
	start := func(t *testing.T, reply string) (*chainRepo, *PRPriorReview, string) {
		t.Helper()
		r := newChainRepo(t)
		// b.go is changed first, so that a file is left unread.
		r.pushB(t)
		r.reply = reply
		prior := priorOf(t, r.review(t, nil))
		r.reply = chainClean
		return r, prior, r.head
	}

	t.Run("moved", func(t *testing.T) {
		r, prior, priorHead := start(t, chainBlocker)
		r.push(t, "a.go", moved)
		res := r.review(t, prior)
		wantChained(t, res, priorHead, 1, 1)
		if f := res.ReviewRecord.Findings; len(f) != 1 || f[0].Location != "a.go:7" || f[0].Severity != dc.SeverityBlocker || len(res.UnanchoredFindings) != 0 {
			t.Fatalf("findings = %+v, unanchored %v", f, res.UnanchoredFindings)
		}
		if res.Verdict.Recommendation != PRVerdictChangesRequired {
			t.Fatalf("verdict = %+v", res.Verdict)
		}
	})
	t.Run("made again", func(t *testing.T) {
		r, prior, priorHead := start(t, chainBlocker)
		r.push(t, "a.go", moved)
		r.reply = strings.Replace(chainBlocker, "blocker", "major", 1)
		res := r.review(t, prior)
		wantChained(t, res, priorHead, 1, 1)
		if f := res.ReviewRecord.Findings; len(f) != 1 || f[0].Severity != dc.SeverityBlocker || !strings.HasPrefix(f[0].Note, prCarriedNotePrefix+priorHead) {
			t.Fatalf("findings = %+v", f)
		}
		if n := strings.Count(res.Summary, "`a.go:7` blocker"); n != 1 {
			t.Fatalf("named %d times in the summary:\n%s", n, res.Summary)
		}
	})
	t.Run("blocker gone", func(t *testing.T) {
		r, prior, _ := start(t, chainBlocker)
		r.push(t, "a.go", gone)
		wantFull(t, r.review(t, prior), "no longer there")
		// With no reviewer to say it is fixed, a person does.
		res := r.review(t, prior, func(p *PRReviewParams) { p.LappiMode = PRTriageModeLocalOnly })
		wantFull(t, res, "no longer there")
	})
	t.Run("nit gone", func(t *testing.T) {
		r, prior, priorHead := start(t, chainNit)
		r.push(t, "a.go", gone)
		res := r.review(t, prior)
		wantChained(t, res, priorHead, 1, 1)
		if f := res.ReviewRecord.Findings; len(f) != 1 || !slices.Equal(res.UnanchoredFindings, []string{f[0].ID}) {
			t.Fatalf("findings = %+v, unanchored %v", f, res.UnanchoredFindings)
		}
	})
}

// A mode is part of what was read: a file made executable since is read again.
func TestPRReviewChainReadsAModeChangeAgain(t *testing.T) {
	r := newChainRepo(t)
	r.pushB(t)
	prior, priorHead := priorOf(t, r.review(t, nil)), r.head
	gitIn(t, r.root, "update-index", "--chmod=+x", "a.go")
	gitIn(t, r.root, "commit", "-qm", "mode")
	r.head = gitIn(t, r.root, "rev-parse", "HEAD")
	gitIn(t, r.root, "checkout", "-q", "--force", "HEAD")
	res := r.review(t, prior)
	wantChained(t, res, priorHead, 1, 0)
	if !slices.Equal(res.FilesReviewed, []string{"a.go"}) || !slices.Equal(res.FilesSkipped, []string{"b.go"}) {
		t.Fatalf("reviewed %v, skipped %v", res.FilesReviewed, res.FilesSkipped)
	}
}

// Every file but the unchanged ones is shown from the merge base, so an earlier
// hunk of a changed file is read with the new one.
func TestPRReviewChainShowsAChangedFileFromTheMergeBase(t *testing.T) {
	r := newChainRepo(t)
	r.pushB(t)
	prior := priorOf(t, r.review(t, nil))
	r.push(t, "a.go", "package main\n\n// A returns a number.\nfunc A() int { return 2 }\n\n// More is new.\nvar More = 1\n")
	if res := r.review(t, prior); !res.ReviewChain.Used {
		t.Fatalf("chain = %+v", res.ReviewChain)
	}
	prompt := promptOf(t, r.calls)
	for _, want := range []string{"-func A() int { return 1 }", "+func A() int { return 2 }", "+var More = 1", "1 unchanged file(s) that review read are not shown"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("the prompt has no %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "+func B()") {
		t.Fatalf("the unchanged file was sent:\n%s", prompt)
	}
}

// A triage pass is not a review: a chain it ends stays with a person, and the
// findings left open are still in the record.
func TestPRReviewChainOnATriagePassAsksForAPerson(t *testing.T) {
	r := newChainRepo(t)
	r.reply = chainNit
	prior, priorHead := priorOf(t, r.review(t, nil)), r.head
	r.pushB(t)
	r.mod.Deps.LappiTriage = &mockLappiTriager{}
	res := r.review(t, prior, func(p *PRReviewParams) { p.LappiMode, p.DisableDevCouncil = "", true })
	if res.LappiFirstPass == nil || res.LappiFirstPass.Status != PRLappiStatusPassed || len(*r.calls) != 0 {
		t.Fatalf("not a triage pass: %+v after %d call(s)", res.LappiFirstPass, len(*r.calls))
	}
	wantChained(t, res, priorHead, 1, 1)
	if res.Verdict.Recommendation != PRVerdictNeedsReview || !decidedBy(res, "incremental review since "+priorHead) {
		t.Fatalf("verdict = %+v", res.Verdict)
	}
	if len(res.ReviewRecord.Findings) != 1 || res.Attestation.ChainDepth != 0 {
		t.Fatalf("findings = %+v, depth %d", res.ReviewRecord.Findings, res.Attestation.ChainDepth)
	}
	r.push(t, "c.go", "package main\n")
	wantFull(t, r.review(t, priorOf(t, res)), "did not all complete")
}

// After five reviews resting on one another, the sixth reads everything.
func TestPRReviewChainDepthIsBounded(t *testing.T) {
	r := newChainRepo(t)
	res := r.review(t, nil)
	for depth := 1; depth <= maxPRReviewChainDepth; depth++ {
		priorHead := r.head
		r.push(t, "b.go", "package main\n\n// B returns a number.\nfunc B() int { return 1"+strings.Repeat("0", depth)+" }\n")
		res = r.review(t, priorOf(t, res))
		wantChained(t, res, priorHead, depth, 0)
		if res.Attestation.ChainDepth != depth {
			t.Fatalf("signed depth = %d, want %d", res.Attestation.ChainDepth, depth)
		}
	}
	r.push(t, "c.go", "package main\n")
	res = r.review(t, priorOf(t, res))
	wantFull(t, res, "a full one is due")
	// That one starts a new chain.
	priorHead := r.head
	r.pushB(t)
	wantChained(t, r.review(t, priorOf(t, res)), priorHead, 1, 0)
}

// What made the earlier review ask for a person about files this run does not
// read still does, however long the chain, and is not repeated.
func TestPRReviewChainKeepsAnEarlierReasonForAPerson(t *testing.T) {
	c := &prReviewChain{report: PRReviewChain{Used: true, PriorHeadSHA: "p2", Depth: 2}, prior: &PRPriorReview{}}
	c.prior.Attestation.Verdict.DecidedBy = []string{
		"devcouncil pr-gate failed: 1 blocking finding(s)",
		"1 blocker finding(s) from the reviewers",
		"chained review since p1: 1 unchanged file(s) rest on the signed review of that commit, 0 finding(s) carried, depth 1",
		"the review of p1 asked for a person: devmap clones truncated by budget",
		"devmap impact reported 1 coverage gap(s)",
	}
	v := PRReviewVerdict{Recommendation: PRVerdictNoConcerns}
	c.decide(&v, true, PRReviewKindAgent, 1)
	want := []string{
		"the review of p1 asked for a person: devmap clones truncated by budget",
		"the review of p2 asked for a person: devmap impact reported 1 coverage gap(s)",
	}
	if v.Recommendation != PRVerdictNeedsReview || len(v.DecidedBy) != 3 || !slices.Equal(v.DecidedBy[1:], want) {
		t.Fatalf("verdict = %+v", v)
	}
	v = PRReviewVerdict{Recommendation: PRVerdictChangesRequired}
	if c.decide(&v, true, PRReviewKindAgent, 1); v.Recommendation != PRVerdictChangesRequired {
		t.Fatalf("the chain lowered a verdict: %+v", v)
	}
}

// A binary the earlier review named but did not show is named again: there is
// no reading of it to rest on.
func TestPRReviewChainDoesNotSkipAFileThatWasNeverShown(t *testing.T) {
	r := newChainRepo(t)
	r.push(t, "logo.bin", "\x00\x01\x02")
	prior, priorHead := priorOf(t, r.review(t, nil)), r.head
	r.pushB(t)
	res := r.review(t, prior)
	wantChained(t, res, priorHead, 1, 0)
	if !slices.Equal(res.FilesSkipped, []string{"a.go"}) || !slices.ContainsFunc(res.FilesOmitted, func(o PRFileOmission) bool { return o.Path == "logo.bin" }) {
		t.Fatalf("skipped %v, omitted %+v", res.FilesSkipped, res.FilesOmitted)
	}
}

// A file put back to what the base has is in no diff, so no reviewer would see
// that what it did for the unread files is gone. The same goes for a file the
// pull request added and then removed.
func TestPRReviewChainReadsEverythingWhenAChangeIsTakenBack(t *testing.T) {
	const guarded = "package main\n\n// B guards A.\nfunc B() int { return 9 }\n"
	for name, c := range map[string]struct{ add, undo func(*testing.T, *chainRepo) }{
		"reverted": {
			func(t *testing.T, r *chainRepo) { r.push(t, "b.go", guarded) },
			func(t *testing.T, r *chainRepo) {
				r.write(t, "b.go", "package main\n\n// B returns a number.\nfunc B() int { return 1 }\n")
			},
		},
		"added and removed": {
			func(t *testing.T, r *chainRepo) { r.push(t, "guard.go", guarded) },
			func(t *testing.T, r *chainRepo) {
				if err := os.Remove(filepath.Join(r.root, "guard.go")); err != nil {
					t.Fatal(err)
				}
			},
		},
		// Only the new name of a renamed file is in the change.
		"renamed": {
			func(t *testing.T, r *chainRepo) { r.pushB(t) },
			func(t *testing.T, r *chainRepo) { gitIn(t, r.root, "mv", "b.go", "d.go") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChainRepo(t)
			c.add(t, r)
			prior := priorOf(t, r.review(t, nil))
			c.undo(t, r)
			r.push(t, "c.go", "package main\n\n// C is new.\nfunc C() int { return 1 }\n")
			wantFull(t, r.review(t, prior), "the new diff does not name it")
			if prompt := promptOf(t, r.calls); !strings.Contains(prompt, "+func A() int { return 2 }") {
				t.Fatalf("a.go was not read again:\n%s", prompt)
			}
		})
	}
}

// An earlier review that was given and not used leaves the whole change to be
// read, and its open findings are in no record of this one. A triage pass reads
// for neither, so it cannot make the review clean or call it a full one.
func TestPRReviewChainRefusedOnATriagePassAsksForAPerson(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	r := newChainRepo(t)
	r.mod.noGateRigor = false
	r.reply = chainBlocker
	good := priorOf(t, r.review(t, nil))
	r.reply = chainClean
	r.pushB(t)
	r.mod.Deps.LappiTriage = &mockLappiTriager{}
	pass := func(p *PRReviewParams) { p.LappiMode = "" }

	if res := r.review(t, nil, pass); res.Verdict.Recommendation != PRVerdictNoConcerns || res.ReviewKind != PRReviewKindLappiTriage {
		t.Fatalf("with no earlier review the pass is not clean: %s %+v", res.ReviewKind, res.Verdict)
	}
	for _, c := range []struct {
		name, why string
		prior     func(*PRPriorReview)
		params    func(*PRReviewParams)
	}{
		{name: "depth", why: "a full one is due", prior: func(p *PRPriorReview) { p.Attestation.ChainDepth = maxPRReviewChainDepth }},
		{name: "merge base", why: "merge base", params: func(p *PRReviewParams) { p.BaseSHA = gitIn(t, r.root, "rev-parse", r.base+"^") }},
		{name: "unsigned", why: "review record", prior: func(p *PRPriorReview) { *p = PRPriorReview{} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			prior := *good
			if c.prior != nil {
				c.prior(&prior)
			}
			if c.name == "depth" {
				r.resign(t, &prior)
			}
			res := r.review(t, &prior, pass, func(p *PRReviewParams) {
				if c.params != nil {
					c.params(p)
				}
			})
			if len(*r.calls) != 0 || res.ReviewKind != PRReviewKindLappiTriage {
				t.Fatalf("not a triage pass: %s after %d call(s)", res.ReviewKind, len(*r.calls))
			}
			if res.Verdict.Recommendation != PRVerdictNeedsReview || res.ReviewRecord.Verdict == dc.VerdictPassed {
				t.Fatalf("verdict = %+v, record %s", res.Verdict, res.ReviewRecord.Verdict)
			}
			wantFull(t, res, c.why)
		})
	}
}
