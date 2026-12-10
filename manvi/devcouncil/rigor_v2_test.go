//go:build unix

package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcverify"
)

func TestRunRigorSurfacesV2DegradationStrengthAndSubstance(t *testing.T) {
	dir := t.TempDir()
	reply := `{"ok":true,"schema_version":2,"files":2,"in_scope":["a.go","blob.bin"],"orphans":[],"untouched_planned":[],` +
		`"findings":[{"gate":"stub_detection","severity":"blocking","strength":"derived","path":"a.go","line":3,"evidence":"TODO","message":"stub detected"}],` +
		`"coverage_unmeasured":["a.go"],"coverage_gaps":[],"coverage_skipped_by_type":["blob.bin"],` +
		`"stub_ast_parsed_files":0,"runner_hijack_checked":true,"lean_tcb_checked":false,` +
		`"stub_ast_degraded":["a.go: parse error"],` +
		`"binary_scan_degraded":[{"path":"blob.bin","reason":"too large"}],` +
		`"substance":{"added_lines":20,"substantive_lines":2,"trivial":10,"moved":4,"repeated":2,"generated":2,"judged":true,"low":true,"files":[{"path":"a.go","added_lines":20,"substantive_lines":2}]}}`
	bin := writeScript(t, dir, "dcverify", "cat >/dev/null\nprintf '%s\\n' '"+reply+"'\n")

	r := &Registry{}
	r.deps.VerifierBinary = bin
	r.deps.Root = dir

	gaps, actions, degraded, res := r.runRigorFull(context.Background(), "diff --git a/a.go b/a.go\n", []string{"a.go", "blob.bin"}, "TASK-V2")
	if res == nil {
		t.Fatal("expected non-nil rigorResult")
	}
	if len(res.StubASTDegraded) != 1 || res.StubASTDegraded[0] != "a.go: parse error" {
		t.Fatalf("StubASTDegraded = %v, want [a.go: parse error]", res.StubASTDegraded)
	}
	if len(res.BinaryScanDegraded) != 1 || res.BinaryScanDegraded[0].Path != "blob.bin" || res.BinaryScanDegraded[0].Reason != "too large" {
		t.Fatalf("BinaryScanDegraded = %+v, want [{blob.bin too large}]", res.BinaryScanDegraded)
	}

	joinedDegraded := strings.Join(degraded, "\n")
	if !strings.Contains(joinedDegraded, "stub_ast: a.go: parse error") {
		t.Errorf("degraded missing stub_ast note: %v", degraded)
	}
	if !strings.Contains(joinedDegraded, "binary_scan: blob.bin (too large)") {
		t.Errorf("degraded missing binary_scan note: %v", degraded)
	}

	var sawStub, sawLowSubstance bool
	for _, g := range gaps {
		if g.Type == dcverify.GateStubDetection {
			sawStub = true
			if g.Strength != dcverify.StrengthDerived {
				t.Errorf("stub gap Strength = %q, want %q", g.Strength, dcverify.StrengthDerived)
			}
			if !g.Blocking {
				t.Errorf("stub gap must be blocking")
			}
		}
		if g.Type == "low_substance" {
			sawLowSubstance = true
			if g.Blocking {
				t.Errorf("low_substance gap must not be blocking")
			}
			if g.Strength != dcverify.StrengthDerived {
				t.Errorf("low_substance gap Strength = %q, want %q", g.Strength, dcverify.StrengthDerived)
			}
		}
	}
	if !sawStub {
		t.Errorf("expected stub_detection gap in %+v", gaps)
	}
	if !sawLowSubstance {
		t.Errorf("expected low_substance gap in %+v", gaps)
	}
	if len(actions) < 2 {
		t.Errorf("expected next actions for stub and low_substance, got %+v", actions)
	}
}

func TestRunRigorRejectsUnknownWireFieldsAndV1Schema(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  string
	}{
		{
			name: "v1 schema_version",
			reply: `{"ok":true,"schema_version":1,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":["a.go"],"coverage_gaps":[],"coverage_skipped_by_type":[],` +
				`"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "speaks schema 1",
		},
		{
			name: "unknown wire field",
			reply: `{"ok":true,"schema_version":2,"surprise":true,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":["a.go"],"coverage_gaps":[],"coverage_skipped_by_type":[],` +
				`"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`,
			want: "unknown field",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeScript(t, dir, "dcverify", "cat >/dev/null\nprintf '%s\\n' '"+tc.reply+"'\n")
			r := &Registry{}
			r.deps.VerifierBinary = bin
			r.deps.Root = dir

			gaps, _, degraded, res := r.runRigorFull(context.Background(), "diff --git a/a.go b/a.go\n", []string{"a.go"}, "TASK-STRICT")
			if res != nil {
				t.Fatalf("expected nil result on strict decode failure, got %+v", res)
			}
			if len(gaps) != 1 || gaps[0].Type != gapRigorDidNotRun || !gaps[0].Blocking {
				t.Fatalf("gaps = %+v, want single blocking %s", gaps, gapRigorDidNotRun)
			}
			if !strings.Contains(strings.Join(degraded, "\n"), tc.want) {
				t.Fatalf("degraded = %v, want substring %q", degraded, tc.want)
			}
		})
	}
}

func TestRigorClientScrubsChildEnvOnCheck(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-should-not-leak")
	dir := t.TempDir()
	envDump := filepath.Join(dir, "env.txt")
	clean := `{"ok":true,"schema_version":2,"files":1,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],` +
		`"findings":[],"coverage_unmeasured":["a.go"],"coverage_gaps":[],"coverage_skipped_by_type":[],` +
		`"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}`
	bin := writeScript(t, dir, "dcverify", "cat >/dev/null\nenv > '"+envDump+"'\nprintf '%s\\n' '"+clean+"'\n")

	if _, err := (rigorClient{Binary: bin, Root: dir}).run(context.Background(), "diff --git a/a.go b/a.go\n", []string{"a.go"}, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	raw, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatalf("read env dump: %v", err)
	}
	if strings.Contains(string(raw), "sk-ant-should-not-leak") {
		t.Fatalf("childenv.Inherit() failed to scrub ANTHROPIC_API_KEY from dcverify child")
	}
}
