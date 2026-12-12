package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func newWritersStubClient(t *testing.T, statusJSON, impactJSON, writersJSON string) *devmap.Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires unix")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$2\" in\n" +
		"  status) cat <<'EOF'\n" + statusJSON + "\nEOF\n;;\n" +
		"  impact) cat <<'EOF'\n" + impactJSON + "\nEOF\n;;\n" +
		"  writers) cat <<'EOF'\n" + writersJSON + "\nEOF\n;;\n" +
		"  *) echo '{}'; exit 1;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "devmap")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in devmap the test execs must be executable
		t.Fatal(err)
	}
	return devmap.New(bin, dir)
}

func TestWriteImpactLineIncludesWriterContextAndUnrecordedCaveat(t *testing.T) {
	statusWithWriters := `{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,` +
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
		`"generation_id":9,"node_count":10,"edge_count":20,"is_fresh":true,` +
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true,"writers":true}}`

	t.Run("verified_writers_and_unrecorded_caveat", func(t *testing.T) {
		writersResp := `{"items":[{"source_file":"b/b.go","source_symbol":"b/b.go::Mutate","access_kind":"write"}],` +
			`"resolution":"Available","shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":12,` +
			`"walk_incomplete":"","unrecorded_sites":2}`
		client := newWritersStubClient(t, statusWithWriters, impactTwoCallers, writersResp)
		line, gen := writeImpactLine(context.Background(), client, "src/calc.go")
		if gen != 9 {
			t.Fatalf("generation = %d, want 9", gen)
		}
		if !strings.Contains(line, "Writers (1): b/b.go::Mutate.") {
			t.Errorf("expected writer context in impact line, got:\n%s", line)
		}
		if !strings.Contains(line, "2 unrecorded write site(s)") {
			t.Errorf("expected unrecorded write-site caveat in impact line, got:\n%s", line)
		}
	})

	t.Run("unrecorded_sites_never_claim_none_verified", func(t *testing.T) {
		writersResp := `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":6,` +
			`"walk_incomplete":"","unrecorded_sites":1}`
		client := newWritersStubClient(t, statusWithWriters, impactTwoCallers, writersResp)
		line, _ := writeImpactLine(context.Background(), client, "src/calc.go")
		if strings.Contains(line, "Writers: none verified") {
			t.Errorf("unrecorded sites must never be reported as none verified / read-only:\n%s", line)
		}
		if !strings.Contains(line, "1 unrecorded write site(s)") {
			t.Errorf("expected unrecorded write-site caveat:\n%s", line)
		}
	})

	t.Run("older_binary_without_writers_degrades_gracefully", func(t *testing.T) {
		olderStatus := statusDoc(9, true) // no "writers" capability
		client := newWritersStubClient(t, olderStatus, impactTwoCallers, `{}`)
		line, gen := writeImpactLine(context.Background(), client, "src/calc.go")
		if gen != 9 || !strings.Contains(line, "2 caller(s) of src/calc.go") {
			t.Fatalf("older binary impact failed: gen=%d line=%s", gen, line)
		}
		if strings.Contains(line, "Writers: none verified") {
			t.Errorf("older binary must never report read-only/none verified:\n%s", line)
		}
	})
}
