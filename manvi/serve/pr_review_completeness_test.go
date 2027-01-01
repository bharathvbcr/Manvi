package serve

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

func TestFormatPRReviewDevmapResultScansPayloadCompleteness(t *testing.T) {
	freshIdx := &mapclient.Status{GenerationID: 12, IsFresh: true}

	t.Run("clean payload stays non-partial", func(t *testing.T) {
		raw := json.RawMessage(`{"complete":true,"unavailable":[],"truncated":false,"walk_incomplete":"","resolution":"Available","items":[]}`)
		res := formatPRReviewDevmapResult(context.Background(), toolReviewDevmapOutline, mapclient.AdvancedResult{Data: raw, Index: freshIdx}, nil, nil, nil)
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		var env prReviewDevmapEnvelope
		if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if env.AnswerIsPartial {
			t.Fatalf("expected clean payload AnswerIsPartial=false, got true (notice=%q)", env.IndexNotice)
		}
		if env.IndexNotice != "" {
			t.Fatalf("expected empty IndexNotice for clean payload, got %q", env.IndexNotice)
		}
	})

	cases := []struct {
		name         string
		payload      string
		wantInNotice string
	}{
		{
			name:         "complete false",
			payload:      `{"complete":false,"items":[]}`,
			wantInNotice: "complete",
		},
		{
			name:         "non-empty unavailable",
			payload:      `{"complete":true,"unavailable":[{"kind":"impact_incomplete","depth":3}]}`,
			wantInNotice: "unavailable",
		},
		{
			name:         "truncated true",
			payload:      `{"truncated":true,"items":[]}`,
			wantInNotice: "truncated",
		},
		{
			name:         "nested groups truncated true",
			payload:      `{"groups":{"truncated":true,"items":[]}}`,
			wantInNotice: "truncated",
		},
		{
			name:         "non-empty walk_incomplete string",
			payload:      `{"walk_incomplete":"depth limit reached","items":[]}`,
			wantInNotice: "depth limit reached",
		},
		{
			name:         "walk_incomplete boolean true",
			payload:      `{"completeness_envelope":{"complete":false,"walk_incomplete":true}}`,
			wantInNotice: "walk_incomplete",
		},
		{
			name:         "resolution unavailable object",
			payload:      `{"resolution":{"Unavailable":{"reason":"resolution pass skipped"}},"items":[]}`,
			wantInNotice: "resolution pass skipped",
		},
		{
			name:         "resolution non-Available string",
			payload:      `{"resolution":"Unavailable","items":[]}`,
			wantInNotice: "Unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := formatPRReviewDevmapResult(
				context.Background(),
				toolReviewDevmapOutline,
				mapclient.AdvancedResult{Data: json.RawMessage(tc.payload), Index: freshIdx},
				nil, nil, nil,
			)
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Text)
			}
			var env prReviewDevmapEnvelope
			if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
				t.Fatalf("unmarshal envelope: %v", err)
			}
			if !env.AnswerIsPartial {
				t.Fatalf("expected AnswerIsPartial=true for %s, got false (envelope=%s)", tc.name, res.Text)
			}
			if !strings.Contains(strings.ToLower(env.IndexNotice), strings.ToLower(tc.wantInNotice)) {
				t.Fatalf("expected IndexNotice to mention %q, got %q", tc.wantInNotice, env.IndexNotice)
			}
		})
	}
}

func TestPRSkeletonsDecodesPresenceAndResolution(t *testing.T) {
	idx := &mapclient.Status{DBPath: "/repo/.devmap.sqlite", GenerationID: 7}
	blaster := &fakeSkeletonByFileBlaster{
		idx: idx,
		answers: map[string]string{
			"unindexed.go":   `{"file":"unindexed.go","presence":"NotInIndex","resolution":"Available","items":[]}`,
			"unresolved.go":  `{"file":"unresolved.go","presence":"Indexed","resolution":{"Unavailable":{"reason":"index resolution incomplete"}},"items":[]}`,
			"empty_index.go": `{"file":"empty_index.go","presence":"Empty","resolution":"Available","items":[]}`,
		},
	}
	omitted := []PRFileOmission{
		{Path: "unindexed.go", Reason: PROmitBudget},
		{Path: "unresolved.go", Reason: PROmitBudget},
		{Path: "empty_index.go", Reason: PROmitBudget},
	}
	part, skeletons := prSkeletons(context.Background(), blaster, idx, omitted)
	if len(skeletons) != 3 {
		t.Fatalf("got %d skeletons, want 3", len(skeletons))
	}
	gapsJoined := strings.Join(part.CoverageGaps, "\n")
	if !strings.Contains(gapsJoined, "unindexed.go") || !strings.Contains(strings.ToLower(gapsJoined), "not in index") {
		t.Fatalf("expected coverage gap for NotInIndex file, got %v", part.CoverageGaps)
	}
	if !strings.Contains(gapsJoined, "unresolved.go") || !strings.Contains(gapsJoined, "index resolution incomplete") {
		t.Fatalf("expected coverage gap for unavailable resolution, got %v", part.CoverageGaps)
	}

	var b strings.Builder
	writePRContextSections(&b, prContextView{
		report:    PRDevMapContext{Skeletons: part},
		skeletons: skeletons,
	})
	prompt := b.String()
	if !strings.Contains(strings.ToLower(prompt), "not in index") {
		t.Fatalf("expected prompt to state NotInIndex status explicitly:\n%s", prompt)
	}
	if !strings.Contains(prompt, "index resolution incomplete") {
		t.Fatalf("expected prompt to state unavailable resolution explicitly:\n%s", prompt)
	}
}

type fakeSkeletonByFileBlaster struct {
	idx     *mapclient.Status
	answers map[string]string
}

func (f *fakeSkeletonByFileBlaster) Extended(_ context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	raw, ok := f.answers[q.File]
	if !ok {
		return mapclient.AdvancedResult{}, nil
	}
	return mapclient.AdvancedResult{Data: json.RawMessage(raw), Index: f.idx}, nil
}

func TestPRClonesDecodesAndRendersConfidence(t *testing.T) {
	root, base, head, bSource := cloneRepo(t)
	start := strings.Index(bSource, "func ClampB")
	clonesRaw, err := json.Marshal(map[string]any{
		"groups": map[string]any{
			"hidden": 0,
			"items": []any{map[string]any{
				"kind":            "Structural",
				"signature":       42,
				"members_omitted": 0,
				"min_nodes":       20,
				"confidence":      0.83,
				"members": []any{
					map[string]any{"file_path": "a.go", "qualified_name": "a.go::Clamp", "span_start": 14, "span_end": 60, "symbol_name": "Clamp"},
					map[string]any{"file_path": "b.go", "qualified_name": "b.go::ClampB", "span_start": start, "span_end": len(bSource), "symbol_name": "ClampB"},
				},
			}},
		},
		"resolution": "Available",
		"shown":      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	dm := &fakeBlastDevmap{
		data:   blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "Clamp", 0}}}.json(t),
		byKind: map[mapclient.QueryKind]string{devmapext.QueryClones: string(clonesRaw)},
	}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
	_ = runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "confidence 0.83") {
		t.Fatalf("expected clone group confidence 0.83 in prompt:\n%s", prompt)
	}
}

type fakeDeadWithExcludedClient struct {
	fakeDevmap
	res mapclient.DeadResult
}

func (f *fakeDeadWithExcludedClient) Dead(_ context.Context) (mapclient.DeadResult, error) {
	return f.res, nil
}

func TestPRDeadRecordsExcludedInCoverageGaps(t *testing.T) {
	idx := &mapclient.Status{DBPath: "/repo/.devmap.sqlite", GenerationID: 9}
	client := &fakeDeadWithExcludedClient{
		res: mapclient.DeadResult{
			Result: mapclient.Result[mapclient.DeadSymbol]{
				Items: []mapclient.DeadSymbol{
					{FilePath: "a.go", Name: "unusedHelper", Confidence: 0.9},
				},
			},
			Excluded: &mapclient.ExcludedPopulation{
				NotExamined: 12,
				Exempt:      4,
				Languages: []mapclient.ExcludedLanguage{
					{Language: "go", NotExamined: 12, Exempt: 4},
				},
			},
			Index: idx,
		},
	}
	scope := prDiffScope{
		FilesReviewed: []string{"a.go"},
		Impact: prImpactView{
			index: idx,
			blast: &mapclient.Blast{},
		},
	}
	part, items := prDead(context.Background(), client, scope)
	if len(items) != 1 {
		t.Fatalf("got %d dead items, want 1", len(items))
	}
	joined := strings.Join(part.CoverageGaps, "\n")
	if !strings.Contains(joined, "12") || !strings.Contains(joined, "4") || !strings.Contains(strings.ToLower(joined), "excluded") {
		t.Fatalf("expected Excluded counts (12 not examined, 4 exempt) in CoverageGaps, got %v", part.CoverageGaps)
	}
}

func TestPRBlastParsesWalkCaveatsCompletenessEnvelopeAndFormatsUnavailableKinds(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	rawBlast, err := json.Marshal(map[string]any{
		"change":        base + ".." + head,
		"complete":      false,
		"changed_files": []any{map[string]any{"path": "a.go", "status": map[string]any{"kind": "modified"}}},
		"repository":    map[string]any{"root": root},
		"seeds":         []any{map[string]any{"file_path": "a.go", "qualified_name": "a.go::A", "distance": 0}},
		"impacted":      []any{},
		"tests":         []any{},
		"unattributed":  []any{},
		"unavailable": []any{
			map[string]any{"kind": "impact_incomplete", "depth": 3, "reached": 12},
			map[string]any{"kind": "git_unavailable", "reason": "shallow"},
		},
		"walk_caveats": []any{
			map[string]any{"kind": "seed_no_inbound", "message": "1 seed has no inbound edges", "seed_count": 1},
		},
		"completeness_envelope": map[string]any{
			"schema_version":   mapclient.CompletenessEnvelopeSchemaVersion,
			"complete":         false,
			"walk_incomplete":  "depth_cap_reached",
			"truncated":        false,
			"stale":            false,
			"degraded_reasons": []string{"depth_cap_reached"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	dm := &fakeBlastDevmap{data: string(rawBlast)}
	mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
	runner := mod.devmapImpactRunner(root, head, false)
	view := runner(context.Background(), base)
	if view.report.Status != PRDevMapImpactUsed {
		t.Fatalf("status = %q, reason = %q, want used", view.report.Status, view.report.Reason)
	}
	gapsJoined := strings.Join(view.report.CoverageGaps, "\n")
	if !strings.Contains(gapsJoined, "seed_no_inbound") || !strings.Contains(gapsJoined, "1 seed has no inbound edges") {
		t.Fatalf("expected walk_caveats in CoverageGaps, got %v", view.report.CoverageGaps)
	}
	if !strings.Contains(gapsJoined, "walk incomplete") || !strings.Contains(gapsJoined, "depth_cap_reached") {
		t.Fatalf("expected v2 completeness_envelope walk_incomplete reason and degraded_reasons in CoverageGaps, got %v", view.report.CoverageGaps)
	}
	if view.report.Complete {
		t.Fatalf("expected view.report.Complete=false when raw completeness_envelope is incomplete")
	}
	if view.report.CompletenessEnvelope == nil || view.report.CompletenessEnvelope.Complete {
		t.Fatalf("expected merged CompletenessEnvelope to be incomplete, got %+v", view.report.CompletenessEnvelope)
	}
	if !view.report.CompletenessEnvelope.IsWalkIncomplete() {
		t.Fatalf("expected merged CompletenessEnvelope.WalkIncomplete to be set, got %+v", view.report.CompletenessEnvelope)
	}
	if !slices.Contains(view.report.CompletenessEnvelope.DegradedReasons, "depth_cap_reached") {
		t.Fatalf("expected merged CompletenessEnvelope.DegradedReasons to contain depth_cap_reached, got %v", view.report.CompletenessEnvelope.DegradedReasons)
	}

	var b strings.Builder
	writePRImpactSection(&b, view, []string{"a.go"})
	section := b.String()
	if strings.Contains(section, "part(s) unreadable") {
		t.Fatalf("writePRImpactSection must not mislabel unavailable entries as unreadable:\n%s", section)
	}
	if !strings.Contains(section, "impact_incomplete") || !strings.Contains(section, "git_unavailable") {
		t.Fatalf("writePRImpactSection must list unavailable kinds:\n%s", section)
	}
}

func TestParsePRBlastExtrasV2StringV1BoolAndMalformedJSON(t *testing.T) {
	t.Run("v2_string_walk_incomplete_preserves_caveats_and_sanitizes_secret_paths", func(t *testing.T) {
		raw := []byte(`{
			"walk_caveats": [
				{"kind": "isolated_seeds", "message": "2 seeds had no callers", "seed_count": 2},
				{"kind": "secret_check", "message": "skipped config/.env during walk"}
			],
			"completeness_envelope": {
				"schema_version": 2,
				"complete": false,
				"walk_incomplete": "budget_capped_at config/.env",
				"truncated": true,
				"stale": false,
				"degraded_reasons": ["blast_impact_incomplete"]
			}
		}`)
		incomplete, gaps, rawEnv := parsePRBlastExtras(raw, 0)
		if !incomplete {
			t.Fatalf("expected incomplete=true for v2 string walk_incomplete payload, got false (gaps=%v)", gaps)
		}
		if rawEnv == nil || rawEnv.Complete || !rawEnv.Truncated || !rawEnv.IsWalkIncomplete() {
			t.Fatalf("expected sanitized incomplete rawEnv, got %+v", rawEnv)
		}
		if strings.Contains(*rawEnv.WalkIncomplete, ".env") {
			t.Errorf("secret path leaked into rawEnv.WalkIncomplete: %q", *rawEnv.WalkIncomplete)
		}
		joined := strings.Join(gaps, "\n")
		for _, want := range []string{
			"walk caveat (isolated_seeds): 2 seeds had no callers",
			"walk caveat (secret_check): skipped [WITHHELD_SECRET_PATH] during walk",
			"completeness envelope: walk incomplete: [WITHHELD_SECRET_PATH]",
			"completeness envelope: truncated",
			"completeness envelope degraded: blast_impact_incomplete",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("gaps missing %q; got:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, ".env") {
			t.Errorf("secret path leaked into CoverageGaps:\n%s", joined)
		}
	})

	t.Run("v2_string_walk_incomplete_surfaces_reason_text", func(t *testing.T) {
		raw := []byte(`{
			"completeness_envelope": {
				"schema_version": 2,
				"complete": false,
				"walk_incomplete": "depth_cap_reached",
				"truncated": false,
				"stale": false,
				"degraded_reasons": []
			}
		}`)
		incomplete, gaps, rawEnv := parsePRBlastExtras(raw, 0)
		if !incomplete {
			t.Fatalf("expected incomplete=true, got false (gaps=%v)", gaps)
		}
		if rawEnv == nil || rawEnv.Complete || !rawEnv.IsWalkIncomplete() || *rawEnv.WalkIncomplete != "depth_cap_reached" {
			t.Fatalf("expected rawEnv with walk_incomplete=depth_cap_reached, got %+v", rawEnv)
		}
		joined := strings.Join(gaps, "\n")
		if !strings.Contains(joined, "completeness envelope: walk incomplete: depth_cap_reached") {
			t.Errorf("expected surfaced walk_incomplete reason, got:\n%s", joined)
		}
	})

	t.Run("legacy_v1_bool_walk_incomplete_remains_supported", func(t *testing.T) {
		raw := []byte(`{
			"walk_caveats": [{"kind": "seed_no_inbound", "message": "1 seed isolated"}],
			"completeness_envelope": {
				"schema_version": 1,
				"complete": false,
				"walk_incomplete": true,
				"truncated": false,
				"stale": false,
				"degraded_reasons": ["legacy_cap"]
			}
		}`)
		incomplete, gaps, rawEnv := parsePRBlastExtras(raw, 0)
		if !incomplete {
			t.Fatalf("expected incomplete=true for v1 boolean payload, got false (gaps=%v)", gaps)
		}
		if rawEnv == nil || rawEnv.Complete || !rawEnv.IsWalkIncomplete() || !slices.Contains(rawEnv.DegradedReasons, "legacy_cap") {
			t.Fatalf("expected incomplete v1 rawEnv with legacy_cap, got %+v", rawEnv)
		}
		joined := strings.Join(gaps, "\n")
		if !strings.Contains(joined, "walk caveat (seed_no_inbound): 1 seed isolated") {
			t.Errorf("expected walk_caveats preserved, got:\n%s", joined)
		}
		if !strings.Contains(joined, "completeness envelope: walk incomplete") {
			t.Errorf("expected walk incomplete gap, got:\n%s", joined)
		}
		if !strings.Contains(joined, "completeness envelope degraded: legacy_cap") {
			t.Errorf("expected degraded reason preserved, got:\n%s", joined)
		}
	})

	t.Run("malformed_json_fails_closed_with_decode_coverage_gap", func(t *testing.T) {
		incomplete, gaps, rawEnv := parsePRBlastExtras([]byte(`{"completeness_envelope": {not-valid-json`), 0)
		if !incomplete {
			t.Fatalf("expected incomplete=true on malformed JSON, got false (gaps=%v)", gaps)
		}
		if rawEnv == nil || rawEnv.Complete {
			t.Fatalf("expected fail-closed incomplete rawEnv on malformed JSON, got %+v", rawEnv)
		}
		if len(gaps) == 0 {
			t.Fatalf("expected decode-failure coverage gap on malformed JSON, got empty gaps")
		}
		joined := strings.ToLower(strings.Join(gaps, "\n"))
		if !strings.Contains(joined, "decode") {
			t.Errorf("expected decode failure gap, got %v", gaps)
		}
	})

	t.Run("v2_boolean_walk_incomplete_fails_closed_on_schema_violation", func(t *testing.T) {
		raw := []byte(`{
			"completeness_envelope": {
				"schema_version": 2,
				"complete": false,
				"walk_incomplete": true
			}
		}`)
		incomplete, gaps, rawEnv := parsePRBlastExtras(raw, 0)
		if !incomplete {
			t.Fatalf("expected incomplete=true when v2 envelope uses boolean walk_incomplete, got false (gaps=%v)", gaps)
		}
		if rawEnv == nil || rawEnv.Complete {
			t.Fatalf("expected fail-closed incomplete rawEnv on v2 boolean walk_incomplete, got %+v", rawEnv)
		}
		if len(gaps) == 0 {
			t.Fatalf("expected decode-failure coverage gap on v2 boolean walk_incomplete, got empty gaps")
		}
	})
}

type fakePathScopedDeadClient struct {
	fakeDevmap
	repoWideCalls int
	gotPaths      []string
	gotBudget     int
	res           mapclient.DeadResult
}

func (f *fakePathScopedDeadClient) Dead(_ context.Context) (mapclient.DeadResult, error) {
	f.repoWideCalls++
	return mapclient.DeadResult{}, nil
}

func (f *fakePathScopedDeadClient) DeadForPaths(_ context.Context, paths []string, budget int) (mapclient.DeadResult, error) {
	f.gotPaths = slices.Clone(paths)
	f.gotBudget = budget
	return f.res, nil
}

func TestPRDeadPrefersPathScopedHelperOverRepoWideDead(t *testing.T) {
	idx := &mapclient.Status{DBPath: "/repo/.devmap.sqlite", GenerationID: 11}
	client := &fakePathScopedDeadClient{
		res: mapclient.DeadResult{
			Result: mapclient.Result[mapclient.DeadSymbol]{
				Items: []mapclient.DeadSymbol{
					{FilePath: "b.go", Name: "orphanedB", Confidence: 0.91},
				},
			},
			Excluded: &mapclient.ExcludedPopulation{NotExamined: 3, Exempt: 1},
			Index:    idx,
		},
	}
	scope := prDiffScope{
		FilesReviewed: []string{"b.go", ".env"},
		Impact: prImpactView{
			index: idx,
			blast: &mapclient.Blast{
				ChangedFiles: []mapclient.BlastChangedFile{{Path: "a.go"}},
			},
		},
	}
	part, items := prDead(context.Background(), client, scope)
	if client.repoWideCalls != 0 {
		t.Fatalf("expected repo-wide Dead(ctx) not to be called when DeadForPaths is available, got %d calls", client.repoWideCalls)
	}
	if !slices.Equal(client.gotPaths, []string{"a.go", "b.go"}) {
		t.Fatalf("DeadForPaths called with %v, want [a.go b.go] (excluding secret path .env)", client.gotPaths)
	}
	if client.gotBudget != prDeadBudget {
		t.Fatalf("DeadForPaths budget = %d, want %d", client.gotBudget, prDeadBudget)
	}
	if len(items) != 1 || items[0].name != "orphanedB" {
		t.Fatalf("dead items = %+v, want [orphanedB]", items)
	}
	if part.Queried != 2 {
		t.Fatalf("part.Queried = %d, want 2", part.Queried)
	}
	if !strings.Contains(strings.Join(part.CoverageGaps, "\n"), "3 not examined, 1 exempt") {
		t.Fatalf("expected Excluded summary in CoverageGaps, got %v", part.CoverageGaps)
	}
}

func TestPRVerdictGatesOnDevMapImpactAndContextCompleteness(t *testing.T) {
	cleanGate := prgate.Report{Outcome: prgate.OutcomeSuccess}
	cleanImpact := &PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: true}
	cleanCtx := &PRDevMapContext{
		Clones:    PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Traces:    &PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Dead:      &PRDevMapContextPart{Status: PRDevMapImpactUsed},
		Suspects:  &PRDevMapContextPart{Status: PRDevMapImpactUsed},
	}

	if v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, cleanImpact, cleanCtx); v.Recommendation != PRVerdictNoConcerns || len(v.DecidedBy) != 0 {
		t.Fatalf("clean DevMap should stay no_concerns_found, got %+v", v)
	}

	if v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, nil, nil); v.Recommendation != PRVerdictNoConcerns || len(v.DecidedBy) != 0 {
		t.Fatalf("nil DevMap impact should stay no_concerns_found, got %+v", v)
	}

	notConfiguredImpact := &PRDevMapImpact{Status: PRDevMapImpactNotConfigured, Reason: "no DevMap client"}
	notConfiguredCtx := &PRDevMapContext{
		Clones:    PRDevMapContextPart{Status: PRDevMapImpactNotConfigured},
		Skeletons: PRDevMapContextPart{Status: PRDevMapImpactNotConfigured},
	}
	if v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, notConfiguredImpact, notConfiguredCtx); v.Recommendation != PRVerdictNeedsReview || !strings.Contains(strings.Join(v.DecidedBy, "\n"), "no DevMap client") {
		t.Fatalf("not_configured DevMap should raise needs_review with reason, got %+v", v)
	}

	skippedImpact := &PRDevMapImpact{Status: PRDevMapImpactSkipped, Reason: "index stale"}
	if v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, skippedImpact, cleanCtx); v.Recommendation != PRVerdictNeedsReview || !strings.Contains(strings.Join(v.DecidedBy, "\n"), "index stale") {
		t.Fatalf("skipped DevMap should raise needs_review with reason, got %+v", v)
	}

	cases := map[string]struct {
		impact *PRDevMapImpact
		ctx    *PRDevMapContext
	}{
		"blast failed": {
			impact: &PRDevMapImpact{Status: PRDevMapImpactFailed, Reason: "timeout"},
			ctx:    cleanCtx,
		},
		"blast incomplete": {
			impact: &PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: false, Unavailable: 1},
			ctx:    cleanCtx,
		},
		"blast coverage gap": {
			impact: &PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: true, CoverageGaps: []string{"walk caveat (seed_no_inbound)"}},
			ctx:    cleanCtx,
		},
		"clones failed": {
			impact: cleanImpact,
			ctx:    &PRDevMapContext{Clones: PRDevMapContextPart{Status: PRDevMapImpactFailed, Reason: "err"}, Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed}},
		},
		"skeletons truncated": {
			impact: cleanImpact,
			ctx:    &PRDevMapContext{Clones: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed, Truncated: true}},
		},
		"traces walk_incomplete": {
			impact: cleanImpact,
			ctx:    &PRDevMapContext{Clones: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Traces: &PRDevMapContextPart{Status: PRDevMapImpactUsed, WalkIncomplete: "depth limit"}},
		},
		"dead coverage gap": {
			impact: cleanImpact,
			ctx:    &PRDevMapContext{Clones: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Dead: &PRDevMapContextPart{Status: PRDevMapImpactUsed, CoverageGaps: []string{"excluded from dead-symbol scan: 4 not examined, 1 exempt"}}},
		},
		"suspects hidden": {
			impact: cleanImpact,
			ctx:    &PRDevMapContext{Clones: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Skeletons: PRDevMapContextPart{Status: PRDevMapImpactUsed}, Suspects: &PRDevMapContextPart{Status: PRDevMapImpactUsed, Hidden: 3}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, tc.impact, tc.ctx)
			if v.Recommendation != PRVerdictNeedsReview || len(v.DecidedBy) == 0 {
				t.Fatalf("%s: got %+v, want %s with reason", name, v, PRVerdictNeedsReview)
			}
		})
	}
}

func TestPRBlastMergesRawCompletenessEnvelopeAndPropagatesToVerdict(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	rawBlast, err := json.Marshal(map[string]any{
		"change":        base + ".." + head,
		"complete":      true,
		"changed_files": []any{map[string]any{"path": "a.go", "status": map[string]any{"kind": "modified"}}},
		"repository":    map[string]any{"root": root},
		"seeds":         []any{map[string]any{"file_path": "a.go", "qualified_name": "a.go::A", "distance": 0}},
		"impacted":      []any{},
		"tests":         []any{},
		"unattributed":  []any{},
		"unavailable":   []any{},
		"completeness_envelope": map[string]any{
			"schema_version":   mapclient.CompletenessEnvelopeSchemaVersion,
			"complete":         false,
			"walk_incomplete":  "depth_cap_reached",
			"truncated":        true,
			"stale":            true,
			"degraded_reasons": []string{"depth_cap_reached", "read config/.env failed"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	dm := &fakeBlastDevmap{data: string(rawBlast)}
	mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
	view := mod.devmapImpactRunner(root, head, false)(context.Background(), base)
	if view.report.Status != PRDevMapImpactUsed {
		t.Fatalf("status = %q, reason = %q, want used", view.report.Status, view.report.Reason)
	}
	if view.report.Complete {
		t.Fatalf("expected Complete=false when raw completeness_envelope is incomplete")
	}
	env := view.report.CompletenessEnvelope
	if env == nil {
		t.Fatalf("expected non-nil CompletenessEnvelope")
	}
	if env.Complete || !env.Truncated || !env.Stale || !env.IsWalkIncomplete() || *env.WalkIncomplete != "depth_cap_reached" {
		t.Fatalf("merged CompletenessEnvelope missing raw flags: %+v", env)
	}
	if !slices.Contains(env.DegradedReasons, "depth_cap_reached") {
		t.Fatalf("expected depth_cap_reached in DegradedReasons, got %v", env.DegradedReasons)
	}
	for _, r := range env.DegradedReasons {
		if strings.Contains(r, ".env") {
			t.Fatalf("secret path leaked into CompletenessEnvelope.DegradedReasons: %q", r)
		}
	}
	if !prDevMapImpactIncompleteOrFailed(view.report) {
		t.Fatalf("expected prDevMapImpactIncompleteOrFailed=true")
	}

	cleanGate := prgate.Report{Outcome: prgate.OutcomeSuccess}
	v := prVerdict(cleanGate, 2, 2, nil, 0, nil, 0, "", 0, nil, &view.report, nil)
	if v.Recommendation != PRVerdictNeedsReview {
		t.Fatalf("verdict = %+v, want %s", v, PRVerdictNeedsReview)
	}
	decided := strings.Join(v.DecidedBy, "\n")
	if !strings.Contains(decided, "devmap blast completeness envelope is incomplete") || !strings.Contains(decided, "depth_cap_reached") {
		t.Fatalf("expected prVerdict DecidedBy to include structured completeness envelope degraded reasons, got:\n%s", decided)
	}
	if strings.Contains(decided, "0 unattributed, 0 unavailable") {
		t.Fatalf("prVerdict fell back to generic incomplete message instead of envelope reasons:\n%s", decided)
	}
	if strings.Contains(decided, ".env") {
		t.Fatalf("secret path leaked into prVerdict DecidedBy:\n%s", decided)
	}
}
