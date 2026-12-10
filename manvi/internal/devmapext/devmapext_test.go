package devmapext

import (
	"context"
	"errors"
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
	statusJSON := `{"host_contract_version":2,"schema_version":29,"expected_schema_version":29,` +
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
