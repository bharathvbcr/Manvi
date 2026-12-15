package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLooksOffloadableCommand(t *testing.T) {
	yes := []string{
		"go test -race ./...",
		"cd manvi && go test ./devcouncil",
		"cargo test --locked",
		"cargo clippy --all-targets",
		"bash verify.sh",
		"./verify.sh --leg go-test",
		"node scripts/ci-local.mjs --continue",
		"bun run ci:local",
		"make ci-local",
	}
	for _, cmd := range yes {
		if !looksOffloadableCommand(cmd) {
			t.Errorf("looksOffloadableCommand(%q) = false, want true", cmd)
		}
	}
	no := []string{
		"echo ok",
		"ls -la",
		"git status",
		"cat README.md",
	}
	for _, cmd := range no {
		if looksOffloadableCommand(cmd) {
			t.Errorf("looksOffloadableCommand(%q) = true, want false", cmd)
		}
	}
}

func TestForgeRouteEnvDropsSecretsAndKeepsRoutingVars(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret-anthropic")
	t.Setenv("VERTEX_API_KEY", "secret-vertex")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/tmp/sa.json")
	t.Setenv("GH_TOKEN", "ghp_secret")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("FORGE_HOST", "ci@forge")
	t.Setenv("FORGE_ACCOUNT", "sarat")

	env := forgeRouteEnv(t.TempDir())
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, forbidden := range []string{"ANTHROPIC_API_KEY=", "VERTEX_API_KEY=", "GOOGLE_APPLICATION_CREDENTIALS=", "GH_TOKEN=", "LD_PRELOAD="} {
		if strings.Contains(joined, "\n"+forbidden) {
			t.Errorf("forgeRouteEnv leaked forbidden variable %s", forbidden)
		}
	}
	for _, want := range []string{"FORGE_HOST=ci@forge", "FORGE_ACCOUNT=sarat", "GIT_CONFIG_KEY_0=core.hooksPath"} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("forgeRouteEnv missing %s", want)
		}
	}
}

func TestTryForgeOffloadSuccessFallbackAndDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	script := `#!/usr/bin/env bash
set -euo pipefail
if [ "${FAKE_MODE:-}" = "fallback" ]; then
  echo "forge-route: local (forge tier is severe)" >&2
  exit 78
fi
if [ "${FAKE_MODE:-}" = "fail3" ]; then
  echo "remote test failed"
  exit 3
fi
echo "remote offload ok: $*"
exit 0
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Offload is opt-in; this test is about what happens once it is on.
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1) Non-offloadable command does not spawn forge-route at all.
	before := procSpawns.Load()
	if _, _, _, _, offloaded := reg.tryForgeOffload(ctx, "echo hello"); offloaded {
		t.Fatal("echo hello should not offload")
	}
	if procSpawns.Load() != before {
		t.Fatal("non-offloadable command spawned a subprocess")
	}

	// 2) Eligible command offloads and returns output + exit 0.
	t.Setenv("FORGE_HOST", "ci@forge")
	out, code, timedOut, runErr, offloaded := reg.tryForgeOffload(ctx, "go test ./...")
	if !offloaded || timedOut || runErr != nil || code != 0 || !strings.Contains(out, "remote offload ok:") {
		t.Fatalf("offload pass: offloaded=%v code=%d timedOut=%v err=%v out=%q", offloaded, code, timedOut, runErr, out)
	}

	// 3) Offloaded job exit code is preserved (non-zero).
	fakeBinFail := filepath.Join(t.TempDir(), "forge-route-fail")
	if err := os.WriteFile(fakeBinFail, []byte("#!/usr/bin/env bash\necho 'remote fail'\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	regFail := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBinFail}}
	out, code, timedOut, runErr, offloaded = regFail.tryForgeOffload(ctx, "cargo test")
	if !offloaded || timedOut || runErr != nil || code != 3 || !strings.Contains(out, "remote fail") {
		t.Fatalf("offload fail rc=3: offloaded=%v code=%d timedOut=%v err=%v out=%q", offloaded, code, timedOut, runErr, out)
	}

	// 4) Exit 78 requests clean local fallback.
	fakeBinFallback := filepath.Join(t.TempDir(), "forge-route-fallback")
	if err := os.WriteFile(fakeBinFallback, []byte("#!/usr/bin/env bash\necho 'forge unreachable' >&2\nexit 78\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	regFB := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBinFallback}}
	if _, _, _, _, offloaded := regFB.tryForgeOffload(ctx, "bash verify.sh"); offloaded {
		t.Fatal("exit 78 should fall back locally (offloaded=false)")
	}

	// 5) Disabled via MANVI_FORGE_OFFLOAD=off.
	t.Setenv("MANVI_FORGE_OFFLOAD", "off")
	if _, _, _, _, offloaded := reg.tryForgeOffload(ctx, "go test ./..."); offloaded {
		t.Fatal("MANVI_FORGE_OFFLOAD=off should skip offload")
	}
}

// TestForgeOffloadIsStrictlyOptIn pins that nothing reaches forge-route unless
// the operator turned offload on and named an absolute binary outside the
// repository. Each case would otherwise run an agent-authored command outside
// local containment.
func TestForgeOffloadIsStrictlyOptIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	writeFake := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho offloaded\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	refuse := func(t *testing.T, reg *Registry) {
		t.Helper()
		before := procSpawns.Load()
		if _, _, _, _, offloaded := reg.tryForgeOffload(ctx, "go test ./..."); offloaded {
			t.Fatal("command was offloaded; want local contained execution")
		}
		if procSpawns.Load() != before {
			t.Fatal("forge-route was spawned")
		}
	}

	t.Run("installed on PATH but never opted in", func(t *testing.T) {
		binDir := t.TempDir()
		writeFake(t, filepath.Join(binDir, "forge-route"))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("MANVI_FORGE_OFFLOAD", "")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", "")
		refuse(t, &Registry{deps: Deps{Root: t.TempDir()}})
	})
	t.Run("installed on PATH and opted in but no binary named", func(t *testing.T) {
		binDir := t.TempDir()
		writeFake(t, filepath.Join(binDir, "forge-route"))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", "")
		refuse(t, &Registry{deps: Deps{Root: t.TempDir()}})
	})
	t.Run("binary configured but never opted in", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "forge-route")
		writeFake(t, bin)
		t.Setenv("MANVI_FORGE_OFFLOAD", "")
		refuse(t, &Registry{deps: Deps{Root: t.TempDir(), ForgeRouteBin: bin}})
	})
	t.Run("relative binary", func(t *testing.T) {
		root := t.TempDir()
		writeFake(t, filepath.Join(root, "forge-route"))
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", "forge-route")
		refuse(t, &Registry{deps: Deps{Root: root}})
	})
	t.Run("binary inside the repository", func(t *testing.T) {
		root := t.TempDir()
		bin := filepath.Join(root, "tools", "forge-route")
		writeFake(t, bin)
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		refuse(t, &Registry{deps: Deps{Root: root, ForgeRouteBin: bin}})
	})
	t.Run("opted in with an absolute binary outside the repository", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "forge-route")
		writeFake(t, bin)
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := &Registry{deps: Deps{Root: t.TempDir(), ForgeRouteBin: bin}}
		out, code, _, _, offloaded := reg.tryForgeOffload(ctx, "go test ./...")
		if !offloaded || code != 0 || !strings.Contains(out, "offloaded") {
			t.Fatalf("opted-in offload did not run: offloaded=%v code=%d out=%q", offloaded, code, out)
		}
	})
}

func TestTryForgeOffloadSerializesPressureSnapshotAndClampsLocalFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	script := `#!/usr/bin/env bash
set -euo pipefail
printf 'PRESSURE=%s\n' "${FORGE_ROUTE_PRESSURE_STATE:-}"
printf 'SECRET=%s\n' "${ANTHROPIC_API_KEY:-}"
exit 0
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	snap := PressureSnapshot{
		Version:                PressureSnapshotSchemaVersion,
		Tier:                   "elevated",
		PressureLevel:          2,
		Load1:                  5.5,
		SwapUsedFrac:           0.4,
		SwapHot:                false,
		RecommendedMaxParallel: 2,
		Source:                 "manvi+steward+memguard",
		SampledAt:              now,
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("ANTHROPIC_API_KEY", "sk-must-not-leak")
	reg := &Registry{
		deps: Deps{
			Root:          dir,
			ForgeRouteBin: fakeBin,
			PressureSnapshot: func() (PressureSnapshot, bool) {
				return snap, true
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, code, timedOut, runErr, offloaded := reg.tryForgeOffload(ctx, "go test ./...")
	if !offloaded || timedOut || runErr != nil || code != 0 {
		t.Fatalf("tryForgeOffload failed: offloaded=%v code=%d timedOut=%v err=%v out=%q", offloaded, code, timedOut, runErr, out)
	}
	if !strings.Contains(out, `"version":1`) || !strings.Contains(out, `"tier":"elevated"`) || !strings.Contains(out, `"pressure_level":2`) || !strings.Contains(out, `"recommended_max_parallel":2`) {
		t.Fatalf("FORGE_ROUTE_PRESSURE_STATE missing expected snapshot fields: %q", out)
	}
	if strings.Contains(out, "sk-must-not-leak") {
		t.Fatalf("tryForgeOffload leaked ANTHROPIC_API_KEY: %q", out)
	}

	// Verify local fallback env clamps GOMAXPROCS, CARGO_BUILD_JOBS, and MAKEFLAGS on elevated/severe tiers.
	env := reg.localExecEnv(dir)
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"GOMAXPROCS=2", "CARGO_BUILD_JOBS=2", "MAKEFLAGS=-j2"} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("localExecEnv missing %s under elevated pressure; env=%v", want, env)
		}
	}
	if strings.Contains(joined, "ANTHROPIC_API_KEY=") {
		t.Errorf("localExecEnv leaked ANTHROPIC_API_KEY")
	}

	// Verify clear pressure does not clamp local build env vars.
	clearReg := &Registry{
		deps: Deps{
			Root: dir,
			PressureSnapshot: func() (PressureSnapshot, bool) {
				return PressureSnapshot{
					Version:       PressureSnapshotSchemaVersion,
					Tier:          "clear",
					PressureLevel: 1,
					Load1:         1.0,
					SampledAt:     now,
				}, true
			},
		},
	}
	clearJoined := "\n" + strings.Join(clearReg.localExecEnv(dir), "\n") + "\n"
	for _, unexpected := range []string{"GOMAXPROCS=", "CARGO_BUILD_JOBS=", "MAKEFLAGS="} {
		if strings.Contains(clearJoined, "\n"+unexpected) {
			t.Errorf("localExecEnv unexpectedly set %s under clear pressure", unexpected)
		}
	}
}
