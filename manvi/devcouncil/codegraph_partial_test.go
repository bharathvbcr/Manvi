package devcouncil

// Cases carried over from #520 (closed as superseded by #528): #528 covers
// the same five gap classes through devcouncil_code explore and
// devcouncil_code_extended writers. These add the shapes it does not reach:
// a boolean walk_incomplete, coverage_gap through ask_evidence, the access
// and skeleton kinds, unrecorded_sites as an array, healthy answers whose
// completeness fields are null, empty or blank, and the real explore fixture.

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type partialStub struct {
	dir string
	reg *Registry
}

func newPartialStub(t *testing.T) *partialStub {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmap")
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = \"--help\" ]; then\n" +
		"  printf 'Usage: devmap %s [OPTIONS]\\n  --depth <N>\\n  --budget <N>\\n  --limit <N>\\n' \"$1\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"cmd=\"$1\"\n" +
		"if [ \"$cmd\" = \"--json\" ]; then\n" +
		"  cmd=\"$2\"\n" +
		"fi\n" +
		"if [ -f \"" + dir + "/$cmd.json\" ]; then\n" +
		"  cat \"" + dir + "/$cmd.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	s := &partialStub{
		dir: dir,
		reg: &Registry{
			deps:    Deps{Root: dir, Map: devmap.New(bin, dir)},
			session: &Session{},
		},
	}
	s.setStatus(t, true, "")
	return s
}

func (s *partialStub) setStatus(t *testing.T, fresh bool, degradedReason string) {
	t.Helper()
	degradedField := ""
	if degradedReason != "" {
		quoted, err := json.Marshal(degradedReason)
		if err != nil {
			t.Fatal(err)
		}
		degradedField = fmt.Sprintf(`,"degraded_reason":%s`, quoted)
	}
	doc := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":7,"node_count":10,"edge_count":20,"is_fresh":%t%s,`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true,"ask_evidence":true}}`,
		devmap.HostContractVersion, fresh, degradedField)
	s.setReply(t, "status", doc)
}

func (s *partialStub) setReply(t *testing.T, cmd, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, cmd+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *partialStub) call(t *testing.T, extended bool, args map[string]any) (tools.Result, map[string]any) {
	t.Helper()
	var res tools.Result
	if extended {
		res = s.reg.codeExtendedQuery(context.Background(), callOf(t, args))
	} else {
		res = s.reg.codeQuery(context.Background(), callOf(t, args))
	}
	if res.IsError {
		t.Fatalf("query %v failed: %s", args, res.Text)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
		t.Fatalf("unmarshal response: %v\n%s", err, res.Text)
	}
	return res, env
}

func envelopeStrings(env map[string]any, key string) []string {
	raw, _ := env[key].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestCodeQueryCompletenessCarriesEveryGapShape(t *testing.T) {
	cases := []struct {
		name              string
		extended          bool
		cmd               string
		args              map[string]any
		fresh             bool
		degradedReason    string
		reply             string
		wantReason        string
		wantNoteSubstr    string
		wantIndexDegraded string
	}{
		{
			name:           "core nested truncated true",
			cmd:            "explore",
			args:           map[string]any{"kind": "explore", "query": "Foo"},
			fresh:          true,
			reply:          `{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false},"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":5,"hidden":5,"tokens_used":20,"truncated":true}}}`,
			wantReason:     completenessReasonTruncated,
			wantNoteSubstr: "truncated",
		},
		{
			name:           "core walk_incomplete boolean true",
			cmd:            "impact",
			args:           map[string]any{"kind": "impact", "query": "Foo"},
			fresh:          true,
			reply:          `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":true}`,
			wantReason:     completenessReasonWalkIncomplete,
			wantNoteSubstr: "did not complete",
		},
		{
			name:           "core coverage_gap string through ask_evidence",
			cmd:            "ask",
			args:           map[string]any{"kind": "ask_evidence", "query": "how does Foo work"},
			fresh:          true,
			reply:          `{"files":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"coverage_gap":"the analysis is partial: 2 file(s) failed to parse"}`,
			wantReason:     completenessReasonWalkIncomplete,
			wantNoteSubstr: "2 file(s) failed to parse",
		},
		{
			name:           "extended access walk_incomplete string reason",
			extended:       true,
			cmd:            "access",
			args:           map[string]any{"kind": "access", "query": "pkg/a.go::Counter"},
			fresh:          true,
			reply:          `{"symbol":"pkg/a.go::Counter","reads":[],"writes":[],"writers":[],"truncated":false,"walk_incomplete":"depth limit reached","unrecorded_sites":0}`,
			wantReason:     completenessReasonWalkIncomplete,
			wantNoteSubstr: "depth limit reached",
		},
		{
			name:           "extended writers unrecorded_sites positive integer",
			extended:       true,
			cmd:            "writers",
			args:           map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"},
			fresh:          true,
			reply:          `{"symbol":"pkg/a.go::Counter","writers":[],"truncated":false,"walk_incomplete":null,"unrecorded_sites":3}`,
			wantReason:     completenessReasonUnrecordedSites,
			wantNoteSubstr: "3 unrecorded site(s)",
		},
		{
			name:           "extended access unrecorded_sites non-empty array",
			extended:       true,
			cmd:            "access",
			args:           map[string]any{"kind": "access", "query": "pkg/a.go::Counter"},
			fresh:          true,
			reply:          `{"symbol":"pkg/a.go::Counter","reads":[],"writes":[],"writers":[],"truncated":false,"walk_incomplete":null,"unrecorded_sites":[{"file_path":"pkg/a.go","line":8},{"file_path":"pkg/b.go","line":14}]}`,
			wantReason:     completenessReasonUnrecordedSites,
			wantNoteSubstr: "2 unrecorded site(s)",
		},
		{
			name:           "core impact stale index",
			cmd:            "impact",
			args:           map[string]any{"kind": "impact", "query": "Foo"},
			fresh:          false,
			reply:          `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":null}`,
			wantReason:     completenessReasonStaleIndex,
			wantNoteSubstr: "older than the working tree",
		},
		{
			name:           "extended skeleton stale index",
			extended:       true,
			cmd:            "skeleton",
			args:           map[string]any{"kind": "skeleton", "file": "pkg/a.go"},
			fresh:          false,
			reply:          `{"file":"pkg/a.go","items":[],"truncated":false}`,
			wantReason:     completenessReasonStaleIndex,
			wantNoteSubstr: "older than the working tree",
		},
		{
			name:              "core impact degraded index reason",
			cmd:               "impact",
			args:              map[string]any{"kind": "impact", "query": "Foo"},
			fresh:             true,
			degradedReason:    "parser fallback on 2 files",
			reply:             `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false}`,
			wantReason:        completenessReasonIndexDegraded,
			wantNoteSubstr:    "parser fallback on 2 files",
			wantIndexDegraded: "parser fallback on 2 files",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPartialStub(t)
			s.setStatus(t, tc.fresh, tc.degradedReason)
			s.setReply(t, tc.cmd, tc.reply)
			res, env := s.call(t, tc.extended, tc.args)

			if partial, _ := env["answer_is_partial"].(bool); !partial {
				t.Errorf("answer_is_partial = %v, want true\n%s", env["answer_is_partial"], res.Text)
			}
			completeness, _ := env["completeness"].(map[string]any)
			if completeness == nil {
				t.Fatalf("completeness missing, want reason %q\n%s", tc.wantReason, res.Text)
			}
			var reasons []string
			for _, r := range completeness["reasons"].([]any) {
				reasons = append(reasons, r.(string))
			}
			if !slices.Contains(reasons, tc.wantReason) {
				t.Errorf("completeness.reasons = %v, want %q", reasons, tc.wantReason)
			}
			notes := envelopeStrings(env, "degraded")
			if !strings.Contains(strings.ToLower(strings.Join(notes, "\n")), strings.ToLower(tc.wantNoteSubstr)) {
				t.Errorf("envelope degraded = %v, want substring %q", notes, tc.wantNoteSubstr)
			}
			if len(res.Degraded) == 0 {
				t.Errorf("tools.Result.Degraded is empty, want a summary")
			}
			if got, _ := completeness["index_degraded_reason"].(string); got != tc.wantIndexDegraded {
				t.Errorf("completeness.index_degraded_reason = %q, want %q", got, tc.wantIndexDegraded)
			}
			if _, top := env["index_degraded_reason"]; top {
				t.Errorf("index_degraded_reason belongs under completeness, not at the top level:\n%s", res.Text)
			}
		})
	}
}

func TestCodeQueryCompletenessNullEmptyAndBlankFieldsAreHealthy(t *testing.T) {
	cases := []struct {
		name     string
		extended bool
		cmd      string
		args     map[string]any
		reply    string
	}{
		{
			name:  "core null walk_incomplete, empty coverage_gap, zero unrecorded_sites",
			cmd:   "impact",
			args:  map[string]any{"kind": "impact", "query": "Foo"},
			reply: `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":null,"coverage_gap":"","unrecorded_sites":0}`,
		},
		{
			name:  "core blank walk_incomplete and empty unrecorded_sites array",
			cmd:   "explore",
			args:  map[string]any{"kind": "explore", "query": "Foo"},
			reply: `{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":false,"unrecorded_sites":[]},"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":"   "}}}`,
		},
		{
			name:     "extended writers with zero unrecorded_sites",
			extended: true,
			cmd:      "writers",
			args:     map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"},
			reply:    `{"symbol":"pkg/a.go::Counter","writers":[{"file_path":"pkg/a.go","line":5}],"shown":1,"total":1,"hidden":0,"truncated":false,"walk_incomplete":null,"unrecorded_sites":0}`,
		},
		{
			name:     "extended access with null walk_incomplete and empty unrecorded_sites array",
			extended: true,
			cmd:      "access",
			args:     map[string]any{"kind": "access", "query": "pkg/a.go::Counter"},
			reply:    `{"symbol":"pkg/a.go::Counter","reads":[],"writes":[],"writers":[],"shown":0,"total":0,"hidden":0,"truncated":false,"walk_incomplete":null,"unrecorded_sites":[]}`,
		},
		{
			name:     "extended skeleton",
			extended: true,
			cmd:      "skeleton",
			args:     map[string]any{"kind": "skeleton", "file": "pkg/a.go"},
			reply:    `{"file":"pkg/a.go","items":[{"file_path":"pkg/a.go","signature":"func Ok()"}],"truncated":false}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPartialStub(t)
			s.setReply(t, tc.cmd, tc.reply)
			res, env := s.call(t, tc.extended, tc.args)
			for _, key := range []string{"answer_is_partial", "degraded", "completeness", "stale", "index_degraded_reason"} {
				if _, exists := env[key]; exists {
					t.Errorf("healthy answer carries %q:\n%s", key, res.Text)
				}
			}
			if len(res.Degraded) != 0 {
				t.Errorf("healthy answer populated Result.Degraded: %v", res.Degraded)
			}
		})
	}
}

func TestCodeQueryCompletenessSanitizesWalkAndCoverageNotes(t *testing.T) {
	s := newPartialStub(t)
	secret := "TOPSECRET_RECEIVER_TOKEN_991"
	s.setReply(t, "explore", fmt.Sprintf(
		`{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":"1 call site(s) the resolver could not bind name a symbol this answer reached (%s.run) — an untyped receiver — so callers through them are not in it"},`+
			`"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"coverage_gap":"2 call site(s) inside what this answer walked could not be bound (%s.write), so what they call is not in it"}}}`,
		secret, secret,
	))

	res, env := s.call(t, false, map[string]any{"kind": "explore", "query": "Foo"})
	if partial, _ := env["answer_is_partial"].(bool); !partial {
		t.Fatalf("expected answer_is_partial=true:\n%s", res.Text)
	}
	if strings.Contains(res.Text, secret) {
		t.Fatalf("call-site sample leaked into the envelope:\n%s", res.Text)
	}
	if joined := strings.Join(res.Degraded, "\n"); strings.Contains(joined, secret) {
		t.Fatalf("call-site sample leaked into tools.Result.Degraded: %v", res.Degraded)
	}
	notes := strings.Join(envelopeStrings(env, "degraded"), "\n")
	if !strings.Contains(notes, withheldLabels) {
		t.Errorf("expected withheld marker %q in envelope degraded: %s", withheldLabels, notes)
	}
	if !strings.Contains(notes, "1 call site(s)") || !strings.Contains(notes, "2 call site(s)") {
		t.Errorf("walk_incomplete and coverage_gap notes were not both kept: %s", notes)
	}
}

func TestCodeQueryCompletenessOnRealExploreKeepsHoistingAndEnvelopes(t *testing.T) {
	s := newPartialStub(t)
	s.setReply(t, "explore", realExplore(t))

	res, env := s.call(t, false, map[string]any{"kind": "explore", "query": "codeQuery"})
	if partial, _ := env["answer_is_partial"].(bool); !partial {
		t.Fatalf("realExplore has truncated=true and walk_incomplete strings; expected answer_is_partial=true")
	}
	completeness, _ := env["completeness"].(map[string]any)
	reasons, _ := completeness["reasons"].([]any)
	for _, want := range []string{completenessReasonTruncated, completenessReasonWalkIncomplete} {
		if !slices.Contains(reasons, any(want)) {
			t.Errorf("completeness.reasons = %v, want %q", reasons, want)
		}
	}
	if notes := strings.Join(envelopeStrings(env, "degraded"), "\n"); !strings.Contains(notes, "stopped at depth 2") {
		t.Errorf("realExplore walk_incomplete prose missing from envelope degraded: %s", notes)
	}
	if got := strings.Count(res.Text, sharedFreshness); got != 1 {
		t.Errorf("source_freshness reason appears %d times, want 1", got)
	}
	if got := strings.Count(res.Text, `"walk_incomplete":`); got != 5 {
		t.Errorf("walk_incomplete fields = %d, want 5", got)
	}
}

func TestCodeQueryResponseSerializesCompletenessFlagsBeforeAnswer(t *testing.T) {
	s := newPartialStub(t)
	s.setStatus(t, false, "parser fallback on 1 file")
	s.setReply(t, "impact", `{"items":[],"resolution":"Available","shown":0,"total":5,"hidden":5,"tokens_used":20,"truncated":true,"walk_incomplete":true}`)

	res, _ := s.call(t, false, map[string]any{"kind": "impact", "query": "Foo"})
	answerIdx := strings.Index(res.Text, `"answer":`)
	if answerIdx < 0 {
		t.Fatalf("response missing \"answer\":\n%s", res.Text)
	}
	for _, key := range []string{`"answer_is_partial":`, `"completeness":`, `"degraded":`, `"stale":`} {
		idx := strings.Index(res.Text, key)
		if idx < 0 {
			t.Errorf("response missing %s:\n%s", key, res.Text)
			continue
		}
		if idx >= answerIdx {
			t.Errorf("%s (offset %d) must precede \"answer\": (offset %d)\n%s", key, idx, answerIdx, res.Text)
		}
	}
}
