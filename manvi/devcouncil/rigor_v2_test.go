package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcverify"
)

func writeFakeDCVerify(t *testing.T, jsonReply string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stand-in")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "dcverify")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '" + jsonReply + "'\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	return path
}

func TestRunRigorSurfacesV2DegradationsSubstanceStrengthAndSkippedByType(t *testing.T) {
	reply := `{"ok":true,"schema_version":2,"files":3,"in_scope":["src/a.go","blob.bin","README.md"],"orphans":[],"untouched_planned":[],` +
		`"findings":[{"gate":"stub_detection","severity":"blocking","strength":"derived","path":"src/a.go","line":4,"evidence":"TODO","message":"stub body"}],` +
		`"coverage_unmeasured":["src/a.go"],"coverage_gaps":[],"coverage_skipped_by_type":["README.md","blob.bin"],` +
		`"stub_ast_parsed_files":0,"runner_hijack_checked":true,"lean_tcb_checked":false,` +
		`"stub_ast_degraded":["src/a.go: parse error"],` +
		`"binary_scan_degraded":["blob.bin: binary file not read: refusing to follow a symlink"],` +
		`"substance":{"added_lines":40,"substantive_lines":2,"trivial":20,"moved":18,"repeated":0,"generated":0,"judged":true,"low":true,"files":[{"path":"src/a.go","added_lines":40,"substantive_lines":2}]}}`

	r := &Registry{}
	r.deps.VerifierBinary = writeFakeDCVerify(t, reply)

	gaps, actions, degraded, skippedByType := r.runRigorWithMeta(context.Background(), "diff --git a/src/a.go b/src/a.go\n", []string{"src/a.go", "blob.bin", "README.md"}, "TASK-V2")

	// 1. Finding strength surfaced on Gap.
	var foundStub, foundSubstance bool
	for _, g := range gaps {
		if g.Type == dcverify.GateStubDetection {
			foundStub = true
			if g.Strength != dcverify.StrengthDerived {
				t.Errorf("stub gap Strength = %q, want %q", g.Strength, dcverify.StrengthDerived)
			}
		}
		if g.Type == "low_substance" {
			foundSubstance = true
			if g.Blocking {
				t.Errorf("low_substance gap must be non-blocking")
			}
			if !strings.Contains(g.Detail, "2 of 40 added lines") {
				t.Errorf("low_substance detail = %q, want substantive/added counts", g.Detail)
			}
		}
	}
	if !foundStub {
		t.Fatalf("missing stub_detection gap in %+v", gaps)
	}
	if !foundSubstance {
		t.Fatalf("missing low_substance gap in %+v", gaps)
	}
	if len(actions) == 0 {
		t.Fatalf("expected next actions for gaps")
	}

	// 2. StubASTDegraded and BinaryScanDegraded surfaced distinctly in degraded.
	joinedDegraded := strings.Join(degraded, "\n")
	if !strings.Contains(joinedDegraded, "stub detection read 1 file(s)") || !strings.Contains(joinedDegraded, "src/a.go: parse error") {
		t.Errorf("degraded missing StubASTDegraded: %v", degraded)
	}
	if !strings.Contains(joinedDegraded, "secret scan did not read 1 binary file(s)") || !strings.Contains(joinedDegraded, "blob.bin: binary file not read: refusing to follow a symlink") {
		t.Errorf("degraded missing BinaryScanDegraded: %v", degraded)
	}

	// 3. CoverageSkippedByType surfaced.
	if len(skippedByType) != 2 || skippedByType[0] != "README.md" || skippedByType[1] != "blob.bin" {
		t.Errorf("skippedByType = %v, want [README.md blob.bin]", skippedByType)
	}
}

func TestRunRigorAndHealthRejectMismatchedSchemaVersion(t *testing.T) {
	v1Health := writeFakeDCVerify(t, `{"ok":true,"verifier":"dc-verify","schema_version":1}`)
	if err := VerifierAvailable(context.Background(), v1Health); err == nil || !strings.Contains(err.Error(), "speaks schema 1") {
		t.Fatalf("VerifierAvailable(v1) = %v, want schema mismatch error", err)
	}

	v1Check := writeFakeDCVerify(t, `{"ok":true,"schema_version":1,"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"coverage_skipped_by_type":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`)
	r := &Registry{}
	r.deps.VerifierBinary = v1Check
	gaps, _, degraded := r.runRigor(context.Background(), "diff --git a/src/a.go b/src/a.go\n", []string{"src/a.go"}, "TASK-SCHEMA")
	if len(gaps) != 1 || gaps[0].Type != gapRigorDidNotRun || !gaps[0].Blocking || !strings.Contains(gaps[0].Detail, "speaks schema 1") {
		t.Fatalf("v1 check gaps = %+v, want blocking %s naming schema mismatch", gaps, gapRigorDidNotRun)
	}
	if len(degraded) != 1 || !strings.Contains(degraded[0], "speaks schema 1") {
		t.Fatalf("v1 check degraded = %v, want schema mismatch", degraded)
	}
}
