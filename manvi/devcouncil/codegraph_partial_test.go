package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type completenessStub struct {
	dir string
	reg *Registry
}

func newCompletenessStub(t *testing.T) *completenessStub {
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
	s := &completenessStub{
		dir: dir,
		reg: &Registry{
			deps:    Deps{Root: dir, Map: devmap.New(bin, dir)},
			session: &Session{},
		},
	}
	s.setStatus(t, 7, true, "")
	return s
}

func (s *completenessStub) setStatus(t *testing.T, generation int, fresh bool, degradedReason string) {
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
		`"generation_id":%d,"node_count":10,"edge_count":20,"is_fresh":%t%s,`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true,"ask_evidence":true}}`,
		devmap.HostContractVersion, generation, fresh, degradedField)
	s.setReply(t, "status", doc)
}

func (s *completenessStub) setReply(t *testing.T, cmd, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, cmd+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *completenessStub) callCode(t *testing.T, args map[string]any) (tools.Result, map[string]any) {
	t.Helper()
	res := s.reg.codeQuery(context.Background(), callOf(t, args))
	if res.IsError {
		t.Fatalf("codeQuery(%v) failed: %s", args, res.Text)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
		t.Fatalf("unmarshal codeQuery response: %v\n%s", err, res.Text)
	}
	return res, env
}

func (s *completenessStub) callExtended(t *testing.T, args map[string]any) (tools.Result, map[string]any) {
	t.Helper()
	res := s.reg.codeExtendedQuery(context.Background(), callOf(t, args))
	if res.IsError {
		t.Fatalf("codeExtendedQuery(%v) failed: %s", args, res.Text)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
		t.Fatalf("unmarshal codeExtendedQuery response: %v\n%s", err, res.Text)
	}
	return res, env
}

func TestCodeQueryCompletenessPropagatesAllFiveGapClasses(t *testing.T) {
	cases := []struct {
		name               string
		extended           bool
		cmd                string
		args               map[string]any
		fresh              bool
		degradedReason     string
		reply              string
		wantDegradedSubstr string
		wantIndexDegraded  string
	}{
		{
			name:               "core nested truncated true",
			cmd:                "explore",
			args:               map[string]any{"kind": "explore", "query": "Foo"},
			fresh:              true,
			reply:              `{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false},"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":5,"hidden":5,"tokens_used":20,"truncated":true}}}`,
			wantDegradedSubstr: "truncated",
		},
		{
			name:               "core nested walk_incomplete string",
			cmd:                "explore",
			args:               map[string]any{"kind": "explore", "query": "Foo"},
			fresh:              true,
			reply:              `{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false},"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":"the walk did not complete: stopped at depth 2"}}}`,
			wantDegradedSubstr: "stopped at depth 2",
		},
		{
			name:               "core walk_incomplete boolean true",
			cmd:                "impact",
			args:               map[string]any{"kind": "impact", "query": "Foo"},
			fresh:              true,
			reply:              `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":true}`,
			wantDegradedSubstr: "incomplete",
		},
		{
			name:               "core coverage_gap string",
			cmd:                "ask",
			args:               map[string]any{"kind": "ask_evidence", "query": "how does Foo work"},
			fresh:              true,
			reply:              `{"files":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"coverage_gap":"the analysis is partial: 2 file(s) failed to parse"}`,
			wantDegradedSubstr: "2 file(s) failed to parse",
		},
		{
			name:               "extended truncated true",
			extended:           true,
			cmd:                "writers",
			args:               map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"},
			fresh:              true,
			reply:              `{"symbol":"pkg/a.go::Counter","writers":[],"shown":0,"total":10,"hidden":10,"truncated":true,"walk_incomplete":false,"unrecorded_sites":0}`,
			wantDegradedSubstr: "truncated",
		},
		{
			name:               "extended walk_incomplete boolean true",
			extended:           true,
			cmd:                "access",
			args:               map[string]any{"kind": "access", "query": "pkg/a.go::Counter"},
			fresh:              true,
			reply:              `{"symbol":"pkg/a.go::Counter","reads":[],"writes":[],"writers":[],"truncated":false,"walk_incomplete":true,"unrecorded_sites":0}`,
			wantDegradedSubstr: "incomplete",
		},
		{
			name:               "extended unrecorded_sites positive integer",
			extended:           true,
			cmd:                "writers",
			args:               map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"},
			fresh:              true,
			reply:              `{"symbol":"pkg/a.go::Counter","writers":[],"truncated":false,"walk_incomplete":false,"unrecorded_sites":3}`,
			wantDegradedSubstr: "3 unrecorded site(s)",
		},
		{
			name:               "extended unrecorded_sites non-empty array",
			extended:           true,
			cmd:                "access",
			args:               map[string]any{"kind": "access", "query": "pkg/a.go::Counter"},
			fresh:              true,
			reply:              `{"symbol":"pkg/a.go::Counter","reads":[],"writes":[],"writers":[],"truncated":false,"walk_incomplete":false,"unrecorded_sites":[{"file_path":"pkg/a.go","line":8},{"file_path":"pkg/b.go","line":14}]}`,
			wantDegradedSubstr: "2 unrecorded site(s)",
		},
		{
			name:               "core stale index",
			cmd:                "impact",
			args:               map[string]any{"kind": "impact", "query": "Foo"},
			fresh:              false,
			reply:              `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":false}`,
			wantDegradedSubstr: "stale",
		},
		{
			name:               "extended stale index",
			extended:           true,
			cmd:                "skeleton",
			args:               map[string]any{"kind": "skeleton", "file": "pkg/a.go"},
			fresh:              false,
			reply:              `{"file":"pkg/a.go","items":[],"truncated":false}`,
			wantDegradedSubstr: "stale",
		},
		{
			name:               "core degraded index reason",
			cmd:                "impact",
			args:               map[string]any{"kind": "impact", "query": "Foo"},
			fresh:              true,
			degradedReason:     "parser fallback on 2 files",
			reply:              `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false}`,
			wantDegradedSubstr: "parser fallback on 2 files",
			wantIndexDegraded:  "parser fallback on 2 files",
		},
		{
			name:               "extended degraded index reason",
			extended:           true,
			cmd:                "writers",
			args:               map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"},
			fresh:              true,
			degradedReason:     "partial symbol extraction",
			reply:              `{"symbol":"pkg/a.go::Counter","writers":[],"truncated":false,"walk_incomplete":false,"unrecorded_sites":0}`,
			wantDegradedSubstr: "partial symbol extraction",
			wantIndexDegraded:  "partial symbol extraction",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newCompletenessStub(t)
			s.setStatus(t, 7, tc.fresh, tc.degradedReason)
			s.setReply(t, tc.cmd, tc.reply)

			var res tools.Result
			var env map[string]any
			if tc.extended {
				res, env = s.callExtended(t, tc.args)
			} else {
				res, env = s.callCode(t, tc.args)
			}

			if partial, _ := env["answer_is_partial"].(bool); !partial {
				t.Errorf("answer_is_partial = %v, want true\n%s", env["answer_is_partial"], res.Text)
			}
			rawDegraded, _ := env["degraded"].([]any)
			if len(rawDegraded) == 0 {
				t.Errorf("envelope degraded is empty, want non-empty\n%s", res.Text)
			}
			if len(res.Degraded) == 0 {
				t.Errorf("tools.Result.Degraded is empty, want non-empty")
			}
			joined := strings.Join(res.Degraded, "\n")
			if !strings.Contains(strings.ToLower(joined), strings.ToLower(tc.wantDegradedSubstr)) {
				t.Errorf("Result.Degraded = %v, want substring %q", res.Degraded, tc.wantDegradedSubstr)
			}
			if tc.wantIndexDegraded != "" {
				if got, _ := env["index_degraded_reason"].(string); got != tc.wantIndexDegraded {
					t.Errorf("index_degraded_reason = %q, want %q\n%s", got, tc.wantIndexDegraded, res.Text)
				}
			} else if _, exists := env["index_degraded_reason"]; exists {
				t.Errorf("index_degraded_reason unexpectedly present: %v", env["index_degraded_reason"])
			}
		})
	}
}

func TestCodeQueryCompletenessHealthyControlsHaveNoFalsePositives(t *testing.T) {
	cases := []struct {
		name     string
		extended bool
		cmd      string
		args     map[string]any
		reply    string
	}{
		{
			name:  "core healthy with false and null completeness fields",
			cmd:   "impact",
			args:  map[string]any{"kind": "impact", "query": "Foo"},
			reply: `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":null,"coverage_gap":"","unrecorded_sites":0}`,
		},
		{
			name:  "core healthy with false walk_incomplete and empty unrecorded_sites array",
			cmd:   "explore",
			args:  map[string]any{"kind": "explore", "query": "Foo"},
			reply: `{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":false,"unrecorded_sites":[]},"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":"   "}}}`,
		},
		{
			name:     "extended healthy writers with zero unrecorded_sites",
			extended: true,
			cmd:      "writers",
			args:     map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"},
			reply:    `{"symbol":"pkg/a.go::Counter","writers":[{"file_path":"pkg/a.go","line":5}],"shown":1,"total":1,"hidden":0,"truncated":false,"walk_incomplete":false,"unrecorded_sites":0}`,
		},
		{
			name:     "extended healthy access with empty unrecorded_sites array",
			extended: true,
			cmd:      "access",
			args:     map[string]any{"kind": "access", "query": "pkg/a.go::Counter"},
			reply:    `{"symbol":"pkg/a.go::Counter","reads":[],"writes":[],"writers":[],"shown":0,"total":0,"hidden":0,"truncated":false,"walk_incomplete":null,"unrecorded_sites":[]}`,
		},
		{
			name:     "extended healthy skeleton",
			extended: true,
			cmd:      "skeleton",
			args:     map[string]any{"kind": "skeleton", "file": "pkg/a.go"},
			reply:    `{"file":"pkg/a.go","items":[{"file_path":"pkg/a.go","signature":"func Ok()"}],"truncated":false}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newCompletenessStub(t)
			s.setStatus(t, 7, true, "")
			s.setReply(t, tc.cmd, tc.reply)

			var res tools.Result
			var env map[string]any
			if tc.extended {
				res, env = s.callExtended(t, tc.args)
			} else {
				res, env = s.callCode(t, tc.args)
			}

			if _, exists := env["answer_is_partial"]; exists {
				t.Errorf("healthy query unexpectedly set answer_is_partial: %s", res.Text)
			}
			if _, exists := env["degraded"]; exists {
				t.Errorf("healthy query unexpectedly set degraded: %s", res.Text)
			}
			if _, exists := env["index_degraded_reason"]; exists {
				t.Errorf("healthy query unexpectedly set index_degraded_reason: %s", res.Text)
			}
			if len(res.Degraded) != 0 {
				t.Errorf("healthy query unexpectedly populated Result.Degraded: %v", res.Degraded)
			}
		})
	}
}

func TestCodeQueryCompletenessSanitizesCallSiteSamplesInPropagatedNotes(t *testing.T) {
	s := newCompletenessStub(t)
	s.setStatus(t, 7, true, "")
	secret := "TOPSECRET_RECEIVER_TOKEN_991"
	s.setReply(t, "explore", fmt.Sprintf(
		`{"definitions":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"walk_incomplete":"1 call site(s) the resolver could not bind name a symbol this answer reached (%s.run) — an untyped receiver — so callers through them are not in it"},`+
			`"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":0,"truncated":false,"coverage_gap":"2 call site(s) inside what this answer walked could not be bound (%s.write), so what they call is not in it"}}}`,
		secret, secret,
	))

	res, env := s.callCode(t, map[string]any{"kind": "explore", "query": "Foo"})
	if partial, _ := env["answer_is_partial"].(bool); !partial {
		t.Fatalf("expected answer_is_partial=true:\n%s", res.Text)
	}
	if strings.Contains(res.Text, secret) {
		t.Fatalf("secret token leaked into response envelope:\n%s", res.Text)
	}
	joined := strings.Join(res.Degraded, "\n")
	if strings.Contains(joined, secret) {
		t.Fatalf("secret token leaked into tools.Result.Degraded: %v", res.Degraded)
	}
	if !strings.Contains(joined, withheldLabels) {
		t.Errorf("expected withheld marker %q in Result.Degraded: %v", withheldLabels, res.Degraded)
	}
	if !strings.Contains(joined, "1 call site(s)") || !strings.Contains(joined, "2 call site(s)") {
		t.Errorf("expected propagated sanitized walk_incomplete and coverage_gap notes in Result.Degraded: %v", res.Degraded)
	}
}

func TestCodeQueryCompletenessPreservesRealExploreHoistingAndWalkIncompleteCount(t *testing.T) {
	s := newCompletenessStub(t)
	s.setStatus(t, 4, true, "")
	s.setReply(t, "explore", realExplore(t))

	res, env := s.callCode(t, map[string]any{"kind": "explore", "query": "codeQuery"})
	if partial, _ := env["answer_is_partial"].(bool); !partial {
		t.Fatalf("realExplore has truncated=true and walk_incomplete strings; expected answer_is_partial=true")
	}
	joined := strings.Join(res.Degraded, "\n")
	if !strings.Contains(joined, "truncated") || !strings.Contains(joined, "stopped at depth 2") {
		t.Errorf("realExplore Result.Degraded missing propagated completeness notes: %v", res.Degraded)
	}
	if got := strings.Count(res.Text, sharedFreshness); got != 1 {
		t.Errorf("source_freshness reason appears %d times, want 1", got)
	}
	if got := strings.Count(res.Text, "walk_incomplete"); got != 5 {
		t.Errorf("walk_incomplete fields = %d, want 5", got)
	}
}
