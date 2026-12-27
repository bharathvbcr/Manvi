package serve

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

func TestFormatPRReviewDevmapResultPropagatesPayloadCompleteness(t *testing.T) {
	fresh := &mapclient.Status{GenerationID: 9, IsFresh: true}
	cases := []struct {
		name       string
		payload    string
		wantNotice string
	}{
		{
			name:       "complete_false",
			payload:    `{"complete":false,"items":[]}`,
			wantNotice: "complete=false",
		},
		{
			name:       "unavailable_list",
			payload:    `{"complete":true,"unavailable":[{"kind":"impact_incomplete","depth":3,"reached":200}]}`,
			wantNotice: "impact_incomplete",
		},
		{
			name:       "truncated_true",
			payload:    `{"truncated":true,"items":[]}`,
			wantNotice: "truncated",
		},
		{
			name:       "nested_walk_incomplete",
			payload:    `{"groups":{"walk_incomplete":"budget_capped","items":[]}}`,
			wantNotice: "budget_capped",
		},
		{
			name:       "resolution_unavailable_object",
			payload:    `{"resolution":{"Unavailable":{"reason":"index rebuilding"}},"items":[]}`,
			wantNotice: "index rebuilding",
		},
		{
			name:       "resolution_unavailable_string",
			payload:    `{"resolution":"Unavailable","items":[]}`,
			wantNotice: "resolution unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := formatPRReviewDevmapResult(
				context.Background(),
				toolReviewDevmapOutline,
				mapclient.AdvancedResult{Data: json.RawMessage(tc.payload), Index: fresh},
				"", "", "", nil, nil,
			)
			if res.IsError {
				t.Fatalf("unexpected error result: %s", res.Text)
			}
			var env prReviewDevmapEnvelope
			if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
				t.Fatalf("unmarshal envelope: %v (raw=%s)", err, res.Text)
			}
			if !env.AnswerIsPartial {
				t.Errorf("expected AnswerIsPartial=true, got false (envelope=%+v)", env)
			}
			if !strings.Contains(env.IndexNotice, tc.wantNotice) {
				t.Errorf("IndexNotice = %q, want substring %q", env.IndexNotice, tc.wantNotice)
			}
		})
	}

	t.Run("clean_complete_payload_stays_non_partial", func(t *testing.T) {
		res := formatPRReviewDevmapResult(
			context.Background(),
			toolReviewDevmapOutline,
			mapclient.AdvancedResult{Data: json.RawMessage(`{"complete":true,"truncated":false,"resolution":"Available","items":[]}`), Index: fresh},
			"", "", "", nil, nil,
		)
		var env prReviewDevmapEnvelope
		if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if env.AnswerIsPartial || env.IndexNotice != "" {
			t.Errorf("clean payload should not be partial: %+v", env)
		}
	})
}

func TestPRSkeletonsPresenceAndResolutionCoverageGaps(t *testing.T) {
	status := &mapclient.Status{DBPath: "/tmp/idx.sqlite", GenerationID: 7, IsFresh: true}
	dm := &fakeSkeletonByFileDevmap{
		status: status,
		byFile: map[string]string{
			"missing.go": `{"presence":"not_in_index","resolution":"Available","items":[]}`,
			"unavail.go": `{"presence":"indexed","resolution":{"Unavailable":{"reason":"extractor offline"}},"items":[]}`,
			"empty.go":   `{"presence":"empty","resolution":"Available","items":[]}`,
			"normal.go":  `{"presence":"indexed","resolution":"Available","items":[{"kind":"Function","qualified_name":"normal.go::Run","start_line":1,"end_line":5}]}`,
		},
	}
	omitted := []PRFileOmission{
		{Path: "missing.go", Reason: PROmitBudget},
		{Path: "unavail.go", Reason: PROmitBudget},
		{Path: "empty.go", Reason: PROmitBudget},
		{Path: "normal.go", Reason: PROmitBudget},
	}
	part, skeletons := prSkeletons(context.Background(), dm, status, omitted)
	if part.Status != PRDevMapImpactUsed {
		t.Fatalf("status = %s (%s), want used", part.Status, part.Reason)
	}
	if len(skeletons) != 4 {
		t.Fatalf("skeletons = %+v, want 4", skeletons)
	}
	gapsJoined := strings.Join(part.CoverageGaps, "\n")
	if !strings.Contains(gapsJoined, "missing.go: file not in index") {
		t.Errorf("expected NotInIndex coverage gap, got %v", part.CoverageGaps)
	}
	if !strings.Contains(gapsJoined, "unavail.go: skeleton resolution unavailable (extractor offline)") {
		t.Errorf("expected Unavailable resolution coverage gap, got %v", part.CoverageGaps)
	}
	if strings.Contains(gapsJoined, "empty.go") {
		t.Errorf("empty indexed file should not add a coverage gap, got %v", part.CoverageGaps)
	}

	var b strings.Builder
	writePRContextSections(&b, prContextView{
		report:    PRDevMapContext{Skeletons: part},
		skeletons: skeletons,
	})
	rendered := b.String()
	for _, want := range []string{
		"missing.go:\n  [not in index; outline unavailable]",
		"unavail.go:\n  [resolution unavailable: extractor offline]",
		"empty.go:\n  [indexed, no definitions]",
		"normal.go:\n  function normal.go::Run (lines 1-5)",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered skeleton section missing %q:\n%s", want, rendered)
		}
	}
}

type fakeSkeletonByFileDevmap struct {
	fakeDevmap
	status *mapclient.Status
	byFile map[string]string
}

func (f *fakeSkeletonByFileDevmap) Extended(_ context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	data, ok := f.byFile[q.File]
	if !ok {
		return mapclient.AdvancedResult{}, context.DeadlineExceeded
	}
	return mapclient.AdvancedResult{Data: json.RawMessage(data), Index: f.status}, nil
}

func TestPRClonesRendersPerGroupConfidence(t *testing.T) {
	root, base, head, bSource := cloneRepo(t)
	start := strings.Index(bSource, "func ClampB")
	raw, err := json.Marshal(map[string]any{
		"groups": map[string]any{"hidden": 0, "items": []any{map[string]any{
			"kind": "Structural", "signature": 42, "confidence": 0.87, "members_omitted": 0,
			"members": []any{
				map[string]any{"file_path": "a.go", "qualified_name": "a.go::Clamp", "span_start": 14, "span_end": 60},
				map[string]any{"file_path": "b.go", "qualified_name": "b.go::ClampB", "span_start": start, "span_end": len(bSource)},
			},
		}}},
		"resolution": "Available",
	})
	if err != nil {
		t.Fatal(err)
	}
	dm := &fakeBlastDevmap{
		data:   blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "Clamp", 0}}}.json(t),
		byKind: map[mapclient.QueryKind]string{devmapext.QueryClones: string(raw)},
	}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
	_ = runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "Changed: a.go::Clamp (structural clone, confidence 0.87)") {
		t.Fatalf("expected clone confidence in prompt, got:\n%s", prompt)
	}
}

type fakeDeadPathsDevmap struct {
	fakeDevmap
	seenPaths []string
	res       mapclient.DeadResult
}

func (f *fakeDeadPathsDevmap) Dead(_ context.Context) (mapclient.DeadResult, error) {
	return f.res, nil
}

func (f *fakeDeadPathsDevmap) DeadForPaths(_ context.Context, paths []string, _ int) (mapclient.DeadResult, error) {
	f.seenPaths = append([]string(nil), paths...)
	return f.res, nil
}

func TestPRDeadUsesPathScopeAndRecordsExcluded(t *testing.T) {
	status := &mapclient.Status{DBPath: "/tmp/idx.sqlite", GenerationID: 7, IsFresh: true}
	dm := &fakeDeadPathsDevmap{
		res: mapclient.DeadResult{
			Result: mapclient.Result[mapclient.DeadSymbol]{
				Items: []mapclient.DeadSymbol{
					{FilePath: "pkg/a.go", Name: "unusedHelper", Confidence: 0.92},
				},
			},
			Excluded: &mapclient.ExcludedPopulation{
				NotExamined: 19,
				Exempt:      4,
			},
			Index: status,
		},
	}
	scope := prDiffScope{
		FilesReviewed: []string{"pkg/b.go", "pkg/a.go", ".env"},
		Impact: prImpactView{
			index: status,
			blast: &mapclient.Blast{
				ChangedFiles: []mapclient.BlastChangedFile{{Path: "pkg/a.go", Status: "modified"}},
			},
		},
	}
	part, items := prDead(context.Background(), dm, scope)
	if part.Status != PRDevMapImpactUsed {
		t.Fatalf("status = %s (%s), want used", part.Status, part.Reason)
	}
	if !slices.Equal(dm.seenPaths, []string{"pkg/a.go", "pkg/b.go"}) {
		t.Errorf("DeadPaths received %v, want [pkg/a.go pkg/b.go] (sorted, excluding .env)", dm.seenPaths)
	}
	if len(items) != 1 || items[0].name != "unusedHelper" {
		t.Fatalf("items = %+v", items)
	}
	joinedGaps := strings.Join(part.CoverageGaps, "\n")
	if !strings.Contains(joinedGaps, "19 not examined, 4 exempt") {
		t.Errorf("expected Excluded counts in CoverageGaps, got %v", part.CoverageGaps)
	}
}

func TestPRDevMapImpactCompletenessEnvelopeWalkCaveatsAndUnavailableKinds(t *testing.T) {
	root := t.TempDir()
	base := "1111111111111111111111111111111111111111"
	head := "2222222222222222222222222222222222222222"
	raw := `{
		"repository": {"root": ` + strconv.Quote(root) + `},
		"change": "` + base + `..` + head + `",
		"complete": false,
		"changed_files": [{"path": "a.go", "status": {"kind": "modified"}}],
		"seeds": [{"file_path": "a.go", "qualified_name": "a.go::Run", "start_line": 1, "end_line": 5}],
		"impacted": [],
		"tests": [],
		"unattributed": [],
		"unavailable": [
			{"kind": "impact_incomplete", "depth": 3, "reached": 120},
			{"kind": "owners_unavailable"}
		],
		"walk_caveats": [
			{"kind": "isolated_seeds", "message": "1 seed has no inbound callers", "seed_count": 1},
			{"kind": "secret_leak_check", "message": ".env"}
		]
	}`
	dm := &fakeBlastDevmap{data: raw}
	mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
	view := mod.devmapImpactRunner(root, head, false)(context.Background(), base)

	if view.report.Status != PRDevMapImpactUsed {
		t.Fatalf("status = %s (%s), want used", view.report.Status, view.report.Reason)
	}
	if view.report.Complete {
		t.Fatal("expected Complete=false")
	}
	if view.report.CompletenessEnvelope == nil || view.report.CompletenessEnvelope.Complete {
		t.Fatalf("expected non-complete CompletenessEnvelope, got %+v", view.report.CompletenessEnvelope)
	}
	if !view.report.CompletenessEnvelope.IsWalkIncomplete() || !view.report.CompletenessEnvelope.Truncated {
		t.Errorf("expected WalkIncomplete and Truncated on envelope, got %+v", view.report.CompletenessEnvelope)
	}
	if len(view.report.WalkCaveats) != 2 {
		t.Fatalf("WalkCaveats = %+v, want 2", view.report.WalkCaveats)
	}
	if view.report.WalkCaveats[1].Message != "[WITHHELD_SECRET_PATH]" {
		t.Errorf("expected secret path in caveat message to be withheld, got %q", view.report.WalkCaveats[1].Message)
	}

	var b strings.Builder
	writePRImpactSection(&b, view, []string{"a.go"})
	rendered := b.String()
	if strings.Contains(rendered, "part(s) unreadable") {
		t.Errorf("writePRImpactSection should not mislabel unavailable kinds as unreadable:\n%s", rendered)
	}
	for _, want := range []string{
		"impact_incomplete (depth=3, reached=120)",
		"owners_unavailable",
		"Walk caveats:",
		"isolated_seeds (1 seed(s)): 1 seed has no inbound callers",
		"[WITHHELD_SECRET_PATH]",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered impact section missing %q:\n%s", want, rendered)
		}
	}
}

func TestPRVerdictGatesOnDevMapCompletenessEnvelope(t *testing.T) {
	cleanGate := prgate.Report{Outcome: prgate.OutcomeSuccess}
	cleanImpact := &PRDevMapImpact{
		Status:               PRDevMapImpactUsed,
		Complete:             true,
		CompletenessEnvelope: &mapclient.DevMapCompletenessEnvelope{SchemaVersion: 1, Complete: true},
	}
	cleanCtx := &PRDevMapContext{
		Clones:    PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Traces:    &PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Dead:      &PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Suspects:  &PRDevMapContextPart{Status: PRDevMapImpactUsed},
	}
	if v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, cleanImpact, cleanCtx); v.Recommendation != PRVerdictNoConcerns {
		t.Fatalf("clean DevMap impact + context should yield no_concerns_found, got %+v", v)
	}

	cases := []struct {
		name       string
		impact     *PRDevMapImpact
		dmCtx      *PRDevMapContext
		wantReason string
	}{
		{
			name:       "impact_failed",
			impact:     &PRDevMapImpact{Status: PRDevMapImpactFailed, Reason: "blast timeout"},
			wantReason: "devmap impact failed: blast timeout",
		},
		{
			name: "incomplete_blast_envelope",
			impact: &PRDevMapImpact{
				Status:   PRDevMapImpactUsed,
				Complete: false,
				CompletenessEnvelope: &mapclient.DevMapCompletenessEnvelope{
					SchemaVersion:   mapclient.CompletenessEnvelopeSchemaVersion,
					Complete:        false,
					WalkIncomplete:  mapclient.WalkIncompleteReason("blast_impact_incomplete"),
					DegradedReasons: []string{"blast_impact_incomplete"},
				},
			},
			wantReason: "blast_impact_incomplete",
		},
		{
			name: "impact_coverage_gap",
			impact: &PRDevMapImpact{
				Status:               PRDevMapImpactUsed,
				Complete:             true,
				CompletenessEnvelope: &mapclient.DevMapCompletenessEnvelope{SchemaVersion: 1, Complete: true},
				CoverageGaps:         []string{"2 direct caller(s) resolved below 0.70 confidence"},
			},
			wantReason: "devmap impact reported 1 coverage gap(s)",
		},
		{
			name:       "context_part_failed",
			impact:     cleanImpact,
			dmCtx:      &PRDevMapContext{Clones: PRDevMapContextPart{Status: PRDevMapImpactFailed, Reason: "clones timeout"}},
			wantReason: "devmap clones failed: clones timeout",
		},
		{
			name:       "context_part_truncated",
			impact:     cleanImpact,
			dmCtx:      &PRDevMapContext{Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed, Truncated: true, Hidden: 5}},
			wantReason: "devmap skeletons truncated (5 hidden by budget)",
		},
		{
			name:       "context_part_walk_incomplete",
			impact:     cleanImpact,
			dmCtx:      &PRDevMapContext{Suspects: &PRDevMapContextPart{Status: PRDevMapImpactUsed, WalkIncomplete: "history_capped"}},
			wantReason: "devmap suspects walk_incomplete: history_capped",
		},
		{
			name:       "context_part_coverage_gap",
			impact:     cleanImpact,
			dmCtx:      &PRDevMapContext{Dead: &PRDevMapContextPart{Status: PRDevMapImpactUsed, CoverageGaps: []string{"excluded symbols: 10 not examined, 2 exempt"}}},
			wantReason: "devmap dead reported 1 coverage gap(s)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, tc.impact, tc.dmCtx)
			if v.Recommendation != PRVerdictNeedsReview {
				t.Fatalf("recommendation = %s, want %s (decided_by=%v)", v.Recommendation, PRVerdictNeedsReview, v.DecidedBy)
			}
			if !strings.Contains(strings.Join(v.DecidedBy, "; "), tc.wantReason) {
				t.Errorf("DecidedBy = %v, want substring %q", v.DecidedBy, tc.wantReason)
			}
			if rv := reviewRecordVerdict(v, nil); rv != dc.VerdictFailed {
				t.Errorf("reviewRecordVerdict = %q, want fail-closed %q", rv, dc.VerdictFailed)
			}
		})
	}
}
