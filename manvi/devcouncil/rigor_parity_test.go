package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcverify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

// TestRigorWireParityDisallowUnknownFields runs the real v2 dcverify binary
// from the pinned DevCouncil tree through Manvi's rigorClient adapter (backed
// by DevCouncil's strict-decoding v2 dcverify.Client). Any wire mismatch or
// unknown JSON key emitted by dcverify.rs fails immediately.
func TestRigorWireParityDisallowUnknownFields(t *testing.T) {
	bin := testsupport.DCVerify(t)

	// 1. Health reply parity via v2 client.
	health, err := (rigorClient{Binary: bin}).client().Health(context.Background())
	if err != nil {
		t.Fatalf("rigorClient Health() rejected real dcverify binary: %v", err)
	}
	if !health.OK || health.Verifier != "dc-verify" {
		t.Fatalf("unexpected health reply: %+v", health)
	}
	if health.SchemaVersion == nil || *health.SchemaVersion != dcverify.SchemaVersion {
		t.Fatalf("health schema_version = %v, want %d", health.SchemaVersion, dcverify.SchemaVersion)
	}
	if err := (rigorClient{Binary: bin}).available(context.Background()); err != nil {
		t.Fatalf("rigorClient.available() rejected real dcverify binary: %v", err)
	}

	// 2. Check reply parity exercising findings, coverage gaps, skipped_by_type,
	// substance (including files), and stub_ast_degraded.
	root := t.TempDir()
	profile := filepath.Join(t.TempDir(), "lcov.info")
	if err := os.WriteFile(profile, []byte("SF:src/handler.rs\nDA:1,1\nDA:2,0\nend_of_record\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diff := `diff --git a/src/handler.rs b/src/handler.rs
--- a/src/handler.rs
+++ b/src/handler.rs
@@ -1,0 +1,4 @@
+pub fn handle() -> Result<(), Error> {
+    let aws_key = "AKIAIOSFODNN7EXAMPLE";
+    todo!()
+}
diff --git a/README.md b/README.md
--- a/README.md
+++ b/README.md
@@ -1,0 +1,1 @@
+docs note
`
	out, err := (rigorClient{Binary: bin, Root: root}).run(context.Background(), diff, []string{"src/handler.rs"}, profile)
	if err != nil {
		t.Fatalf("rigorClient.run() rejected real dcverify check reply: %v", err)
	}
	if out.SchemaVersion != dcverify.SchemaVersion {
		t.Fatalf("check schema_version = %d, want %d", out.SchemaVersion, dcverify.SchemaVersion)
	}
	if len(out.Substance.Files) == 0 {
		t.Fatalf("expected substance with per-file breakdown, got %+v", out.Substance)
	}
	if len(out.Findings) == 0 {
		t.Fatalf("expected findings from planted diff, got none")
	}
	for _, f := range out.Findings {
		if f.Strength == "" {
			t.Errorf("finding missing strength: %+v", f)
		}
	}
	cov := out.Coverage()
	if !cov.Measured || len(cov.Gaps) == 0 || len(cov.SkippedByType) == 0 {
		t.Fatalf("expected measured coverage gaps and skipped_by_type, got %+v", cov)
	}
	if len(out.StubASTDegraded) == 0 {
		t.Fatalf("expected stub_ast_degraded (missing post-image for src/handler.rs), got empty")
	}
}

func TestSplitDegradedAndRunRigorSurfaceASTAndBinaryDegradations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "blob.bin")); err != nil {
		t.Fatal(err)
	}

	diff := `diff --git a/src/missing.go b/src/missing.go
--- a/src/missing.go
+++ b/src/missing.go
@@ -1,0 +1,2 @@
+package missing
+func Work() int { return 1 }
diff --git a/blob.bin b/blob.bin
Binary files a/blob.bin and b/blob.bin differ
`
	r := &Registry{deps: Deps{
		Root:           root,
		VerifierBinary: testsupport.DCVerify(t),
	}}
	_, _, degraded := r.runRigor(context.Background(), diff, []string{"src/missing.go", "blob.bin"}, "TASK-DEG")

	var sawStub, sawBinary bool
	for _, note := range degraded {
		if strings.Contains(note, "stub_detection:") && strings.Contains(note, "src/missing.go") {
			sawStub = true
		}
		if strings.Contains(note, "secret_scan:") && strings.Contains(note, "blob.bin") {
			sawBinary = true
		}
	}
	if !sawStub {
		t.Errorf("expected AST-fallback degradation for src/missing.go in %v", degraded)
	}
	if !sawBinary {
		t.Errorf("expected binary secret-scan degradation for blob.bin in %v", degraded)
	}
}

func TestGapsFromReportsLowSubstanceGap(t *testing.T) {
	gaps, actions := gapsFrom("TASK-SUB", &dcverify.Result{
		OK:    true,
		Files: 1,
		Substance: Substance{
			AddedLines:       40,
			SubstantiveLines: 2,
			Trivial:          10,
			Moved:            28,
			Judged:           true,
			Low:              true,
		},
	})
	if len(gaps) != 1 {
		t.Fatalf("expected 1 low_substance gap, got %+v", gaps)
	}
	g := gaps[0]
	if g.Type != "low_substance" || g.Blocking || g.Severity != "low" {
		t.Fatalf("unexpected low_substance gap: %+v", g)
	}
	if !strings.Contains(g.Detail, "2 of 40 added lines") {
		t.Errorf("unexpected low_substance detail: %q", g.Detail)
	}
	if len(actions) != 1 || actions[0].Blocking || actions[0].Category != "review" {
		t.Fatalf("unexpected low_substance action: %+v", actions)
	}

	// Unjudged or substantive diffs produce no substance gap.
	unjudged, _ := gapsFrom("TASK-SUB2", &dcverify.Result{
		OK:        true,
		Substance: Substance{AddedLines: 3, SubstantiveLines: 0, Trivial: 3, Judged: false, Low: false},
	})
	if len(unjudged) != 0 {
		t.Fatalf("unjudged diff must not emit low_substance gap: %+v", unjudged)
	}
}

func TestRigorValidateAndSchemaMismatchErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	writeFake := func(t *testing.T, replyJSON string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "fake-dcverify.sh")
		body := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '" + replyJSON + "'\n"
		if err := execfiletest.WriteFile(p, []byte(body)); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cases := []struct {
		name string
		json string
		want string
	}{
		{
			name: "missing schema_version in check reply",
			json: `{"ok":true,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "returned no schema_version",
		},
		{
			name: "v1 schema_version in check reply",
			json: `{"ok":true,"schema_version":1,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "speaks schema 1, this harness speaks 2",
		},
		{
			name: "v3 schema_version in check reply",
			json: `{"ok":true,"schema_version":3,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "speaks schema 3, this harness speaks 2",
		},
		{
			name: "missing substance measurement",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "returned no substance measurement",
		},
		{
			name: "missing finding strength",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[{"gate":"secret_scan","severity":"blocking","path":"a.go","line":1,"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "carries strength",
		},
		{
			name: "unknown gate",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[{"gate":"unknown_gate","severity":"blocking","strength":"derived","path":"a.go","line":1,"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "cannot map to a gap",
		},
		{
			name: "invalid severity",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[{"gate":"secret_scan","severity":"warn","strength":"derived","path":"a.go","line":1,"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "severity",
		},
		{
			name: "substance sum mismatch",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":10,"substantive_lines":2,"trivial":2,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "must fall in exactly one class",
		},
		{
			name: "substance low when unjudged",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":2,"substantive_lines":0,"trivial":2,"moved":0,"repeated":0,"generated":0,"judged":false,"low":true,"files":[]}}`,
			want: "no ratio to be under a threshold",
		},
		{
			name: "binary_scan_degraded empty path",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"binary_scan_degraded":[{"path":"","reason":"symlink"}]}`,
			want: "empty path",
		},
		{
			name: "binary_scan_degraded empty reason",
			json: `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"binary_scan_degraded":[{"path":"blob.bin","reason":""}]}`,
			want: "empty reason",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := rigorClient{Binary: writeFake(t, tc.json)}
			_, err := c.run(context.Background(), "", []string{"a.go"}, "")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}

	// Health schema version check: v1 and v3 are refused, while v2 is accepted.
	v1Health := rigorClient{Binary: writeFake(t, `{"ok":true,"verifier":"dc-verify","schema_version":1}`)}
	if err := v1Health.available(context.Background()); err == nil || !strings.Contains(err.Error(), "speaks schema 1, this harness speaks 2") {
		t.Errorf("expected v1 schema mismatch error from available(), got %v", err)
	}
	v3Health := rigorClient{Binary: writeFake(t, `{"ok":true,"verifier":"dc-verify","schema_version":3}`)}
	if err := v3Health.available(context.Background()); err == nil || !strings.Contains(err.Error(), "speaks schema 3, this harness speaks 2") {
		t.Errorf("expected v3 schema mismatch error from available(), got %v", err)
	}
	v2Health := rigorClient{Binary: writeFake(t, `{"ok":true,"id":"dcverify","component":"dc-verify","version":"0.2.5","verifier":"dc-verify","schema_version":2,"evidence_schema_versions":[1]}`)}
	if err := v2Health.available(context.Background()); err != nil {
		t.Errorf("valid v2 health must be accepted, got %v", err)
	}
}
