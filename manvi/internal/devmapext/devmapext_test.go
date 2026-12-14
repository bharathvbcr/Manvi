package devmapext

import (
	"context"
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
	statusJSON := `{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,` +
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
		`"generation_id":3,"node_count":1,"edge_count":1,"is_fresh":true}`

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
		c := writeStub("devmap-big", `head -c 1100000 /dev/zero | tr '\0' 'a'`)
		_, err := Run(context.Background(), c, Query{Kind: QueryRoutes})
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
			HostContractVersion: 1, SchemaRelation: "current", ReaderReady: true, QueryReady: true,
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
		{"wrong contract version", func(s *devmap.Status) { s.HostContractVersion = 0 }},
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

// Run refuses to run on an index that is not ready, and refuses an answer
// whose snapshot changed while the query ran.
func TestRunQualifiesAgainstReadinessAndSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	status := func(db string, generation int, queryReady bool, extra string) string {
		return fmt.Sprintf(`{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,`+
			`"schema_relation":"current","reader_ready":true,"query_ready":%t,"db_path":"%s",`+
			`"generation_id":%d,"is_fresh":true,"capabilities":{"explore":true%s}}`, queryReady, db, generation, extra)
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
		if _, err := Run(context.Background(), c, Query{Kind: QueryRoutes}); err == nil || !strings.Contains(err.Error(), "disabled") {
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
	statusJSON := `{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,` +
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
		`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true}`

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
		statusJSON := `{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,` +
			`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
			`"generation_id":4,"node_count":1,"edge_count":1,"is_fresh":true,` +
			`"capabilities":{"access":true,"writers":true}}`
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
			"if [ \"$2\" = \"--help\" ]; then echo \"$1\" >> " + helpLog + "; exit 0; fi\n" +
			"if [ \"$1\" = \"access\" ] || [ \"$1\" = \"writers\" ]; then printf '{\"writers\":[],\"writer_count\":0,\"truncated\":false,\"walk_incomplete\":false,\"unrecorded_sites\":0}\\n'; exit 0; fi\n" +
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
		if raw, err := os.ReadFile(helpLog); err == nil && len(raw) > 0 {
			t.Fatalf("expected zero --help probes when status.Capabilities advertises access/writers, got:\n%s", raw)
		}
	})

	t.Run("fallback probe is cached per binary identity and invalidated on upgrade", func(t *testing.T) {
		dir := t.TempDir()
		helpLog := filepath.Join(dir, "help.log")
		bin := filepath.Join(dir, "devmap-upgrade")
		statusJSON := `{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,` +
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
		raw, err := os.ReadFile(helpLog)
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
			"if [ \"$1\" = \"writers\" ]; then printf '{\"writers\":[],\"writer_count\":0,\"truncated\":false,\"walk_incomplete\":false,\"unrecorded_sites\":0}\\n'; exit 0; fi\n" +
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
		raw, err = os.ReadFile(helpLog)
		if err != nil {
			t.Fatalf("read helpLog after upgrade: %v", err)
		}
		if !strings.Contains(string(raw), "new-writers") {
			t.Fatalf("expected cache invalidation and re-probe after binary upgrade, got:\n%s", raw)
		}
	})
}
