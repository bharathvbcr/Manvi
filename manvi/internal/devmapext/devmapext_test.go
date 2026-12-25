package devmapext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestValidateAndArgsAll9Kinds(t *testing.T) {
	cases := []struct {
		name      string
		in        Query
		bounds    Bounds
		wantFirst string
		wantHas   string
	}{
		{"blast", Query{Kind: QueryBlast, Since: "HEAD~1", Depth: 2}, Bounds{MaxDepth: 8}, "blast", "--since"},
		{"suspects", Query{Kind: QuerySuspects, Query: "Foo", Since: "HEAD~2"}, Bounds{}, "suspects", "Foo"},
		{"skeleton", Query{Kind: QuerySkeleton, Query: "a.go"}, Bounds{DefaultBudget: 3000}, "skeleton", "--budget 3000 a.go"},
		{"literals", Query{Kind: QueryLiterals, Query: "--flag", Exact: true}, Bounds{}, "literals", "--exact -- --flag"},
		{"doc_drift", Query{Kind: QueryDocDrift, Targets: []string{"README.md"}}, Bounds{}, "doc-drift", "README.md"},
		{"routes", Query{Kind: QueryRoutes, Query: "/v1"}, Bounds{}, "routes", "--filter /v1"},
		{"api_impact", Query{Kind: QueryAPIImpact, Query: "GET /v1"}, Bounds{}, "api-impact", "GET /v1"},
		{"cypher", Query{Kind: QueryCypher, Query: "MATCH (a) RETURN a", Limit: 5}, Bounds{}, "cypher", "--limit 5"},
		{"preview", Query{Kind: QueryPreview, File: "a.go", Content: "package a\n", MinConfidence: 0.7}, Bounds{}, "preview", "--min-confidence 0.7"},
		{"access", Query{Kind: QueryAccess, Query: "pkg/a.go::Counter", Depth: 2, Budget: 2000}, Bounds{MaxDepth: 8}, "access", "--depth 2 --budget 2000 pkg/a.go::Counter"},
		{"writers", Query{Kind: QueryWriters, Query: "pkg/a.go::Counter", Limit: 25}, Bounds{}, "writers", "--limit 25 pkg/a.go::Counter"},
		{"clones", Query{Kind: QueryClones, File: "pkg/a.go", Budget: 1500}, Bounds{}, "clones", "--json --budget 1500 --path pkg/a.go"},
		{"clones_whole_repo", Query{Kind: QueryClones}, Bounds{}, "clones", "--root /repo --json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !IsExtendedKind(tc.in.Kind) {
				t.Fatalf("IsExtendedKind(%q) = false", tc.in.Kind)
			}
			q, err := Validate(tc.in, tc.bounds)
			if err != nil {
				t.Fatalf("Validate(%s): %v", tc.name, err)
			}
			args := Args("/repo", q)
			if len(args) == 0 || args[0] != tc.wantFirst {
				t.Fatalf("args[0] = %v, want %q", args, tc.wantFirst)
			}
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, tc.wantHas) {
				t.Fatalf("args %q missing %q", joined, tc.wantHas)
			}
		})
	}
}

func TestValidateRejectsInvalidInputs(t *testing.T) {
	bad := []Query{
		{Kind: QueryBlast},
		{Kind: QueryBlast, Since: "HEAD~1", At: "a.go:1"},
		{Kind: QueryBlast, Since: "--evil"},
		{Kind: QueryBlast, Since: "HEAD~1", Depth: 9},
		{Kind: QuerySuspects, Query: "sym"},
		{Kind: QuerySkeleton},
		{Kind: QueryLiterals},
		{Kind: QueryAPIImpact},
		{Kind: QueryCypher},
		{Kind: QueryPreview, File: "a.go"},
		{Kind: QueryPreview, File: "a.go", Content: "bad\x00nul"},
		{Kind: QueryAccess},
		{Kind: QueryAccess, Query: "--evil"},
		{Kind: QueryWriters},
		{Kind: QueryWriters, Query: "--evil"},
		{Kind: "unknown"},
	}
	for _, q := range bad {
		if _, err := Validate(q, Bounds{MaxDepth: 8}); err == nil {
			t.Errorf("Validate(%+v) succeeded, want error", q)
		}
	}
}

func TestLimitedBufferCapsAndFlagsOverflow(t *testing.T) {
	b := NewLimitedBuffer(5)
	n, err := b.Write([]byte("abc"))
	if err != nil || n != 3 || b.Overflow() {
		t.Fatalf("first write: n=%d err=%v overflow=%v", n, err, b.Overflow())
	}
	n, err = b.Write([]byte("defgh"))
	if err != nil || n != 5 || !b.Overflow() {
		t.Fatalf("second write: n=%d err=%v overflow=%v", n, err, b.Overflow())
	}
	if got := b.String(); got != "abcde" {
		t.Fatalf("String() = %q, want %q", got, "abcde")
	}
}

func TestRunEnforcesBoundsAndProcessGroupTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	dir := t.TempDir()
	statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":3,"node_count":1,"edge_count":1,"is_fresh":true}`, devmap.HostContractVersion)

	writeStub := func(name, body string) *devmap.Client {
		bin := filepath.Join(dir, name)
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then\n" +
			"  printf '%s\\n' '" + statusJSON + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			body + "\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		return devmap.New(bin, dir)
	}

	t.Run("success", func(t *testing.T) {
		c := writeStub("devmap-ok", `printf '{"routes":[]}\n'`)
		res, err := Run(context.Background(), c, Query{Kind: QueryRoutes})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if string(res.Data) != `{"routes":[]}` || res.Index == nil || res.Index.GenerationID != 3 {
			t.Fatalf("unexpected result: data=%s index=%+v", res.Data, res.Index)
		}
	})

	t.Run("stdout overflow rejected", func(t *testing.T) {
		c := writeStub("devmap-big", `printf '{"routes":"'; head -c 1100000 /dev/zero | tr '\0' 'a'; printf '"}\n'`)
		_, err := Run(context.Background(), c, Query{Kind: QueryRoutes})
		if err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("expected overflow error, got: %v", err)
		}
	})

	t.Run("cli stdout overflow rejected", func(t *testing.T) {
		c := writeStub("devmap-big-cli", `if [ "$2" = "--help" ]; then exit 0; fi; head -c 1100000 /dev/zero | tr '\0' 'a'`)
		_, err := Run(context.Background(), c, Query{Kind: QueryClones})
		if err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("expected overflow error, got: %v", err)
		}
	})

	t.Run("timeout cancels process group", func(t *testing.T) {
		c := writeStub("devmap-hang", `sleep 30 & wait`)
		c.Timeout = 200 * time.Millisecond
		start := time.Now()
		_, err := Run(context.Background(), c, Query{Kind: QueryRoutes})
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got: %v", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("timeout took %s, expected prompt process-group kill", elapsed)
		}
	})
}

func TestValidateStatus(t *testing.T) {
	ready := func() *devmap.Status {
		return &devmap.Status{
			HostContractVersion: devmap.HostContractVersion, SchemaRelation: "current", ReaderReady: true, QueryReady: true,
			DBPath: "/tmp/index.db", GenerationID: 7, Capabilities: map[string]any{"explore": true},
		}
	}
	if err := ValidateStatus(ready(), string(QuerySkeleton)); err != nil {
		t.Fatalf("ready status with an absent capability key rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*devmap.Status)
	}{
		{"contract version 0", func(s *devmap.Status) { s.HostContractVersion = 0 }},
		{"contract version 1 (stale v1)", func(s *devmap.Status) { s.HostContractVersion = 1 }},
		{fmt.Sprintf("contract version %d (stale)", devmap.MinSupportedHostContractVersion-1), func(s *devmap.Status) { s.HostContractVersion = devmap.MinSupportedHostContractVersion - 1 }},
		{fmt.Sprintf("contract version %d (future)", devmap.HostContractVersion+1), func(s *devmap.Status) { s.HostContractVersion = devmap.HostContractVersion + 1 }},
		{"reader not ready", func(s *devmap.Status) { s.ReaderReady = false }},
		{"query not ready", func(s *devmap.Status) { s.QueryReady = false }},
		{"blank db path", func(s *devmap.Status) { s.DBPath = "   " }},
		{"non-positive generation", func(s *devmap.Status) { s.GenerationID = 0 }},
		{"capability disabled", func(s *devmap.Status) { s.Capabilities[string(QuerySkeleton)] = false }},
		{"capability not a bool", func(s *devmap.Status) { s.Capabilities[string(QuerySkeleton)] = "yes" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := ready()
			tc.mutate(st)
			if err := ValidateStatus(st, string(QuerySkeleton)); err == nil {
				t.Fatalf("ValidateStatus accepted a status with %s", tc.name)
			}
		})
	}
	if err := ValidateStatus(nil, string(QuerySkeleton)); err == nil {
		t.Fatal("ValidateStatus accepted a nil status")
	}
}

func TestValidateStatusGoldenFixtures(t *testing.T) {
	cases := []struct {
		name          string
		fixture       string
		wantVersion   int
		wantSupported bool
	}{
		{name: "v2_unsupported_too_old", fixture: "testdata/status_v2.json", wantVersion: 2, wantSupported: false},
		{name: "v3_supported_min", fixture: "testdata/status_v3.json", wantVersion: 3, wantSupported: true},
		{name: "v4_supported_current", fixture: "testdata/status_v4.json", wantVersion: 4, wantSupported: true},
		{name: "v5_unsupported_too_new", fixture: "testdata/status_v5.json", wantVersion: 5, wantSupported: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.fixture) // #nosec G304 -- static testdata fixture
			if err != nil {
				t.Fatalf("read fixture %s: %v", tc.fixture, err)
			}
			var st devmap.Status
			if err := json.Unmarshal(raw, &st); err != nil {
				t.Fatalf("unmarshal fixture %s: %v", tc.fixture, err)
			}
			if st.HostContractVersion != tc.wantVersion {
				t.Fatalf("fixture %s host_contract_version = %d, want %d", tc.fixture, st.HostContractVersion, tc.wantVersion)
			}
			if got := statusQualifiesWarm(&st); got != tc.wantSupported {
				t.Fatalf("statusQualifiesWarm(%s) = %t, want %t", tc.fixture, got, tc.wantSupported)
			}
			err = ValidateStatus(&st, string(QueryRoutes))
			if tc.wantSupported {
				if err != nil {
					t.Fatalf("ValidateStatus(%s) unexpected error: %v", tc.fixture, err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "unsupported") {
					t.Fatalf("ValidateStatus(%s) = %v, want unsupported host contract error", tc.fixture, err)
				}
			}

			if runtime.GOOS == "windows" {
				return
			}
			dir := t.TempDir()
			bin := filepath.Join(dir, "devmap")
			fixtureCopy := filepath.Join(dir, "status.json")
			if err := os.WriteFile(fixtureCopy, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\n" +
				"sub=\"$1\"\n" +
				"if [ \"$1\" = \"--json\" ]; then sub=\"$2\"; fi\n" +
				"if [ \"$sub\" = \"status\" ]; then cat \"" + fixtureCopy + "\"; printf '\\n'; exit 0; fi\n" +
				"printf '{\"routes\":[]}\\n'\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
				t.Fatal(err)
			}
			_, runErr := Run(context.Background(), devmap.New(bin, dir), Query{Kind: QueryRoutes})
			if tc.wantSupported {
				if runErr != nil {
					t.Fatalf("cold Run(%s) unexpected error: %v", tc.fixture, runErr)
				}
			} else {
				if runErr == nil || !strings.Contains(runErr.Error(), "unsupported") {
					t.Fatalf("cold Run(%s) = %v, want unsupported host contract error", tc.fixture, runErr)
				}
			}
		})
	}
}

// Run refuses to run on an index that is not ready, and refuses an answer
// whose snapshot changed while the query ran.
func TestRunQualifiesAgainstReadinessAndSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	status := func(db string, generation int, queryReady bool, extra string) string {
		return fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
			`"schema_relation":"current","reader_ready":true,"query_ready":%t,"db_path":"%s",`+
			`"generation_id":%d,"is_fresh":true,"capabilities":{"explore":true%s}}`, devmap.HostContractVersion, queryReady, db, generation, extra)
	}
	// The first status read answers status1 and every later one status2; the
	// stub records each subcommand it is asked for.
	stub := func(t *testing.T, status1, status2 string) (*devmap.Client, string) {
		t.Helper()
		dir := t.TempDir()
		calls := filepath.Join(dir, "calls")
		seen := filepath.Join(dir, "status-seen")
		files := map[string]string{"s1.json": status1, "s2.json": status2}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		script := "#!/bin/sh\n" +
			"sub=\"$1\"\n" +
			"if [ \"$1\" = \"--json\" ]; then sub=\"$2\"; fi\n" +
			"echo \"$sub\" >> " + calls + "\n" +
			"if [ \"$sub\" = \"status\" ]; then\n" +
			"  if [ -f " + seen + " ]; then cat " + filepath.Join(dir, "s2.json") + "; else touch " + seen + "; cat " + filepath.Join(dir, "s1.json") + "; fi\n" +
			"  exit 0\n" +
			"fi\n" +
			"printf '{\"routes\":[]}\\n'\n"
		bin := filepath.Join(dir, "devmap")
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		return devmap.New(bin, dir), calls
	}
	ran := func(t *testing.T, calls string) bool {
		t.Helper()
		raw, _ := os.ReadFile(calls)
		return strings.Contains(string(raw), "routes")
	}

	t.Run("unready index never runs the query", func(t *testing.T) {
		st := status("db", 4, false, "")
		c, calls := stub(t, st, st)
		if _, err := Run(context.Background(), c, Query{Kind: QueryRoutes}); err == nil || !strings.Contains(err.Error(), "not ready") {
			t.Fatalf("err = %v, want a not-ready refusal", err)
		}
		if ran(t, calls) {
			t.Fatal("the query ran against an unready index")
		}
	})
	t.Run("disabled capability never runs the query", func(t *testing.T) {
		st := status("db", 4, true, `,"routes":false`)
		c, calls := stub(t, st, st)
		if _, err := Run(context.Background(), c, Query{Kind: QueryRoutes}); err == nil ||
			(!strings.Contains(err.Error(), "disabled") && !strings.Contains(err.Error(), "did not advertise capability")) {
			t.Fatalf("err = %v, want a disabled-capability refusal", err)
		}
		if ran(t, calls) {
			t.Fatal("the query ran with its capability disabled")
		}
	})
	t.Run("generation change during the query is refused", func(t *testing.T) {
		c, _ := stub(t, status("db", 4, true, ""), status("db", 5, true, ""))
		if _, err := Run(context.Background(), c, Query{Kind: QueryRoutes}); err == nil || !strings.Contains(err.Error(), "changed during") {
			t.Fatalf("err = %v, want an index-changed refusal", err)
		}
	})
	t.Run("database change during the query is refused", func(t *testing.T) {
		c, _ := stub(t, status("db-a", 4, true, ""), status("db-b", 4, true, ""))
		if _, err := Run(context.Background(), c, Query{Kind: QueryRoutes}); err == nil || !strings.Contains(err.Error(), "changed during") {
			t.Fatalf("err = %v, want an index-changed refusal", err)
		}
	})
	t.Run("stable ready index answers", func(t *testing.T) {
		st := status("db", 4, true, "")
		c, _ := stub(t, st, st)
		res, err := Run(context.Background(), c, Query{Kind: QueryRoutes})
		if err != nil || res.Index == nil || res.Index.GenerationID != 4 {
			t.Fatalf("Run = (%+v, %v), want generation 4", res, err)
		}
	})
}

func TestRunAccessAndWritersFallbackAndVerbatimUnrecordedSites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true}`, devmap.HostContractVersion)

	t.Run("older binary lacks access and writers subcommands", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "devmap-old")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then\n" +
			"  printf '%s\\n' '" + statusJSON + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo \"error: unrecognized subcommand '$1'\" >&2\n" +
			"exit 2\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		for _, kind := range []devmap.QueryKind{QueryAccess, QueryWriters} {
			_, err := Run(context.Background(), c, Query{Kind: kind, Query: "pkg/a.go::Counter"})
			if !errors.Is(err, ErrSubcommandUnsupported) {
				t.Fatalf("Run(%s) err = %v, want ErrSubcommandUnsupported", kind, err)
			}
		}
	})

	t.Run("supported binary preserves truncated and unrecorded_sites verbatim", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "devmap-new")
		accessPayload := `{"symbol":"pkg/a.go::Counter","reads":[{"file_path":"pkg/r.go","line":5}],"writes":[],"truncated":true,"unrecorded_sites":[{"file_path":"pkg/u.go","line":12}]}`
		writersPayload := `{"symbol":"pkg/a.go::Counter","writers":[{"file_path":"pkg/w.go","line":9}],"truncated":false,"unrecorded_sites":2}`
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then\n" +
			"  printf '%s\\n' '" + statusJSON + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$2\" = \"--help\" ]; then\n" +
			"  echo \"Usage: devmap $1 <SYMBOL>\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$1\" = \"access\" ]; then printf '%s\\n' '" + accessPayload + "'; exit 0; fi\n" +
			"if [ \"$1\" = \"writers\" ]; then printf '%s\\n' '" + writersPayload + "'; exit 0; fi\n" +
			"exit 1\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)

		accRes, err := Run(context.Background(), c, Query{Kind: QueryAccess, Query: "pkg/a.go::Counter"})
		if err != nil {
			t.Fatalf("Run(access) failed: %v", err)
		}
		if string(accRes.Data) != accessPayload {
			t.Fatalf("access data mutated: got %s, want %s", accRes.Data, accessPayload)
		}
		if strings.Contains(string(accRes.Data), `"read_only":true`) {
			t.Fatalf("unrecorded sites must never collapse into read_only: %s", accRes.Data)
		}

		wrRes, err := Run(context.Background(), c, Query{Kind: QueryWriters, Query: "pkg/a.go::Counter"})
		if err != nil {
			t.Fatalf("Run(writers) failed: %v", err)
		}
		if string(wrRes.Data) != writersPayload {
			t.Fatalf("writers data mutated: got %s, want %s", wrRes.Data, writersPayload)
		}
	})
}

func TestRunUsesStatusCapabilitiesAndCachesFallbackProbesPerBinaryIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}

	t.Run("advertised capabilities skip --help probes completely", func(t *testing.T) {
		dir := t.TempDir()
		helpLog := filepath.Join(dir, "help.log")
		bin := filepath.Join(dir, "devmap-caps")
		statusJSON := `{"host_contract_version":` + fmt.Sprint(devmap.HostContractVersion) + `,"schema_version":29,"expected_schema_version":29,` +
			`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
			`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true,` +
			`"capabilities":{"access":true,"writers":true}}`
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then echo \"$1\" >> " + helpLog + "; exit 0; fi\n" +
			"if [ \"$1\" = \"access\" ] || [ \"$1\" = \"writers\" ]; then printf '{\"writers\":[],\"writer_count\":0,\"truncated\":false,\"walk_incomplete\":null,\"unrecorded_sites\":0}\\n'; exit 0; fi\n" +
			"exit 1\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		for _, kind := range []devmap.QueryKind{QueryAccess, QueryWriters} {
			if _, err := Run(context.Background(), c, Query{Kind: kind, Query: "pkg/a.go::Counter"}); err != nil {
				t.Fatalf("Run(%s) failed: %v", kind, err)
			}
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		defer func() { _ = root.Close() }()
		if raw, err := root.ReadFile("help.log"); err == nil && len(raw) > 0 {
			t.Fatalf("expected zero --help probes when status.Capabilities advertises access/writers, got:\n%s", raw)
		}
	})

	t.Run("fallback probe is cached per binary identity and invalidated on upgrade", func(t *testing.T) {
		dir := t.TempDir()
		helpLog := filepath.Join(dir, "help.log")
		bin := filepath.Join(dir, "devmap-upgrade")
		statusJSON := `{"host_contract_version":` + fmt.Sprint(devmap.HostContractVersion) + `,"schema_version":29,"expected_schema_version":29,` +
			`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
			`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true}`

		oldScript := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then echo \"old-$1\" >> " + helpLog + "; exit 2; fi\n" +
			"exit 2\n"
		if err := os.WriteFile(bin, []byte(oldScript), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		for i := 0; i < 3; i++ {
			_, err := Run(context.Background(), c, Query{Kind: QueryWriters, Query: "pkg/a.go::Counter"})
			if !errors.Is(err, ErrSubcommandUnsupported) {
				t.Fatalf("call %d: err = %v, want ErrSubcommandUnsupported", i, err)
			}
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		defer func() { _ = root.Close() }()
		raw, err := root.ReadFile("help.log")
		if err != nil {
			t.Fatalf("read helpLog: %v", err)
		}
		if got := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); got != 1 {
			t.Fatalf("expected exactly 1 --help probe for repeated calls on same binary, got %d:\n%s", got, raw)
		}

		// Upgrade the binary in place (changing size and mtime) to support writers.
		newScript := "#!/bin/sh\n" +
			"# upgraded binary with different size\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then echo \"new-$1\" >> " + helpLog + "; exit 0; fi\n" +
			"if [ \"$1\" = \"writers\" ]; then printf '{\"writers\":[],\"writer_count\":0,\"truncated\":false,\"walk_incomplete\":null,\"unrecorded_sites\":0}\\n'; exit 0; fi\n" +
			"exit 1\n"
		if err := os.WriteFile(bin, []byte(newScript), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(bin, future, future); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(context.Background(), c, Query{Kind: QueryWriters, Query: "pkg/a.go::Counter"}); err != nil {
			t.Fatalf("Run(writers) after binary upgrade failed: %v", err)
		}
		raw, err = root.ReadFile("help.log")
		if err != nil {
			t.Fatalf("read helpLog after upgrade: %v", err)
		}
		if !strings.Contains(string(raw), "new-writers") {
			t.Fatalf("expected cache invalidation and re-probe after binary upgrade, got:\n%s", raw)
		}
	})
}

func TestHelpAdvertisesFlagBoundaries(t *testing.T) {
	help := "Usage: devmap writers [OPTIONS] <SYMBOL>\n" +
		"Options:\n" +
		"      --depth-max <N>\n" +
		"      --budget=<TOKENS>\n" +
		"  -l, --limit <LIMIT>\n"
	if helpAdvertisesFlag(help, "--depth") {
		t.Fatalf("--depth falsely matched --depth-max")
	}
	if !helpAdvertisesFlag(help, "--budget") {
		t.Fatalf("--budget did not match --budget=<TOKENS>")
	}
	if !helpAdvertisesFlag(help, "--limit") {
		t.Fatalf("--limit did not match --limit <LIMIT>")
	}
}

func TestSupportsSubcommandProbeCacheReuseAndInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true}`, devmap.HostContractVersion)

	t.Run("reuses cached probe across repeated calls", func(t *testing.T) {
		dir := t.TempDir()
		helpCount := filepath.Join(dir, "help-count")
		bin := filepath.Join(dir, "devmap-cached")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then echo x >> " + helpCount + "; echo 'Usage: devmap writers <SYM>'; exit 0; fi\n" +
			"if [ \"$1\" = \"writers\" ]; then printf '{\"items\":[],\"total\":0}\\n'; exit 0; fi\n" +
			"exit 1\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		if !SupportsSubcommand(context.Background(), c, "writers") {
			t.Fatal("first SupportsSubcommand = false, want true")
		}
		if !SupportsSubcommand(context.Background(), c, "writers") {
			t.Fatal("second SupportsSubcommand = false, want true")
		}
		if _, err := Run(context.Background(), c, Query{Kind: QueryWriters, Query: "pkg/a.go::Counter"}); err != nil {
			t.Fatalf("Run(writers) failed: %v", err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		defer func() { _ = root.Close() }()
		raw, err := root.ReadFile("help-count")
		if err != nil {
			t.Fatalf("read help-count: %v", err)
		}
		if got := len(strings.Fields(string(raw))); got != 1 {
			t.Fatalf("--help subprocess ran %d times, want 1", got)
		}
	})

	t.Run("invalidates cache when binary changes in place", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "devmap-upgraded")
		oldScript := "#!/bin/sh\necho \"error: unrecognized subcommand '$1'\" >&2\nexit 2\n"
		if err := os.WriteFile(bin, []byte(oldScript), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		if SupportsSubcommand(context.Background(), c, "writers") {
			t.Fatal("old binary unexpectedly reported writers supported")
		}

		newScript := "#!/bin/sh\nif [ \"$2\" = \"--help\" ]; then echo 'Usage: devmap writers --budget <N> <SYM>'; exit 0; fi\nexit 0\n"
		if err := os.WriteFile(bin, []byte(newScript), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(bin, future, future); err != nil {
			t.Fatal(err)
		}
		if !SupportsSubcommand(context.Background(), c, "writers") {
			t.Fatal("upgraded binary still returned stale negative cache entry")
		}
	})

	t.Run("invalidates cache when symlink target changes", func(t *testing.T) {
		dir := t.TempDir()
		oldBin := filepath.Join(dir, "devmap-v1")
		newBin := filepath.Join(dir, "devmap-v2")
		link := filepath.Join(dir, "devmap-link")
		if err := os.WriteFile(oldBin, []byte("#!/bin/sh\nexit 2\n"), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		if err := os.WriteFile(newBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		if err := os.Symlink(oldBin, link); err != nil {
			t.Fatal(err)
		}
		c := devmap.New(link, dir)
		if SupportsSubcommand(context.Background(), c, "access") {
			t.Fatal("v1 symlink unexpectedly reported access supported")
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(newBin, link); err != nil {
			t.Fatal(err)
		}
		if !SupportsSubcommand(context.Background(), c, "access") {
			t.Fatal("v2 symlink still returned stale negative cache entry")
		}
	})

	t.Run("transient probe timeout is not cached", func(t *testing.T) {
		dir := t.TempDir()
		readyFile := filepath.Join(dir, "ready")
		bin := filepath.Join(dir, "devmap-slow-probe")
		script := "#!/bin/sh\n" +
			"if [ ! -f " + readyFile + " ]; then sleep 5; fi\n" +
			"echo 'Usage: devmap writers <SYM>'\n" +
			"exit 0\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		c.Timeout = 100 * time.Millisecond
		if SupportsSubcommand(context.Background(), c, "writers") {
			t.Fatal("timed-out probe unexpectedly succeeded")
		}
		if err := os.WriteFile(readyFile, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.Timeout = 2 * time.Second
		if !SupportsSubcommand(context.Background(), c, "writers") {
			t.Fatal("transient probe timeout stuck in cache")
		}
	})
}

func TestRunFiltersUnadvertisedFlagsAndRetriesClapMismatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true}`, devmap.HostContractVersion)

	t.Run("omits unadvertised optional flags and passes advertised ones", func(t *testing.T) {
		dir := t.TempDir()
		argsLog := filepath.Join(dir, "args.log")
		bin := filepath.Join(dir, "devmap-flag-filter")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then\n" +
			"  echo 'Usage: devmap writers [OPTIONS] <SYM>'\n" +
			"  echo '  --budget <BUDGET>  Token budget'\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo \"$*\" > " + argsLog + "\n" +
			"printf '{\"items\":[],\"total\":0}\\n'\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		_, err := Run(context.Background(), c, Query{
			Kind:   QueryWriters,
			Query:  "pkg/a.go::Counter",
			Depth:  2,
			Budget: 1500,
			Limit:  10,
		})
		if err != nil {
			t.Fatalf("Run(writers) failed: %v", err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		defer func() { _ = root.Close() }()
		raw, err := root.ReadFile("args.log")
		if err != nil {
			t.Fatalf("read args log: %v", err)
		}
		got := strings.TrimSpace(string(raw))
		if !strings.Contains(got, "--budget 1500") {
			t.Fatalf("advertised --budget was omitted: %q", got)
		}
		if strings.Contains(got, "--depth") || strings.Contains(got, "--limit") {
			t.Fatalf("unadvertised flags were passed: %q", got)
		}
	})

	t.Run("retries once without optional flags on clap unexpected-argument error", func(t *testing.T) {
		dir := t.TempDir()
		attemptsLog := filepath.Join(dir, "attempts.log")
		bin := filepath.Join(dir, "devmap-clap-mismatch")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then\n" +
			"  echo 'Usage: devmap access --depth <N> --budget <N> --limit <N> <SYM>'\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo \"$*\" >> " + attemptsLog + "\n" +
			"case \" $* \" in\n" +
			"  *\" --depth \"*|*\" --budget \"*|*\" --limit \"*)\n" +
			"    echo \"error: unexpected argument '--budget' found\" >&2\n" +
			"    exit 2\n" +
			"    ;;\n" +
			"esac\n" +
			"printf '{\"items\":[],\"total\":0}\\n'\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		c := devmap.New(bin, dir)
		res, err := Run(context.Background(), c, Query{
			Kind:   QueryAccess,
			Query:  "pkg/a.go::Counter",
			Depth:  2,
			Budget: 3000,
			Limit:  25,
		})
		if err != nil {
			t.Fatalf("Run(access) did not recover on clap flag mismatch: %v", err)
		}
		if string(res.Data) != `{"items":[],"total":0}` {
			t.Fatalf("unexpected payload: %s", res.Data)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		defer func() { _ = root.Close() }()
		raw, err := root.ReadFile("attempts.log")
		if err != nil {
			t.Fatalf("read attempts log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 attempts (initial + 1 retry), got %d:\n%s", len(lines), raw)
		}
		if strings.Contains(lines[1], "--depth") || strings.Contains(lines[1], "--budget") || strings.Contains(lines[1], "--limit") {
			t.Fatalf("retry still included optional flags: %q", lines[1])
		}
	})
}

// The probe runs the binary with Dir set to the repository root, so a relative
// binary path names a file under that root. The cache must key on that file:
// keyed on a same-named file under the process's working directory, a change
// to the binary that actually runs never invalidates the cached answer.
func TestProbeCacheKeysARelativeBinaryOnTheFileThatRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	root := t.TempDir()
	cwd := t.TempDir()
	supported := "#!/bin/sh\necho 'Usage: devmap writers <SYM>'\nexit 0\n"
	unsupported := "#!/bin/sh\necho \"error: unrecognized subcommand '$1'\" >&2\nexit 2\n"
	for _, d := range []string{root, cwd} {
		if err := os.MkdirAll(filepath.Join(d, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	real := filepath.Join(root, "bin", "devmap")
	if err := os.WriteFile(real, []byte(supported), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	// A decoy at the same relative path under the working directory, which
	// the probe never runs.
	if err := os.WriteFile(filepath.Join(cwd, "bin", "devmap"), []byte(supported), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Chdir(cwd)

	c := devmap.New(filepath.Join("bin", "devmap"), root)
	if !SupportsSubcommand(context.Background(), c, "writers") {
		t.Fatal("first probe = unsupported; want the root's binary, which supports writers")
	}
	if err := os.WriteFile(real, []byte(unsupported), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(real, future, future); err != nil {
		t.Fatal(err)
	}
	if SupportsSubcommand(context.Background(), c, "writers") {
		t.Fatal("the binary that runs no longer supports writers, but the probe answered from a cache keyed on the working directory's file")
	}
}

func TestQueryRepoMapValidateAndArgs(t *testing.T) {
	if !IsExtendedKind(QueryRepoMap) {
		t.Fatal("QueryRepoMap must be recognized as an extended kind")
	}
	q, err := Validate(Query{
		Kind:          QueryRepoMap,
		Budget:        1500,
		Targets:       []string{"src/core", "src/api"},
		MinConfidence: 0.6,
	}, Bounds{})
	if err != nil {
		t.Fatalf("Validate(QueryRepoMap) failed: %v", err)
	}
	got := Args("/repo", q)
	want := []string{
		"repo-map", "--root", "/repo", "--json",
		"--budget", "1500",
		"--focus-path", "src/core",
		"--focus-path", "src/api",
		"--min-confidence", "0.6",
	}
	if len(got) != len(want) {
		t.Fatalf("Args mismatch:\n got: %v\nwant: %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Args[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

func TestDeadForPathsArgsAndExecution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in devmap is a #!/bin/sh script, which Windows cannot start")
	}
	args, err := DeadForPathsArgs("/repo", []string{"pkg/a.go", "pkg/b.go"}, 1500)
	if err != nil {
		t.Fatalf("DeadForPathsArgs failed: %v", err)
	}
	want := []string{"dead", "--root", "/repo", "--json", "--budget", "1500", "--path", "pkg/a.go", "--path", "pkg/b.go"}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args[%d] = %q, want %q", i, args[i], want[i])
		}
	}
	if _, err := DeadForPathsArgs("/repo", nil, 0); err == nil {
		t.Fatal("expected error for empty paths")
	}
	if _, err := DeadForPathsArgs("/repo", []string{"--evil"}, 0); err == nil {
		t.Fatal("expected error for leading dash path")
	}

	root := t.TempDir()
	argLog := filepath.Join(root, "dead_args.txt")
	bin := filepath.Join(root, "fake-devmap.sh")
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" status "*)
    printf '{"host_contract_version":%d,"reader_ready":true,"query_ready":true,"db_path":"/repo/devmap.sqlite","generation_id":42,"is_fresh":true}\n'
    exit 0
    ;;
esac
if [ "$1" = "dead" ]; then
  printf '%%s\n' "$@" > %q
  printf '{"items":[{"file_path":"pkg/a.go","symbol_name":"unusedFn","confidence":0.95}],"hidden":0,"excluded":{"not_examined":7,"exempt":2,"languages":[{"language":"go","not_examined":7,"exempt":2}]}}\n'
  exit 0
fi
exit 1
`, devmap.HostContractVersion, argLog)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}

	client := devmap.New(bin, root)
	res, err := DeadForPaths(context.Background(), client, []string{"pkg/a.go", "pkg/b.go"}, 2000)
	if err != nil {
		t.Fatalf("DeadForPaths failed: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Name != "unusedFn" {
		t.Fatalf("items = %+v, want [unusedFn]", res.Items)
	}
	if res.Excluded == nil || res.Excluded.NotExamined != 7 || res.Excluded.Exempt != 2 {
		t.Fatalf("excluded = %+v, want not_examined=7 exempt=2", res.Excluded)
	}
	if res.Index == nil || res.Index.GenerationID != 42 {
		t.Fatalf("index = %+v, want generation 42", res.Index)
	}
	logged, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("read logged args: %v", err)
	}
	if !strings.Contains(string(logged), "--path\npkg/a.go\n--path\npkg/b.go") {
		t.Fatalf("expected --path flags in devmap dead invocation, got:\n%s", logged)
	}
}

// The text belongs to the pinned DevCouncil, so it is taken from there: a pin
// that rewords it fails here instead of silently never building an index.
func TestIsIndexNotReadyMatchesTheReadinessCheck(t *testing.T) {
	err := ValidateStatus(&devmap.Status{HostContractVersion: devmap.HostContractVersion, SchemaRelation: "missing"}, string(QueryBlast))
	if !IsIndexNotReady(err) {
		t.Fatalf("a missing index reads as something else: %v", err)
	}
	if !IsIndexNotReady(fmt.Errorf("blast: %w", err)) {
		t.Fatal("a wrapped readiness error is not recognised")
	}
	for _, other := range []error{nil, errors.New("devmap index changed during blast"), errors.New("devmap: signal: killed")} {
		if IsIndexNotReady(other) {
			t.Fatalf("%v reads as a missing index", other)
		}
	}
}
