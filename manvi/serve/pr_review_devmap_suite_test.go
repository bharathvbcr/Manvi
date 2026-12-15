package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// fakeFullPRDevmap implements DevmapClient, prReviewBlaster, prReviewDepsClient,
// prReviewDeadClient, and prReviewIndexRefresher for testing the full DevMap
// query suite and per-worktree refresh behavior.
type fakeFullPRDevmap struct {
	fakeBlastDevmap
	// blastSeq, if non-empty, serves successive blast responses (e.g. stale
	// head on first call, refreshed head on second call).
	blastSeq   []string
	blastIdx   int
	indexBySeq []*mapclient.Status

	depsByFile map[string]mapclient.Result[mapclient.Edge]
	depsErr    error

	deadRes mapclient.DeadResult
	deadErr error

	advByKind map[mapclient.QueryKind]mapclient.AdvancedResult
	advErr    error

	seedCalls          []mapclient.SeedOptions
	buildSeedFromCalls []string
	buildCalls         int
	seedErr            error
	buildSeedFromErr   error
	buildErr           error
}

func (f *fakeFullPRDevmap) Extended(ctx context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	if q.Kind == devmapext.QueryBlast && len(f.blastSeq) > 0 {
		f.queries = append(f.queries, q)
		idx := f.blastIdx
		if idx >= len(f.blastSeq) {
			idx = len(f.blastSeq) - 1
		}
		f.blastIdx++
		status := &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7}
		if idx < len(f.indexBySeq) && f.indexBySeq[idx] != nil {
			status = f.indexBySeq[idx]
		}
		return mapclient.AdvancedResult{Data: json.RawMessage(f.blastSeq[idx]), Index: status}, nil
	}
	res, err := f.fakeBlastDevmap.Extended(ctx, q)
	if err == nil && res.Index != nil && res.Index.DBPath == "" {
		res.Index.DBPath = "/tmp/wt/.devmap/devmap.sqlite"
	}
	return res, err
}

func (f *fakeFullPRDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	if f.advErr != nil {
		return mapclient.AdvancedResult{}, f.advErr
	}
	if res, ok := f.advByKind[q.Kind]; ok {
		return res, nil
	}
	return mapclient.AdvancedResult{}, errors.New("fake devmap: no advanced answer")
}

func (f *fakeFullPRDevmap) Deps(_ context.Context, file string) (mapclient.Result[mapclient.Edge], error) {
	if f.depsErr != nil {
		return mapclient.Result[mapclient.Edge]{}, f.depsErr
	}
	if res, ok := f.depsByFile[file]; ok {
		return res, nil
	}
	return mapclient.Result[mapclient.Edge]{
		Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7},
	}, nil
}

func (f *fakeFullPRDevmap) Dead(_ context.Context) (mapclient.DeadResult, error) {
	if f.deadErr != nil {
		return mapclient.DeadResult{}, f.deadErr
	}
	return f.deadRes, nil
}

func (f *fakeFullPRDevmap) Seed(_ context.Context, opts mapclient.SeedOptions) (*mapclient.SeedReport, error) {
	f.seedCalls = append(f.seedCalls, opts)
	if f.seedErr != nil {
		return nil, f.seedErr
	}
	return &mapclient.SeedReport{Mode: "cow", Method: "reflink"}, nil
}

func (f *fakeFullPRDevmap) BuildSeedFrom(_ context.Context, seedFrom string, _ time.Duration) (*mapclient.BuildReport, error) {
	f.buildSeedFromCalls = append(f.buildSeedFromCalls, seedFrom)
	if f.buildSeedFromErr != nil {
		return nil, f.buildSeedFromErr
	}
	return &mapclient.BuildReport{}, nil
}

func (f *fakeFullPRDevmap) Build(_ context.Context, _ time.Duration) (*mapclient.BuildReport, error) {
	f.buildCalls++
	if f.buildErr != nil {
		return nil, f.buildErr
	}
	return &mapclient.BuildReport{}, nil
}

func TestPRReviewDevMapStaleHeadAutoRefreshesPerWorktree(t *testing.T) {
	root, base, head, _ := cloneRepo(t)
	staleBlast := blastFixture{root: root, since: base, head: base, complete: true, seeds: []blastSym{{"a.go", "Clamp", 0}}}.json(t)
	freshBlast := blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "Clamp", 0}}}.json(t)

	dm := &fakeFullPRDevmap{
		blastSeq: []string{staleBlast, freshBlast},
		indexBySeq: []*mapclient.Status{
			{DBPath: root + "/.devmap/devmap.sqlite", GenerationID: 6},
			{DBPath: root + "/.devmap/devmap.sqlite", GenerationID: 7},
		},
	}
	mod, _ := reviewModuleWith(t, func(string) DevmapClient { return dm })
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactUsed || !res.DevMapImpact.Refreshed {
		t.Fatalf("expected refreshed used impact, got %+v", res.DevMapImpact)
	}
	if dm.buildCalls != 1 {
		t.Fatalf("expected 1 Build call on standalone checkout, got %d", dm.buildCalls)
	}
}

func TestPRReviewDevMapCallerConfidenceAndDirectCalleesSnapshotVerified(t *testing.T) {
	root, base, head, _ := cloneRepo(t)
	snap := &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7}
	blast := blastFixture{
		root:     root,
		since:    base,
		head:     head,
		complete: true,
		seeds:    []blastSym{{"a.go", "Clamp", 0}},
		impacted: []blastSym{
			{"b.go", "HighCaller", 1},
			{"c.go", "LowCaller", 1},
		},
		impactConfidence: map[string]float64{
			"b.go::HighCaller": 0.92,
			"c.go::LowCaller":  0.45,
		},
	}.json(t)

	dm := &fakeFullPRDevmap{
		blastSeq:   []string{blast},
		indexBySeq: []*mapclient.Status{snap},
		depsByFile: map[string]mapclient.Result[mapclient.Edge]{
			"a.go": {
				Items: []mapclient.Edge{{
					SourceFile:   "a.go",
					SourceSymbol: "a.go::Clamp",
					TargetFile:   "math.go",
					TargetSymbol: "math.go::Min",
					Kind:         "Calls",
					Confidence:   0.98,
				}},
				Index: snap,
			},
		},
	}
	mod, calls := reviewModuleWith(t, func(string) DevmapClient { return dm })
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	imp := res.DevMapImpact
	if imp == nil || imp.Status != PRDevMapImpactUsed {
		t.Fatalf("impact = %+v", imp)
	}
	if imp.LowConfidenceCallers != 1 {
		t.Errorf("LowConfidenceCallers = %d, want 1", imp.LowConfidenceCallers)
	}
	if imp.DirectCallees == nil || *imp.DirectCallees != (PRImpactCount{Shown: 1, Total: 1}) {
		t.Errorf("DirectCallees = %+v, want {1 1}", imp.DirectCallees)
	}
	if len(imp.CoverageGaps) == 0 {
		t.Errorf("expected low-confidence coverage gap, got none")
	}
	prompt := promptOf(t, calls)
	for _, want := range []string{"[confidence 0.92]", "[low confidence 0.45]", "Direct callees of the changed symbols", "math.go::Min", "Coverage gaps in DevMap impact"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}

	// Mismatched snapshot on Deps must discard callees and record a coverage gap.
	dmMismatch := &fakeFullPRDevmap{
		blastSeq:   []string{blast},
		indexBySeq: []*mapclient.Status{snap},
		depsByFile: map[string]mapclient.Result[mapclient.Edge]{
			"a.go": {
				Items: []mapclient.Edge{{SourceFile: "a.go", SourceSymbol: "a.go::Clamp", TargetSymbol: "stale.go::Old", Kind: "Calls", Confidence: 0.9}},
				Index: &mapclient.Status{DBPath: snap.DBPath, GenerationID: 999},
			},
		},
	}
	mod2, calls2 := reviewModuleWith(t, func(string) DevmapClient { return dmMismatch })
	res2 := runReview(t, mod2, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if res2.DevMapImpact.DirectCallees != nil && res2.DevMapImpact.DirectCallees.Total != 0 {
		t.Errorf("mismatched snapshot callees must be discarded, got %+v", res2.DevMapImpact.DirectCallees)
	}
	if strings.Contains(promptOf(t, calls2), "stale.go::Old") {
		t.Errorf("mismatched snapshot callee leaked into prompt")
	}
}

func TestPRReviewContextSuiteTracesDeadSuspectsAndCoverageHonesty(t *testing.T) {
	root, base, head, _ := cloneRepo(t)
	snap := &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7}
	blast := blastFixture{
		root:     root,
		since:    base,
		head:     head,
		complete: true,
		seeds: []blastSym{
			{"a.go", "Clamp", 0},
			{"a.go", "Helper", 0},
		},
	}.json(t)

	// Clones returns empty items BUT has hidden=2, truncated=true, walk_incomplete="budget_cap".
	clonesTruncated := `{"groups":{"hidden":2,"truncated":true,"walk_incomplete":"budget_cap","items":[]}}`
	suspectsJSON := `{"symptom":"a.go::Clamp","complete":false,"unavailable":[{"kind":"history_capped"}],"suspects":[{"commit":"abc1234","author":"alice","evidence":"edit","score":100,"nearest_distance":1,"touched":[{"qualified_name":"a.go::Clamp"}]}]}`
	traceJSON := `{"items":[{"source_file":"a.go","source_symbol":"a.go::Clamp","target_file":"a.go","target_symbol":"a.go::Helper","edge_kind":"Calls","confidence":0.95}],"hidden":1,"truncated":true,"walk_incomplete":"depth_cap"}`

	dm := &fakeFullPRDevmap{
		blastSeq:   []string{blast},
		indexBySeq: []*mapclient.Status{snap},
		fakeBlastDevmap: fakeBlastDevmap{
			byKind: map[mapclient.QueryKind]string{
				devmapext.QueryClones:   clonesTruncated,
				devmapext.QuerySuspects: suspectsJSON,
			},
		},
		advByKind: map[mapclient.QueryKind]mapclient.AdvancedResult{
			mapclient.QueryTrace: {Data: json.RawMessage(traceJSON), Index: snap},
		},
		deadRes: mapclient.DeadResult{
			Result: mapclient.Result[mapclient.DeadSymbol]{
				Items: []mapclient.DeadSymbol{
					{FilePath: "a.go", Name: "unusedHelper", Confidence: 0.9},
					{FilePath: ".env", Name: "SECRET_KEY", Confidence: 0.9},
					{FilePath: "untouched.go", Name: "otherDead", Confidence: 0.9},
				},
				Hidden: 3,
			},
			Index: snap,
		},
	}

	mod, calls := reviewModuleWith(t, func(string) DevmapClient { return dm })
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	c := res.DevMapContext
	if c == nil {
		t.Fatal("expected DevMapContext")
	}
	if !c.Clones.Truncated || c.Clones.Hidden != 2 || c.Clones.WalkIncomplete != "budget_cap" || len(c.Clones.CoverageGaps) == 0 {
		t.Errorf("clones coverage honesty missing: %+v", c.Clones)
	}
	if c.Traces == nil || c.Traces.Status != PRDevMapImpactUsed || c.Traces.Items.Shown != 1 || !c.Traces.Truncated || c.Traces.Hidden != 1 {
		t.Errorf("traces = %+v", c.Traces)
	}
	if c.Dead == nil || c.Dead.Status != PRDevMapImpactUsed || c.Dead.Items.Shown != 1 || c.Dead.Hidden != 3 {
		t.Errorf("dead = %+v", c.Dead)
	}
	if c.Suspects == nil || c.Suspects.Status != PRDevMapImpactUsed || c.Suspects.Items.Shown != 1 || len(c.Suspects.CoverageGaps) == 0 {
		t.Errorf("suspects = %+v", c.Suspects)
	}

	prompt := promptOf(t, calls)
	for _, want := range []string{
		"Coverage gap in DevMap clones",
		"Call-graph traces between changed symbols",
		"a.go::Clamp -> a.go::Helper",
		"Newly orphaned / uncalled symbols in PR-touched files",
		"a.go::unusedHelper",
		"Recent commit suspects near changed symbols",
		"abc1234 by alice",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, forbidden := range []string{"SECRET_KEY", "otherDead"} {
		if strings.Contains(prompt, forbidden) {
			t.Errorf("prompt leaked forbidden dead symbol %q", forbidden)
		}
	}
}

func TestFitPRReviewDeterministicSheddingOrderAndCoverageGaps(t *testing.T) {
	// Verify the exact shedding helpers drop in order and record coverage gaps:
	// skeletons -> suspects -> dead -> traces -> clones -> slices.
	view := prContextView{
		report: PRDevMapContext{
			Clones:    PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}},
			Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}},
			Traces:    &PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}},
			Dead:      &PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}},
			Suspects:  &PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}},
			Slices:    &PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}},
		},
		clones:    []prCloneGroup{{changed: "a.go::F"}},
		skeletons: []prSkeleton{{path: "b.go", lines: []string{"func B()"}}},
		traces:    []prTracePath{{from: "a.go::F", to: "a.go::G"}},
		dead:      []prDeadItem{{file: "a.go", name: "unused"}},
		suspects:  []prSuspectItem{{commit: "abc1234"}},
	}
	scope := prDiffScope{Slices: []PRDevMapSlice{{Path: "a.go", Snippet: "slice"}}}

	v1 := view.withoutSkeletons()
	if v1.report.Skeletons.Status != PRDevMapImpactSkipped || len(v1.report.Skeletons.CoverageGaps) == 0 {
		t.Fatalf("skeletons not marked as budget coverage gap: %+v", v1.report.Skeletons)
	}
	v2 := v1.withoutSuspects()
	if v2.report.Suspects.Status != PRDevMapImpactSkipped || len(v2.report.Suspects.CoverageGaps) == 0 {
		t.Fatalf("suspects not marked as budget coverage gap: %+v", v2.report.Suspects)
	}
	v3 := v2.withoutDead()
	if v3.report.Dead.Status != PRDevMapImpactSkipped || len(v3.report.Dead.CoverageGaps) == 0 {
		t.Fatalf("dead not marked as budget coverage gap: %+v", v3.report.Dead)
	}
	v4 := v3.withoutTraces()
	if v4.report.Traces.Status != PRDevMapImpactSkipped || len(v4.report.Traces.CoverageGaps) == 0 {
		t.Fatalf("traces not marked as budget coverage gap: %+v", v4.report.Traces)
	}
	v5 := v4.withoutClones()
	if v5.report.Clones.Status != PRDevMapImpactSkipped || len(v5.report.Clones.CoverageGaps) == 0 {
		t.Fatalf("clones not marked as budget coverage gap: %+v", v5.report.Clones)
	}
	s6, v6 := withoutSlices(scope, v5)
	if len(s6.Slices) != 0 || v6.report.Slices.Status != PRDevMapImpactSkipped || len(v6.report.Slices.CoverageGaps) == 0 {
		t.Fatalf("slices not marked as budget coverage gap: %+v", v6.report.Slices)
	}
}

func TestVerifyAutoFixWorktreeUsesDevMapPreview(t *testing.T) {
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wtDir, "a.go"), []byte("package main\nfunc Foo() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeMod := func(previewJSON string) *PRReviewModule {
		dm := &fakeBlastDevmap{
			byKind: map[mapclient.QueryKind]string{
				devmapext.QueryPreview: previewJSON,
			},
		}
		return &PRReviewModule{Deps: PRReviewDeps{
			NewVerifier: func(root, bin, cov string) (devcouncil.PathChecker, error) {
				return &fakeAutoFixChecker{verdict: devcouncil.VerdictPassed}, nil
			},
			Devmap: func(string) DevmapClient { return dm },
		}}
	}

	// 1. Clean preview passes.
	clean := `{"file_path":"a.go","parse_status":"Clean","delta_available":true,"file_is_indexed":true,"compared_against":"disk","symbols":[],"broken_callers":{"items":[],"hidden":0,"truncated":false}}`
	summary, err := makeMod(clean).verifyAutoFixWorktree(context.Background(), wtDir, []string{"a.go"})
	if err != nil {
		t.Fatalf("expected clean preview to pass, got err=%v summary=%q", err, summary)
	}
	if !strings.Contains(summary, "devmap_preview:passed") {
		t.Errorf("summary = %q, want devmap_preview:passed", summary)
	}

	// 2. Broken call edge rejects patch.
	broken := `{"file_path":"a.go","parse_status":"Clean","delta_available":true,"file_is_indexed":true,"compared_against":"disk","symbols":[],"broken_callers":{"items":[{"target_symbol":"a.go::Foo","caller_file":"b.go","caller_symbol":"b.go::Bar","confidence":0.95}],"hidden":0,"truncated":false}}`
	summary, err = makeMod(broken).verifyAutoFixWorktree(context.Background(), wtDir, []string{"a.go"})
	if err == nil || !strings.Contains(err.Error(), "broken call edge") || !strings.Contains(summary, "devmap_preview:broken_callers=1") {
		t.Fatalf("expected broken caller rejection, got err=%v summary=%q", err, summary)
	}

	// 3. Unavailable delta rejects patch.
	unavail := `{"file_path":"a.go","parse_status":"Failed","delta_available":false,"file_is_indexed":true,"compared_against":"disk","symbols":[],"broken_callers":{"items":[],"hidden":0,"truncated":false}}`
	summary, err = makeMod(unavail).verifyAutoFixWorktree(context.Background(), wtDir, []string{"a.go"})
	if err == nil || !strings.Contains(err.Error(), "delta unavailable") || !strings.Contains(summary, "devmap_preview:delta_unavailable") {
		t.Fatalf("expected delta unavailable rejection, got err=%v summary=%q", err, summary)
	}
}
