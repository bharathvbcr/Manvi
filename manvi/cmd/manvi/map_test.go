package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// TestMapStatusReportsStaleDegradedIndexAndAreas verifies that a dirty working
// tree (where devmap status sets is_fresh=false and degraded_reason) still
// prints index generation/symbol counts, STALE/DEGRADED notices, and graph
// areas/divergence rather than aborting early as "UNAVAILABLE".
func TestMapStatusReportsStaleDegradedIndexAndAreas(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell stub for devmap")
	}
	root := t.TempDir()
	defer setProjectRootForTest(root)()

	graphDir := filepath.Join(root, ".devcouncil", "graph")
	if err := os.MkdirAll(graphDir, 0o750); err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(graphDir, "code_graph.json")
	graphDoc := `{"schema_version":2,"meta":{"devmap_rust":{"generation_id":821,"analysis_status":"ok"}},` +
		`"nodes":[{"id":"a/x.go","kind":"file","path":"a/x.go","area":"a"},` +
		`{"id":"b/y.go","kind":"file","path":"b/y.go","area":"b"}],` +
		`"edges":[{"source":"a/x.go","target":"b/y.go","kind":"calls","confidence":"extracted"}]}`
	if err := os.WriteFile(graphPath, []byte(graphDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_GRAPH", graphPath)

	stub := filepath.Join(t.TempDir(), "fake-devmap")
	script := `#!/bin/sh
case " $* " in
  *" status "*)
    printf '{"generation_id":832,"node_count":19485,"edge_count":89450,"is_fresh":false,"query_ready":true,"degraded_reason":"source tree differs from the indexed generation; rebuild or drain watcher edits"}\n'
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil { //nolint:gosec // executable test stub in t.TempDir
		t.Fatal(err)
	}

	var out bytes.Buffer
	client := devmap.New(stub, root)
	if err := mapStatus(&out, client, context.Background(), nil); err != nil {
		t.Fatalf("mapStatus returned error: %v", err)
	}
	text := out.String()
	for _, want := range []string{
		"generation 832 — 19485 symbols, 89450 edges",
		"STALE:",
		"DEGRADED: source tree differs from the indexed generation",
		"areas",
		"DIVERGED:",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("mapStatus output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "index         UNAVAILABLE") {
		t.Errorf("dirty index must not report UNAVAILABLE:\n%s", text)
	}
}
