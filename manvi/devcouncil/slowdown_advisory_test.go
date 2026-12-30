package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func newAdvisoryExecRegistry(t *testing.T, fakeBin string, snapFn func() (PressureSnapshot, bool)) *Registry {
	t.Helper()
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "seed.txt"), []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "seed"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	regFlags := flags.New()
	if err := flags.DefineHarnessFlags(regFlags); err != nil {
		t.Fatal(err)
	}
	if err := regFlags.LoadConfig(map[string]string{flags.HarnessPosture: flags.PostureDev}); err != nil {
		t.Fatal(err)
	}
	g, err := gate.New(regFlags, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &Registry{
		deps: Deps{
			Gate:             g,
			Root:             root,
			ForgeRouteBin:    fakeBin,
			PressureSnapshot: snapFn,
		},
		session: &Session{},
	}
}

func runExecTool(t *testing.T, reg *Registry, command string) tools.Result {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	return reg.execCommand(context.Background(), tools.Call{
		ID:        "advisory-test-1",
		Name:      "devcouncil_exec_command",
		Arguments: raw,
	})
}

func TestExecCommandReportsClampingAndForgeFallbackInTextAndDegraded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	elevatedSnap := func() (PressureSnapshot, bool) {
		return PressureSnapshot{
			Version:                PressureSnapshotSchemaVersion,
			Tier:                   "elevated",
			PressureLevel:          2,
			RecommendedMaxParallel: 1,
		}, true
	}

	t.Run("local clamping surfaces cap and modified vars in Text and Degraded", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "off")
		reg := newAdvisoryExecRegistry(t, "", elevatedSnap)
		res := runExecTool(t, reg, "echo clamped-ok")
		if res.IsError {
			t.Fatalf("expected success, got error: %s", res.Text)
		}
		for _, want := range []string{
			"[exec-advisory:",
			"clamp_max_parallel=1",
			"pressure_tier=elevated",
			"CARGO_BUILD_JOBS=1",
			"GOFLAGS=-p=1",
			"MAKEFLAGS=-j1",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "capped build parallelism at 1") &&
				strings.Contains(s, "CARGO_BUILD_JOBS=1") &&
				strings.Contains(s, "GOFLAGS=-p=1") &&
				strings.Contains(s, "MAKEFLAGS=-j1")
		}) {
			t.Fatalf("res.Degraded missing clamping note: %v", res.Degraded)
		}
	})

	t.Run("forge exit 78 fallback and local clamping both surface sanitized single-line advisories", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-fb")
		script := "#!/bin/sh\necho 'forge-route: local (forge tier is severe token=dummy-secret-val)' >&2\necho 'second raw subprocess log line' >&2\nexit 78\n"
		if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, elevatedSnap)

		if err := os.WriteFile(filepath.Join(reg.deps.Root, "verify.sh"), []byte("#!/bin/sh\necho local-fallback\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Command matches the shared offload allowlist (verify.sh) while staying fast and offline locally.
		res := runExecTool(t, reg, "sh verify.sh")
		if res.IsError {
			t.Fatalf("expected clean local fallback success, got error: %s", res.Text)
		}
		for _, want := range []string{
			"[exec-advisory:",
			"forge_fallback=forge-route local fallback (exit 78):",
			"forge tier is severe",
			"token=[redacted]",
			"clamp_max_parallel=1",
			"CARGO_BUILD_JOBS=1",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
		for _, forbidden := range []string{"dummy-secret-val", "second raw subprocess log line"} {
			if strings.Contains(res.Text, forbidden) {
				t.Errorf("res.Text leaked %q:\n%s", forbidden, res.Text)
			}
			for _, d := range res.Degraded {
				if strings.Contains(d, forbidden) {
					t.Errorf("res.Degraded leaked %q: %v", forbidden, res.Degraded)
				}
			}
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "forge_offload_fallback:") && strings.Contains(s, "exit 78")
		}) {
			t.Errorf("res.Degraded missing forge fallback reason: %v", res.Degraded)
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "capped build parallelism at 1")
		}) {
			t.Errorf("res.Degraded missing clamping note: %v", res.Degraded)
		}
	})

	t.Run("forge launch failure reports fallback reason in Text and Degraded", func(t *testing.T) {
		missingBin := filepath.Join(t.TempDir(), "does-not-exist-forge-route")
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, missingBin, nil)

		if err := os.WriteFile(filepath.Join(reg.deps.Root, "verify.sh"), []byte("#!/bin/sh\necho launch-fail\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := runExecTool(t, reg, "sh verify.sh")
		if res.IsError {
			t.Fatalf("expected local fallback to succeed after forge-route launch failure, got: %s", res.Text)
		}
		if !strings.Contains(res.Text, "forge_fallback=forge-route launch failed:") {
			t.Errorf("res.Text missing launch failure fallback advisory:\n%s", res.Text)
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "forge_offload_fallback: forge-route launch failed:")
		}) {
			t.Errorf("res.Degraded missing launch failure reason: %v", res.Degraded)
		}
	})

	t.Run("clear pressure without offload emits no advisory", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "off")
		reg := newAdvisoryExecRegistry(t, "", func() (PressureSnapshot, bool) {
			return PressureSnapshot{Version: PressureSnapshotSchemaVersion, Tier: "clear", RecommendedMaxParallel: 4}, true
		})
		res := runExecTool(t, reg, "echo clear-ok")
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		if strings.Contains(res.Text, "[exec-advisory:") {
			t.Errorf("unexpected advisory banner under clear pressure: %s", res.Text)
		}
		if len(res.Degraded) != 0 {
			t.Errorf("unexpected degraded notes under clear pressure: %v", res.Degraded)
		}
	})
}
