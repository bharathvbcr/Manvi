package serve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// fakeBlastDevmap is a DevmapClient that also answers extended queries, the
// way *PooledDevmap does.
type fakeBlastDevmap struct {
	fakeDevmap
	data    string
	err     error
	mu      sync.Mutex // a review asks for its context parts together
	queries []devmapext.Query
	// byKind answers kinds other than blast; a kind with no answer fails,
	// the way a devmap without that subcommand does. Neighbors and diff_check
	// have answers of their own: the blast's direct callers, and no finding.
	byKind map[mapclient.QueryKind]string
	// callees is what else neighbors answers, and edgeIndex the index it does so
	// from when not the blast's.
	callees   []mapclient.Edge
	edgeIndex *mapclient.Status
	// diff is the answer to diff_check, diffErr its failure.
	diff    string
	diffErr error
	last    string // the last blast a wrapping fake answered with
}

// neighbors answers for the first symbol asked with the blast's direct callers.
func (f *fakeBlastDevmap) neighbors(blast string, q devmapext.Query) string {
	var doc struct {
		Impacted []struct {
			Path       string   `json:"file_path"`
			Name       string   `json:"qualified_name"`
			Distance   int      `json:"distance"`
			Confidence *float64 `json:"confidence"`
		} `json:"impacted"`
	}
	_ = json.Unmarshal([]byte(blast), &doc)
	edges := []mapclient.Edge{}
	for _, s := range doc.Impacted {
		if s.Distance == 1 {
			e := mapclient.Edge{SourceFile: s.Path, SourceSymbol: s.Name, TargetFile: extractPathFromSliceRef(q.Targets[0]), TargetSymbol: q.Targets[0], Kind: "Calls", Confidence: 1}
			if s.Confidence != nil {
				e.Confidence = *s.Confidence
			}
			edges = append(edges, e)
		}
	}
	raw, _ := json.Marshal(map[string]any{"neighbors": []any{map[string]any{"callers": map[string]any{"items": edges}, "callees": map[string]any{"items": append([]mapclient.Edge{}, f.callees...)}}}})
	return string(raw)
}

func (f *fakeBlastDevmap) diffCheck(blast string, q devmapext.Query) string {
	if f.diff != "" {
		return f.diff
	}
	var doc struct {
		Change string `json:"change"`
	}
	_ = json.Unmarshal([]byte(blast), &doc)
	_, head, _ := strings.Cut(doc.Change, "..")
	return diffCheckDoc(q.Since, head, "")
}

func (f *fakeBlastDevmap) Extended(_ context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	if f.err != nil {
		return mapclient.AdvancedResult{}, f.err
	}
	data := f.data
	if q.Kind != devmapext.QueryBlast {
		answer, ok := f.byKind[q.Kind]
		switch {
		case ok:
		case q.Kind == devmapext.QueryDiffCheck && f.diffErr != nil:
			return mapclient.AdvancedResult{}, f.diffErr
		case q.Kind == devmapext.QueryDiffCheck:
			answer, ok = f.diffCheck(cmp.Or(f.last, f.data), q), true
		case q.Kind == devmapext.QueryNeighbors:
			answer, ok = f.neighbors(cmp.Or(f.last, f.data), q), true
			if f.edgeIndex != nil {
				return mapclient.AdvancedResult{Data: json.RawMessage(answer), Index: f.edgeIndex}, nil
			}
		}
		if !ok {
			return mapclient.AdvancedResult{}, fmt.Errorf("fake devmap: no %s answer", q.Kind)
		}
		data = answer
	}
	return mapclient.AdvancedResult{Data: json.RawMessage(data), Index: &mapclient.Status{GenerationID: 7}}, nil
}

// blastQueries are the blast queries among everything asked.
func (f *fakeBlastDevmap) blastQueries() []devmapext.Query {
	var out []devmapext.Query
	for _, q := range f.queries {
		if q.Kind == devmapext.QueryBlast {
			out = append(out, q)
		}
	}
	return out
}

type blastSym struct {
	path, name string
	distance   int
}

type blastFixture struct {
	root, since, head string
	seeds, impacted   []blastSym
	impactConfidence  map[string]float64
	tests             []string
	complete          bool
	unattributed      int
}

func (b blastFixture) json(t *testing.T) string {
	t.Helper()
	sym := func(s blastSym, includeConfidence bool) map[string]any {
		qn := s.path + "::" + s.name
		m := map[string]any{"file_path": s.path, "qualified_name": qn, "distance": s.distance}
		if includeConfidence {
			conf := 0.95
			if c, ok := b.impactConfidence[qn]; ok {
				conf = c
			}
			m["confidence"] = conf
		}
		return m
	}
	seeds := []map[string]any{}
	for _, s := range b.seeds {
		seeds = append(seeds, sym(s, false))
	}
	impacted := []map[string]any{}
	for _, s := range b.impacted {
		impacted = append(impacted, sym(s, true))
	}
	tests := []map[string]any{}
	for i, p := range b.tests {
		tests = append(tests, map[string]any{"path": p, "distance": i})
	}
	unattributed := []map[string]any{}
	for i := 0; i < b.unattributed; i++ {
		unattributed = append(unattributed, map[string]any{"path": "x.go", "reason": map[string]any{"kind": "outside_every_symbol"}})
	}
	changed := []map[string]any{}
	for _, s := range b.seeds {
		changed = append(changed, map[string]any{"path": s.path, "status": map[string]any{"kind": "modified"}})
	}
	raw, err := json.Marshal(map[string]any{
		"change":        b.since + ".." + b.head,
		"complete":      b.complete,
		"changed_files": changed,
		"repository":    map[string]any{"root": b.root},
		"seeds":         seeds,
		"impacted":      impacted,
		"tests":         tests,
		"unattributed":  unattributed,
		"unavailable":   []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func reviewModuleWith(t *testing.T, devmap func(context.Context, string) DevmapClient) (*PRReviewModule, *[]recordedBedrockCall) {
	t.Helper()
	srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		return `{"summary":"ok","findings":[]}`
	})
	return &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return fakeBedrockProvider(srv)
		},
		AllowBuiltinRedaction: true,
		Devmap:                devmap,
	}, noGateRigor: true}, calls
}

func runReview(t *testing.T, mod *PRReviewModule, params PRReviewParams) PRReviewResult {
	t.Helper()
	params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}
	if params.EgressConsent == nil {
		params.EgressConsent = &PRReviewEgressConsent{Approved: true}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "r", Op: OpWorkReviewPR, Params: raw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("review not OK: %s", res.Summary)
	}
	return res
}

func promptOf(t *testing.T, calls *[]recordedBedrockCall) string {
	t.Helper()
	if calls == nil || len(*calls) == 0 {
		t.Fatal("no Bedrock calls recorded")
	}
	return (*calls)[0].Messages[0].Content[0].Text
}

func TestPRReviewDevMapBlastAddsImpactBeyondTheDiff(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: base, head: head1, complete: true,
		seeds:    []blastSym{{"a.go", "A", 0}},
		impacted: []blastSym{{"c.go", "UsesA", 1}, {"d.go", "Far", 2}},
		tests:    []string{"a_test.go"},
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})

	if bq := dm.blastQueries(); len(bq) != 1 || bq[0].Kind != devmapext.QueryBlast || bq[0].Since != base {
		t.Fatalf("blast queries = %+v, want one blast since %s", dm.queries, base)
	}
	imp := res.DevMapImpact
	if imp == nil || imp.Status != PRDevMapImpactUsed {
		t.Fatalf("devmap_impact = %+v, want status used", imp)
	}
	if imp.ChangedSymbols != (PRImpactCount{Shown: 1, Total: 1}) || imp.DirectCallers != (PRImpactCount{Shown: 1, Total: 1}) ||
		imp.DeeperImpacted != 1 || imp.AffectedTests != (PRImpactCount{Shown: 1, Total: 1}) || !imp.Complete || imp.GenerationID != 7 {
		t.Fatalf("devmap_impact counts = %+v", imp)
	}
	prompt := promptOf(t, calls)
	for _, want := range []string{"DevMap impact", "a.go::A", "c.go::UsesA", "outside this diff", "a_test.go", "1 further impacted symbol"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "d.go::Far") {
		t.Errorf("prompt lists a distance-2 symbol by name; only direct callers are listed")
	}
}

// DevMap indexes a component's CSS selectors as symbols. They name no code a
// reviewer can check, so they are not listed or counted as changed symbols.
func TestPRReviewDevMapLeavesStyleSelectorsOutOfChangedSymbols(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: base, head: head1, complete: true,
		seeds: []blastSym{
			{"Hub.svelte", "runDiscovery", 0},
			{"Hub.svelte", "[data-size]", 0},
			{"App.svelte", "#coach-palette", 0},
			{"Hub.svelte", ".card", 0},
		},
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})
	if got := res.DevMapImpact.ChangedSymbols; got != (PRImpactCount{Shown: 1, Total: 1}) {
		t.Errorf("changed symbols = %+v, want only runDiscovery counted", got)
	}
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "Hub.svelte::runDiscovery") {
		t.Errorf("prompt lacks the changed function:\n%s", prompt)
	}
	for _, sel := range []string{"[data-size]", "#coach-palette", "::.card"} {
		if strings.Contains(prompt, sel) {
			t.Errorf("prompt lists style selector %q as a changed symbol", sel)
		}
	}
}

func TestPRReviewDevMapBlastWidensIncrementalScopeToChangedCallers(t *testing.T) {
	repo, base, head1, head2 := makeTestGitRepo(t)
	// The delta since head1 is b.go. a.go is changed by the PR and calls B, so
	// it comes back into scope; z.go calls B too but the PR never touched it.
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: head1, head: head2, complete: true,
		seeds:    []blastSym{{"b.go", "B", 0}},
		impacted: []blastSym{{"a.go", "UsesB", 1}, {"z.go", "AlsoUsesB", 1}},
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head2, LastReviewedSHA: head1})

	// a.go did not change since head1, so the incremental range holds no diff
	// for it: a widened file must carry its change from the PR base, or the
	// reviewer is handed its name and nothing to review.
	assertWidenedDiffReachesPrompt(t, promptOf(t, calls))
	// The review's blast runs from the last reviewed head. DevCouncil's gate
	// judges the whole pull request, so it gets its own blast from the merge
	// base (here the base, the history being linear) rather than the delta's.
	if bq := dm.blastQueries(); len(bq) != 2 || bq[0].Since != head1 || bq[1].Since != base {
		t.Fatalf("blast queries = %+v, want since %s (review) then since %s (gate)", dm.queries, head1, base)
	}
	if !slices.Equal(res.FilesReviewed, []string{"a.go", "b.go"}) || len(res.FilesSkipped) != 0 {
		t.Fatalf("files_reviewed=%v files_skipped=%v, want [a.go b.go] and none", res.FilesReviewed, res.FilesSkipped)
	}
	if !slices.Equal(res.DevMapImpact.WidenedFiles, []string{"a.go"}) {
		t.Fatalf("widened_files = %v, want [a.go]", res.DevMapImpact.WidenedFiles)
	}
}

func TestPRReviewDevMapIndexAtAnotherHeadIsSkippedNotEmpty(t *testing.T) {
	repo, base, head1, head2 := makeTestGitRepo(t)
	// The index was built at head2; the review is of head1.
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: base, head: head2, complete: true,
		seeds: []blastSym{{"a.go", "A", 0}}, impacted: []blastSym{{"c.go", "UsesA", 1}},
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})

	if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactSkipped || !strings.Contains(res.DevMapImpact.Reason, head2[:12]) {
		t.Fatalf("devmap_impact = %+v, want skipped naming the indexed head", res.DevMapImpact)
	}
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "DevMap impact: not available") || strings.Contains(prompt, "c.go::UsesA") {
		t.Fatalf("a stale index must be reported as unavailable and contribute nothing:\n%s", prompt)
	}
}

func TestPRReviewDevMapIncompleteBlastIsReportedAsALowerBound(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: base, head: head1, complete: false, unattributed: 2,
		seeds: []blastSym{{"a.go", "A", 0}},
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})

	if res.DevMapImpact.Complete || res.DevMapImpact.Unattributed != 2 {
		t.Fatalf("devmap_impact = %+v, want complete=false unattributed=2", res.DevMapImpact)
	}
	if !strings.Contains(promptOf(t, calls), "INCOMPLETE") {
		t.Fatalf("prompt must say the impact list is incomplete")
	}
}

func TestPRReviewDevMapCapsDirectCallersAndCarriesTheTotal(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	var many []blastSym
	for i := 0; i < 100; i++ {
		many = append(many, blastSym{fmt.Sprintf("pkg%03d/c.go", i), "Caller", 1})
	}
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: base, head: head1, complete: true,
		seeds: []blastSym{{"a.go", "A", 0}}, impacted: many,
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})

	want := PRImpactCount{Shown: maxPRImpactDirectCallers, Total: 100}
	if res.DevMapImpact.DirectCallers != want {
		t.Fatalf("direct_callers = %+v, want %+v", res.DevMapImpact.DirectCallers, want)
	}
	prompt := promptOf(t, calls)
	if got := strings.Count(prompt, "::Caller"); got != maxPRImpactDirectCallers {
		t.Fatalf("prompt lists %d callers, want %d", got, maxPRImpactDirectCallers)
	}
	if !strings.Contains(prompt, fmt.Sprintf("%d of 100", maxPRImpactDirectCallers)) {
		t.Fatalf("prompt must say how many callers were left out")
	}
}

func TestPRReviewDevMapFailureDoesNotFailTheReview(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	dm := &fakeBlastDevmap{err: errors.New("no devmap index at this root")}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})

	if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactFailed || !strings.Contains(res.DevMapImpact.Reason, "no devmap index") {
		t.Fatalf("devmap_impact = %+v, want failed with the cause", res.DevMapImpact)
	}
	if !strings.Contains(promptOf(t, calls), "DevMap impact: not available") {
		t.Fatalf("reviewers must be told DevMap did not run")
	}
}

func TestPRReviewWithoutDevMapSaysSo(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	for name, devmap := range map[string]func(context.Context, string) DevmapClient{
		"no client configured":         nil,
		"client without blast support": func(context.Context, string) DevmapClient { return &fakeDevmap{} },
	} {
		t.Run(name, func(t *testing.T) {
			mod, _ := reviewModuleWith(t, devmap)
			res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})
			if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactNotConfigured {
				t.Fatalf("devmap_impact = %+v, want not_configured", res.DevMapImpact)
			}
		})
	}
}

func TestPRReviewCallerSlicesAndBlastBothWidenScope(t *testing.T) {
	repo, base, head1, head2 := makeTestGitRepo(t)
	dm := &fakeBlastDevmap{data: blastFixture{
		root: repo, since: head1, head: head2, complete: true,
		seeds: []blastSym{{"b.go", "B", 0}},
	}.json(t)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{
		CheckoutPath: repo, BaseSHA: base, HeadSHA: head2, LastReviewedSHA: head1,
		DevMapSlices: []PRDevMapSlice{{Path: "b.go", Callers: []string{"a.go::UsesB"}}},
	})

	// The caller's slice still widens scope; blast found nothing to add.
	if !slices.Equal(res.FilesReviewed, []string{"a.go", "b.go"}) || len(res.DevMapImpact.WidenedFiles) != 0 {
		t.Fatalf("files_reviewed=%v widened=%v", res.FilesReviewed, res.DevMapImpact.WidenedFiles)
	}
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "DevMap call-graph slices") || !strings.Contains(prompt, "DevMap impact") {
		t.Fatalf("prompt must carry both the caller's slices and the blast summary:\n%s", prompt)
	}
	assertWidenedDiffReachesPrompt(t, prompt)
}

// assertWidenedDiffReachesPrompt checks that a.go, unchanged since head1 but
// changed by the PR (return 1 -> return 10), reaches the reviewer as a diff
// against the PR base, in its own labelled block after the delta.
func assertWidenedDiffReachesPrompt(t *testing.T, prompt string) {
	t.Helper()
	delta := strings.Index(prompt, "+func B() int { return 20 }")
	widened := strings.Index(prompt, prWidenedDiffHeading)
	change := strings.Index(prompt, "+func A() int { return 10 }")
	if delta < 0 || widened < 0 || change < 0 || delta >= widened || widened >= change {
		t.Fatalf("prompt must hold the delta diff, then the widened files' PR diff (delta=%d heading=%d change=%d):\n%s", delta, widened, change, prompt)
	}
}

// Against the real capture, every count is qualified by the depth blast was
// asked for, so "1 test" cannot be read as "the only test".
func TestPRReviewDevMapImpactFromARealCaptureCarriesItsDepth(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "pr_review_blast_capture.json"))
	if err != nil {
		t.Fatal(err)
	}
	dm := &fakeBlastDevmap{data: string(raw)}
	mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
	root := "/work/DevCouncil"
	view := mod.devmapImpactRunner(root, "bb6632834d46635f76b333bf6b680f57f344f589", false)(context.Background(), "e5eff6852c3df8e243bd74e851554dadcde5d03f")

	if len(dm.blastQueries()) != 1 || dm.queries[0].Depth != prImpactBlastDepth {
		t.Fatalf("blast queries = %+v, want depth %d", dm.queries, prImpactBlastDepth)
	}
	r := view.report
	if r.Status != PRDevMapImpactUsed || r.Depth != prImpactBlastDepth || !r.Complete {
		t.Fatalf("report = %+v", r)
	}
	if r.ChangedSymbols != (PRImpactCount{7, 7}) || r.DirectCallers != (PRImpactCount{5, 5}) || r.DeeperImpacted != 23 || r.AffectedTests != (PRImpactCount{2, 2}) {
		t.Fatalf("counts = %+v", r)
	}
	var b strings.Builder
	writePRImpactSection(&b, view, nil)
	if !strings.Contains(b.String(), fmt.Sprintf("within %d call level(s)", prImpactBlastDepth)) {
		t.Fatalf("impact section must state its depth bound:\n%s", b.String())
	}
}

// The parser reads a real `devmap blast --json` capture: the PR Gate branch,
// e5eff6852..bb6632834, 7 changed symbols, 28 impacted (5 at distance 1).
func TestParsePRBlastReadsARealCapture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "pr_review_blast_capture.json"))
	if err != nil {
		t.Fatal(err)
	}
	rep, root, err := parsePRBlast(raw)
	if err != nil {
		t.Fatalf("parsePRBlast: %v", err)
	}
	if root != "/work/DevCouncil" {
		t.Fatalf("repository root = %q", root)
	}
	if !rep.Complete || len(rep.Seeds) != 7 || len(rep.Impacted) != 28 || len(rep.Tests) != 2 {
		t.Fatalf("parsed complete=%v seeds=%d impacted=%d tests=%d", rep.Complete, len(rep.Seeds), len(rep.Impacted), len(rep.Tests))
	}
	direct := 0
	for _, s := range rep.Impacted {
		if s.Distance == 1 {
			direct++
		}
	}
	if direct != 5 {
		t.Fatalf("distance-1 impacted = %d, want 5", direct)
	}
	if _, head, ok := strings.Cut(rep.Change, ".."); !ok || head != "bb6632834d46635f76b333bf6b680f57f344f589" {
		t.Fatalf("change = %q", rep.Change)
	}
}

func TestPRReviewDevMapBenignNonSymbolKindCompleteness(t *testing.T) {
	makeBlastJSON := func(root, since, head string, complete bool, seeds []blastSym, unattributed []map[string]any, unavailable []map[string]any) string {
		t.Helper()
		seedList := make([]map[string]any, 0, len(seeds))
		changed := make([]map[string]any, 0, len(seeds))
		for _, s := range seeds {
			seedList = append(seedList, map[string]any{
				"file_path":      s.path,
				"qualified_name": s.path + "::" + s.name,
				"distance":       s.distance,
			})
			changed = append(changed, map[string]any{
				"path":   s.path,
				"status": map[string]any{"kind": "modified"},
			})
		}
		if unattributed == nil {
			unattributed = []map[string]any{}
		}
		if unavailable == nil {
			unavailable = []map[string]any{}
		}
		raw, err := json.Marshal(map[string]any{
			"change":        since + ".." + head,
			"complete":      complete,
			"changed_files": changed,
			"repository":    map[string]any{"root": root},
			"seeds":         seedList,
			"impacted":      []any{},
			"tests":         []any{},
			"unattributed":  unattributed,
			"unavailable":   unavailable,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	cases := []struct {
		name             string
		complete         bool
		seeds            []blastSym
		unattributed     []map[string]any
		unavailable      []map[string]any
		wantComplete     bool
		wantUnattributed int
	}{
		{
			name:     "whitespace_is_complete",
			complete: true,
			seeds:    []blastSym{{"a.go", "A", 0}},
			unattributed: []map[string]any{
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "whitespace"}},
			},
			wantComplete:     true,
			wantUnattributed: 0,
		},
		{
			name:     "comment_is_complete",
			complete: true,
			seeds:    []blastSym{{"a.go", "A", 0}},
			unattributed: []map[string]any{
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "comment"}},
			},
			wantComplete:     true,
			wantUnattributed: 0,
		},
		{
			name:     "seeded_import_is_complete",
			complete: true,
			seeds:    []blastSym{{"a.go", "A", 0}},
			unattributed: []map[string]any{
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "import"}},
			},
			wantComplete:     true,
			wantUnattributed: 0,
		},
		{
			name:     "unseeded_import_is_incomplete",
			complete: true,
			seeds:    nil,
			unattributed: []map[string]any{
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "import"}},
			},
			wantComplete:     false,
			wantUnattributed: 1,
		},
		{
			name:     "unknown_non_symbol_kind_is_incomplete",
			complete: true,
			seeds:    []blastSym{{"a.go", "A", 0}},
			unattributed: []map[string]any{
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "future_kind"}},
			},
			wantComplete:     false,
			wantUnattributed: 1,
		},
		{
			name:     "mixed_benign_and_non_benign_counts_only_non_benign",
			complete: false,
			seeds:    []blastSym{{"a.go", "A", 0}},
			unattributed: []map[string]any{
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "whitespace"}},
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "comment"}},
				{"path": "a.go", "reason": map[string]any{"kind": "outside_every_symbol", "non_symbol_kind": "import"}},
				{"path": "b.go", "reason": map[string]any{"kind": "outside_every_symbol"}},
			},
			unavailable: []map[string]any{
				{"kind": "change_unattributed", "lines": 2, "ranges": 1},
			},
			wantComplete:     false,
			wantUnattributed: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, base, head1, _ := makeTestGitRepo(t)
			dm := &fakeBlastDevmap{data: makeBlastJSON(repo, base, head1, tc.complete, tc.seeds, tc.unattributed, tc.unavailable)}
			mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

			res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})
			if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactUsed {
				t.Fatalf("devmap_impact = %+v, want status used", res.DevMapImpact)
			}
			if res.DevMapImpact.Complete != tc.wantComplete || res.DevMapImpact.Unattributed != tc.wantUnattributed {
				t.Fatalf("devmap_impact = %+v, want complete=%t unattributed=%d", res.DevMapImpact, tc.wantComplete, tc.wantUnattributed)
			}
			prompt := promptOf(t, calls)
			if tc.wantComplete {
				if strings.Contains(prompt, "INCOMPLETE") {
					t.Errorf("prompt unexpectedly marked complete blast as INCOMPLETE:\n%s", prompt)
				}
			} else {
				if !strings.Contains(prompt, "INCOMPLETE") {
					t.Errorf("prompt must mark incomplete blast as INCOMPLETE:\n%s", prompt)
				}
			}
		})
	}
}

func TestPRReviewDevMapBlastFiltersSecretPathsEndToEnd(t *testing.T) {
	repo, base, head1, _ := makeTestGitRepo(t)
	raw, err := json.Marshal(map[string]any{
		"change":        base + ".." + head1,
		"complete":      true,
		"changed_files": []any{map[string]any{"path": "a.go", "status": map[string]any{"kind": "modified"}}},
		"repository":    map[string]any{"root": repo},
		"seeds": []map[string]any{
			{"file_path": "a.go", "qualified_name": "a.go::A", "distance": 0},
			{"file_path": ".env", "qualified_name": ".env::SECRET_SEED", "distance": 0},
		},
		"impacted": []map[string]any{
			{"file_path": "c.go", "qualified_name": "c.go::UsesA", "distance": 1, "confidence": 0.95},
			{"file_path": "deploy/id_rsa", "qualified_name": "deploy/id_rsa::SecretCaller", "distance": 1, "confidence": 0.95},
		},
		"files": []map[string]any{
			{"path": "c.go", "nearest_distance": 1},
			{"path": ".env", "nearest_distance": 1},
		},
		"tests": []map[string]any{
			{"path": "a_test.go", "distance": 1},
			{"path": "certs/secret.pem", "distance": 1},
		},
		"unattributed": []any{},
		"unavailable":  []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	dm := &fakeBlastDevmap{data: string(raw)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })

	res := runReview(t, mod, PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head1})
	imp := res.DevMapImpact
	if imp == nil || imp.Status != PRDevMapImpactUsed {
		t.Fatalf("devmap_impact = %+v, want status used", imp)
	}
	if imp.Complete {
		t.Errorf("devmap_impact.Complete = true, want false when secret blast entries are withheld")
	}
	if imp.CompletenessEnvelope == nil || !slices.Contains(imp.CompletenessEnvelope.DegradedReasons, "blast_secret_path_skipped") {
		t.Errorf("CompletenessEnvelope = %+v, want blast_secret_path_skipped", imp.CompletenessEnvelope)
	}
	if imp.ChangedSymbols != (PRImpactCount{Shown: 1, Total: 1}) ||
		imp.DirectCallers != (PRImpactCount{Shown: 1, Total: 1}) ||
		imp.AffectedTests != (PRImpactCount{Shown: 1, Total: 1}) {
		t.Errorf("devmap_impact counts = %+v, want 1/1 for changed, callers, and tests", imp)
	}
	prompt := promptOf(t, calls)
	for _, leak := range []string{"SECRET_SEED", "SecretCaller", "deploy/id_rsa", "certs/secret.pem", ".env"} {
		if strings.Contains(prompt, leak) {
			t.Errorf("reviewer prompt leaked secret blast entry %q:\n%s", leak, prompt)
		}
	}
	for _, want := range []string{"a.go::A", "c.go::UsesA", "a_test.go", "INCOMPLETE"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, prompt)
		}
	}
}
