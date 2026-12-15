package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

type completenessEnvelope struct {
	AnswerIsPartial bool `json:"answer_is_partial"`
	Stale           bool `json:"stale"`
	Completeness    *struct {
		Reasons             []string `json:"reasons"`
		IndexDegradedReason string   `json:"index_degraded_reason"`
	} `json:"completeness"`
	Degraded []string `json:"degraded"`
}

func decodeCompletenessEnvelope(t *testing.T, text string) (completenessEnvelope, map[string]any) {
	t.Helper()
	var env completenessEnvelope
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v\n%s", err, text)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatalf("unmarshal raw envelope: %v\n%s", err, text)
	}
	return env, raw
}

// installCompletenessStubDevmap creates a stub devmap binary that supports
// status, explore, writers, and deps with configurable payloads and status.
func installCompletenessStubDevmap(t *testing.T, dir string, statusJSON, exploreJSON, writersJSON, depsJSON string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(statusJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "explore.json"), []byte(exploreJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "writers.json"), []byte(writersJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "deps.json"), []byte(depsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "devmap")
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" --help \"*) printf '      --graph-output <PATH>\\nUsage: devmap writers <SYM>\\n'; exit 0;; esac\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then cat " + filepath.Join(dir, "status.json") + "; exit 0; fi\n" +
		"if [ \"$1\" = \"explore\" ] || [ \"$2\" = \"explore\" ]; then cat " + filepath.Join(dir, "explore.json") + "; exit 0; fi\n" +
		"if [ \"$1\" = \"writers\" ] || [ \"$2\" = \"writers\" ]; then cat " + filepath.Join(dir, "writers.json") + "; exit 0; fi\n" +
		"if [ \"$1\" = \"deps\" ] || [ \"$2\" = \"deps\" ]; then cat " + filepath.Join(dir, "deps.json") + "; exit 0; fi\n" +
		"echo '{}' >&2; exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	return bin
}

func completenessStatusJSON(fresh bool, degradedReason string) string {
	degradedField := "null"
	if degradedReason != "" {
		raw, _ := json.Marshal(degradedReason)
		degradedField = string(raw)
	}
	return fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":9,"node_count":10,"edge_count":20,"is_fresh":%t,"degraded_reason":%s,`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true,"writers":true}}`,
		devmap.HostContractVersion, fresh, degradedField)
}

// TestGraphCompletenessAllFiveGapClassesAcrossTools verifies that all five
// non-redaction gap classes (truncated, walk_incomplete, unrecorded_sites,
// stale index, and DegradedReason) propagate consistently across
// devcouncil_code, devcouncil_code_extended, and graph_context.
func TestGraphCompletenessAllFiveGapClassesAcrossTools(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}

	const cleanExplore = `{"definitions":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false},"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},"budget":{"total":3000},"limit":10,"query":"Foo"}`
	const cleanWriters = `{"symbol":"pkg/a.go::Counter","writers":[],"shown":0,"total":0,"hidden":0,"truncated":false,"walk_incomplete":false,"unrecorded_sites":0}`
	const cleanDeps = `{"items":[{"source_file":"pkg/a.go","target_file":"pkg/b.go"}],"hidden":0}`

	cases := []struct {
		name               string
		statusJSON         string
		exploreJSON        string
		writersJSON        string
		depsJSON           string
		wantReason         string
		wantStale          bool
		wantDegradedReason string
		depsUnavailable    bool // graphReady/Available fails closed when status.DegradedReason is set
		skipGraphContext   bool // unrecorded_sites is not part of legacy devmap deps wire shape
	}{
		{
			name:             "truncated true",
			statusJSON:       completenessStatusJSON(true, ""),
			exploreJSON:      `{"definitions":{"hidden":3,"items":[],"resolution":"Available","shown":0,"total":3,"tokens_used":10,"truncated":true},"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},"budget":{"total":3000},"limit":10,"query":"Foo"}`,
			writersJSON:      `{"symbol":"pkg/a.go::Counter","writers":[],"shown":0,"total":2,"hidden":2,"truncated":true,"walk_incomplete":false,"unrecorded_sites":0}`,
			depsJSON:         `{"items":[{"source_file":"pkg/a.go","target_file":"pkg/b.go"}],"hidden":4}`,
			wantReason:       "truncated",
		},
		{
			name:        "walk_incomplete",
			statusJSON:  completenessStatusJSON(true, ""),
			exploreJSON: `{"definitions":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false,"walk_incomplete":"stopped at depth 2"},"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},"budget":{"total":3000},"limit":10,"query":"Foo"}`,
			writersJSON: `{"symbol":"pkg/a.go::Counter","writers":[],"shown":0,"total":0,"hidden":0,"truncated":false,"walk_incomplete":"stopped at depth 1","unrecorded_sites":0}`,
			depsJSON:    `{"items":[{"source_file":"pkg/a.go","target_file":"pkg/b.go"}],"hidden":0,"walk_incomplete":"stopped at depth 1"}`,
			wantReason:  "walk_incomplete",
		},
		{
			name:             "unrecorded_sites",
			statusJSON:       completenessStatusJSON(true, ""),
			exploreJSON:      `{"definitions":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false,"unrecorded_sites":[{"file_path":"pkg/a.go","line":8}]},"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},"budget":{"total":3000},"limit":10,"query":"Foo"}`,
			writersJSON:      `{"symbol":"pkg/a.go::Counter","writers":[],"shown":0,"total":0,"hidden":0,"truncated":false,"walk_incomplete":false,"unrecorded_sites":2}`,
			depsJSON:         cleanDeps,
			wantReason:       "unrecorded_sites",
			skipGraphContext: true,
		},
		{
			name:        "stale index",
			statusJSON:  completenessStatusJSON(false, ""),
			exploreJSON: cleanExplore,
			writersJSON: cleanWriters,
			depsJSON:    cleanDeps,
			wantReason:  "stale_index",
			wantStale:   true,
		},
		{
			name:               "index degraded reason",
			statusJSON:         completenessStatusJSON(true, "parser failed on 2 files"),
			exploreJSON:        cleanExplore,
			writersJSON:        cleanWriters,
			depsJSON:           cleanDeps,
			wantReason:         "index_degraded",
			wantDegradedReason: "parser failed on 2 files",
			depsUnavailable:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			stubDir := t.TempDir()
			bin := installCompletenessStubDevmap(t, stubDir, tc.statusJSON, tc.exploreJSON, tc.writersJSON, tc.depsJSON)
			f.reg.deps.Map = devmap.New(bin, f.root)
			f.reopenSession()

			checkCodeTool := func(toolName string, args map[string]any) {
				t.Helper()
				res := f.call(toolName, args)
				if res.IsError {
					t.Fatalf("%s failed unexpectedly: %s", toolName, res.Text)
				}
				env, _ := decodeCompletenessEnvelope(t, res.Text)
				if !env.AnswerIsPartial {
					t.Errorf("%s: answer_is_partial = false, want true\n%s", toolName, res.Text)
				}
				if env.Completeness == nil {
					t.Fatalf("%s: completeness is nil, want reasons containing %q\n%s", toolName, tc.wantReason, res.Text)
				}
				if !slices.Contains(env.Completeness.Reasons, tc.wantReason) {
					t.Errorf("%s: completeness.reasons = %v, want %q\n%s", toolName, env.Completeness.Reasons, tc.wantReason, res.Text)
				}
				if tc.wantDegradedReason != "" && env.Completeness.IndexDegradedReason != tc.wantDegradedReason {
					t.Errorf("%s: completeness.index_degraded_reason = %q, want %q", toolName, env.Completeness.IndexDegradedReason, tc.wantDegradedReason)
				}
				if tc.wantStale && !env.Stale {
					t.Errorf("%s: stale = false, want true", toolName)
				}
				if len(env.Degraded) == 0 {
					t.Errorf("%s: envelope degraded is empty, want sanitized notes", toolName)
				}
				if len(res.Degraded) == 0 {
					t.Errorf("%s: tools.Result.Degraded is empty, want concise summary", toolName)
				}
			}

			checkCodeTool(codeToolName, map[string]any{"kind": "explore", "query": "Foo"})
			checkCodeTool("devcouncil_code_extended", map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"})

			if !tc.skipGraphContext {
				gcRes := f.reg.graphContext(context.Background(), callOf(t, map[string]any{"files": []string{"pkg/a.go"}}))
				if tc.depsUnavailable {
					if !gcRes.IsError || !strings.Contains(gcRes.Text, tc.wantDegradedReason) {
						t.Errorf("graph_context on degraded index: got IsError=%v Text=%q, want unavailable error mentioning %q",
							gcRes.IsError, gcRes.Text, tc.wantDegradedReason)
					}
				} else {
					if gcRes.IsError {
						t.Fatalf("graph_context failed unexpectedly: %s", gcRes.Text)
					}
					env, _ := decodeCompletenessEnvelope(t, gcRes.Text)
					if !env.AnswerIsPartial {
						t.Errorf("graph_context: answer_is_partial = false, want true\n%s", gcRes.Text)
					}
					if env.Completeness == nil || !slices.Contains(env.Completeness.Reasons, tc.wantReason) {
						t.Errorf("graph_context: completeness = %+v, want reason %q\n%s", env.Completeness, tc.wantReason, gcRes.Text)
					}
					if len(env.Degraded) == 0 || len(gcRes.Degraded) == 0 {
						t.Errorf("graph_context: expected non-empty degraded notes and Result.Degraded\n%s", gcRes.Text)
					}
				}
			}
		})
	}
}

// TestGraphCompletenessHealthyControlQueriesOmitPartialFields verifies that
// clean, complete answers omit answer_is_partial, completeness, and degraded,
// and keep tools.Result.Degraded empty.
func TestGraphCompletenessHealthyControlQueriesOmitPartialFields(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	f := newFixture(t)
	stubDir := t.TempDir()
	const cleanExplore = `{"definitions":{"hidden":0,"items":[{"file_path":"pkg/a.go","symbol_name":"Foo","signature":"func Foo()"}],"resolution":"Available","shown":1,"total":1,"tokens_used":10,"truncated":false},"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},"budget":{"total":3000},"limit":10,"query":"Foo"}`
	const cleanWriters = `{"symbol":"pkg/a.go::Counter","writers":[{"file_path":"pkg/a.go","line":4}],"shown":1,"total":1,"hidden":0,"truncated":false,"walk_incomplete":false,"unrecorded_sites":[]}`
	const cleanDeps = `{"items":[{"source_file":"pkg/a.go","target_file":"pkg/b.go"}],"hidden":0}`
	bin := installCompletenessStubDevmap(t, stubDir, completenessStatusJSON(true, ""), cleanExplore, cleanWriters, cleanDeps)
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	checkClean := func(name string, text string, resDegraded []string, isErr bool) {
		t.Helper()
		if isErr {
			t.Fatalf("%s failed: %s", name, text)
		}
		_, raw := decodeCompletenessEnvelope(t, text)
		for _, forbidden := range []string{"answer_is_partial", "completeness", "degraded", "stale"} {
			if _, exists := raw[forbidden]; exists {
				t.Errorf("%s: healthy response unexpectedly contains %q:\n%s", name, forbidden, text)
			}
		}
		if len(resDegraded) != 0 {
			t.Errorf("%s: healthy tools.Result.Degraded = %v, want empty", name, resDegraded)
		}
	}

	r1 := f.call(codeToolName, map[string]any{"kind": "explore", "query": "Foo"})
	checkClean("devcouncil_code", r1.Text, r1.Degraded, r1.IsError)

	r2 := f.call("devcouncil_code_extended", map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"})
	checkClean("devcouncil_code_extended", r2.Text, r2.Degraded, r2.IsError)

	r3 := f.reg.graphContext(context.Background(), callOf(t, map[string]any{"files": []string{"pkg/a.go"}}))
	checkClean("graph_context", r3.Text, r3.Degraded, r3.IsError)
}

// TestGraphCompletenessSanitizesCallSiteSamplesEverywhere verifies that raw
// call-site receiver samples never appear in completeness, degraded, or
// tools.Result.Degraded across codegraph and navigate paths.
func TestGraphCompletenessSanitizesCallSiteSamplesEverywhere(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	sampleNote := "2 call site(s) the resolver could not bind name a symbol this answer reached (" +
		leakMarker + ".secretRun) — an untyped receiver — so callers through them are not in it"
	rawNoteJSON, _ := json.Marshal(sampleNote)
	exploreJSON := fmt.Sprintf(`{"definitions":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false,"walk_incomplete":%s},"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false,"coverage_gap":%s},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},"budget":{"total":3000},"limit":10,"query":"Foo"}`, rawNoteJSON, rawNoteJSON)
	writersJSON := fmt.Sprintf(`{"symbol":"pkg/a.go::Counter","writers":[],"shown":0,"total":0,"hidden":0,"truncated":false,"walk_incomplete":%s,"unrecorded_sites":0}`, rawNoteJSON)
	depsJSON := fmt.Sprintf(`{"items":[{"source_file":"pkg/a.go","target_file":"pkg/b.go"}],"hidden":0,"walk_incomplete":%s}`, rawNoteJSON)
	degradedStatus := completenessStatusJSON(true, "1 call site(s) could not be bound ("+leakMarker+".idx) — an untyped receiver")

	f := newFixture(t)
	stubDir := t.TempDir()
	bin := installCompletenessStubDevmap(t, stubDir, degradedStatus, exploreJSON, writersJSON, depsJSON)
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{codeToolName, map[string]any{"kind": "explore", "query": "Foo"}},
		{"devcouncil_code_extended", map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"}},
	} {
		res := f.call(tc.name, tc.args)
		if res.IsError {
			t.Fatalf("%s failed: %s", tc.name, res.Text)
		}
		if strings.Contains(res.Text, leakMarker) {
			t.Errorf("%s: raw call-site sample leaked into JSON envelope:\n%s", tc.name, res.Text)
		}
		for _, d := range res.Degraded {
			if strings.Contains(d, leakMarker) {
				t.Errorf("%s: raw call-site sample leaked into tools.Result.Degraded: %q", tc.name, d)
			}
			// tools.Result.Degraded must stay concise for TUI inspector display.
			if len(d) > 120 {
				t.Errorf("%s: tools.Result.Degraded entry is too verbose for TUI (%d bytes): %q", tc.name, len(d), d)
			}
		}
		env, _ := decodeCompletenessEnvelope(t, res.Text)
		if !env.AnswerIsPartial || env.Completeness == nil {
			t.Fatalf("%s: expected partial completeness summary:\n%s", tc.name, res.Text)
		}
		for _, wantReason := range []string{"walk_incomplete", "index_degraded", "source_withheld"} {
			if !slices.Contains(env.Completeness.Reasons, wantReason) {
				t.Errorf("%s: completeness.reasons = %v, want %q", tc.name, env.Completeness.Reasons, wantReason)
			}
		}
		if strings.Contains(env.Completeness.IndexDegradedReason, leakMarker) {
			t.Errorf("%s: index_degraded_reason leaked sample: %q", tc.name, env.Completeness.IndexDegradedReason)
		}
		if !strings.Contains(strings.Join(env.Degraded, "\n"), WithheldCallSiteSample) {
			t.Errorf("%s: expected sanitized marker in envelope degraded: %v", tc.name, env.Degraded)
		}
	}

	// Verify payload() in navigate.go also sanitizes and keeps Result.Degraded concise.
	pRes := payload(map[string]any{"files": []any{}}, []string{partialAnswerPrefix + sampleNote}, true)
	if strings.Contains(pRes.Text, leakMarker) {
		t.Errorf("payload: raw call-site sample leaked into JSON:\n%s", pRes.Text)
	}
	for _, d := range pRes.Degraded {
		if strings.Contains(d, leakMarker) {
			t.Errorf("payload: raw call-site sample leaked into Result.Degraded: %q", d)
		}
		if len(d) > 120 {
			t.Errorf("payload: Result.Degraded entry too verbose for TUI (%d bytes): %q", len(d), d)
		}
	}
}

// TestGraphCompletenessPolymorphicParsersAndStalePayload verifies shared
// polymorphic JSON parsing semantics (used by both codegraph.go and
// writeimpact.go), coverage_gap extraction, and stale-only payload handling.
func TestGraphCompletenessPolymorphicParsersAndStalePayload(t *testing.T) {
	countCases := []struct {
		raw  string
		want int
	}{
		{``, 0},
		{`null`, 0},
		{`0`, 0},
		{`-2`, 0},
		{`[]`, 0},
		{`3`, 3},
		{`[{"file_path":"a.go"},{"file_path":"b.go"}]`, 2},
	}
	for _, tc := range countCases {
		if got := countJSONValueItems([]byte(tc.raw)); got != tc.want {
			t.Errorf("countJSONValueItems(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	truthyCases := []struct {
		raw  string
		want bool
	}{
		{``, false},
		{`null`, false},
		{`false`, false},
		{`""`, false},
		{`"   "`, false},
		{`[]`, false},
		{`{}`, false},
		{`true`, true},
		{`"stopped at depth 1"`, true},
		{`["gap"]`, true},
		{`{"nested":["gap"]}`, true},
	}
	for _, tc := range truthyCases {
		if got := jsonValueTruthy([]byte(tc.raw)); got != tc.want {
			t.Errorf("jsonValueTruthy(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	// coverage_gap alone marks the answer partial with walk_incomplete.
	var c graphCompletenessCollector
	c.observeNode(map[string]any{"coverage_gap": "some languages lack a call extractor"})
	rep := c.report()
	if !rep.Partial || rep.Summary == nil || !slices.Contains(rep.Summary.Reasons, completenessReasonWalkIncomplete) {
		t.Fatalf("coverage_gap report = %+v, want walk_incomplete reason", rep)
	}

	// payload with stale=true and empty degraded still marks answer_is_partial.
	staleRes := payload(map[string]any{"files": []any{}}, nil, true)
	env, _ := decodeCompletenessEnvelope(t, staleRes.Text)
	if !env.AnswerIsPartial || !env.Stale || env.Completeness == nil || !slices.Contains(env.Completeness.Reasons, completenessReasonStaleIndex) {
		t.Fatalf("stale-only payload = %+v\n%s", env, staleRes.Text)
	}
	if len(staleRes.Degraded) == 0 {
		t.Fatalf("stale-only payload left tools.Result.Degraded empty")
	}
}
