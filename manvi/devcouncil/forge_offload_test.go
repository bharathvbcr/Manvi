package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// writeForegroundForgeRoute writes a fake forge-route that is too old to submit
// detached jobs, so that the script's body is what running a job in the
// foreground does.
func writeForegroundForgeRoute(path string, script []byte) error {
	shebang, body, _ := strings.Cut(string(script), "\n")
	return execfiletest.WriteFile(path, []byte(shebang+`
case " $* " in *" --heartbeat-ttl "*)
  echo 'flag provided but not defined: -heartbeat-ttl' >&2
  exit 2
esac
`+body))
}

// readStubFile reads what a stub program left at path.
func readStubFile(path string) ([]byte, error) {
	return fs.ReadFile(os.DirFS(filepath.Dir(path)), filepath.Base(path))
}

// offloadParts spreads an outcome for assertions on all of its parts.
func offloadParts(o forgeOffloadOutcome) (outText string, exitCode int, timedOut, offloaded bool, fallbackReason string, runErr error) {
	return o.outText, o.exitCode, o.timedOut, o.offloaded, o.fallbackReason, o.runErr
}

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

func TestForgeRouteProbeEnvForwardsCurrentThresholdsAndDropsLegacy(t *testing.T) {
	t.Setenv("FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD", "2.5")
	t.Setenv("FORGE_ROUTE_SWAP_MIB_THRESHOLD", "1024")
	t.Setenv("FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD", "4096")
	t.Setenv("FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD", "25")
	t.Setenv("FORGE_ROUTE_LOAD1_THRESHOLD", "9.9")
	t.Setenv("FORGE_ROUTE_SWAP_THRESHOLD", "0.99")

	root := t.TempDir()
	for name, env := range map[string][]string{
		"ForgeRouteProbeEnv": ForgeRouteProbeEnv(root),
		"forgeRouteEnv":      forgeRouteEnv(root),
	} {
		joined := "\n" + strings.Join(env, "\n") + "\n"
		for _, want := range []string{
			"FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD=2.5",
			"FORGE_ROUTE_SWAP_MIB_THRESHOLD=1024",
			"FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD=4096",
			"FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD=25",
		} {
			if !strings.Contains(joined, "\n"+want+"\n") {
				t.Errorf("%s missing %s", name, want)
			}
		}
		for _, legacy := range []string{
			"FORGE_ROUTE_LOAD1_THRESHOLD=",
			"FORGE_ROUTE_SWAP_THRESHOLD=",
		} {
			if strings.Contains(joined, "\n"+legacy) {
				t.Errorf("%s still forwarded obsolete variable %s", name, legacy)
			}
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
	if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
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
	if err := writeForegroundForgeRoute(fakeBinFail, []byte("#!/usr/bin/env bash\necho 'remote fail'\nexit 3\n")); err != nil {
		t.Fatal(err)
	}
	regFail := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBinFail}}
	out, code, timedOut, runErr, offloaded = regFail.tryForgeOffload(ctx, "cargo test")
	if !offloaded || timedOut || runErr != nil || code != 3 || !strings.Contains(out, "remote fail") {
		t.Fatalf("offload fail rc=3: offloaded=%v code=%d timedOut=%v err=%v out=%q", offloaded, code, timedOut, runErr, out)
	}

	// 4) Exit 78 requests clean local fallback.
	fakeBinFallback := filepath.Join(t.TempDir(), "forge-route-fallback")
	if err := writeForegroundForgeRoute(fakeBinFallback, []byte("#!/usr/bin/env bash\necho 'forge unreachable' >&2\nexit 78\n")); err != nil {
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
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := writeForegroundForgeRoute(path, []byte("#!/bin/sh\necho offloaded\nexit 0\n")); err != nil {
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
printf 'STATE_FILE=%s\n' "${FORGE_ROUTE_STATE_FILE:-}"
printf 'LEGACY=%s\n' "${FORGE_ROUTE_PRESSURE_STATE:-}"
printf 'SECRET=%s\n' "${ANTHROPIC_API_KEY:-}"
exit 0
`
	if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("FORGE_ROUTE_STATE_FILE", "")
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
	var stateFile string
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "STATE_FILE="); ok {
			stateFile = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "LEGACY="); ok && strings.TrimSpace(v) != "" {
			t.Fatalf("deprecated FORGE_ROUTE_PRESSURE_STATE was set: %q", v)
		}
	}
	if stateFile == "" {
		t.Fatalf("FORGE_ROUTE_STATE_FILE was not forwarded to forge-route: %q", out)
	}
	gotSnap, src := hosttelemetry.ReadOrSample(context.Background(), stateFile, dir, now.Add(time.Second), hosttelemetry.DefaultMaxAge)
	if src != "state-file" {
		t.Fatalf("hosttelemetry.ReadOrSample source = %q, want state-file (path=%q)", src, stateFile)
	}
	if gotSnap.PressureLevel == nil || *gotSnap.PressureLevel != 2 {
		t.Fatalf("published HostSnapshot PressureLevel = %v, want 2", gotSnap.PressureLevel)
	}
	if cls := hosttelemetry.DefaultTierPolicy().Classify(gotSnap); cls.Tier != hosttelemetry.TierElevated {
		t.Fatalf("published HostSnapshot classified as %s, want elevated", cls.Tier)
	}
	if strings.Contains(out, "sk-must-not-leak") {
		t.Fatalf("tryForgeOffload leaked ANTHROPIC_API_KEY: %q", out)
	}

	// The local env under elevated pressure caps cargo, go and make
	// parallelism, says so, and never sets GOMAXPROCS.
	env, note := reg.localExecEnv(dir)
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"CARGO_BUILD_JOBS=2", "MAKEFLAGS=-j2"} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("localExecEnv missing %s under elevated pressure; env=%v", want, env)
		}
	}
	if !strings.Contains(joined, "-p=2") {
		t.Errorf("localExecEnv did not put -p=2 in GOFLAGS; env=%v", env)
	}
	if strings.Contains(joined, "\nGOMAXPROCS=") {
		t.Errorf("localExecEnv set GOMAXPROCS, which changes the runtime of the tests it runs; env=%v", env)
	}
	if !strings.Contains(note, "capped build parallelism at 2") {
		t.Errorf("clamp note = %q, want it to say what was capped", note)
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
	clearEnv, clearNote := clearReg.localExecEnv(dir)
	clearJoined := "\n" + strings.Join(clearEnv, "\n") + "\n"
	for _, unexpected := range []string{"GOMAXPROCS=", "CARGO_BUILD_JOBS=", "MAKEFLAGS="} {
		if strings.Contains(clearJoined, "\n"+unexpected) {
			t.Errorf("localExecEnv unexpectedly set %s under clear pressure", unexpected)
		}
	}
	if clearNote != "" {
		t.Errorf("clear pressure produced a clamp note %q", clearNote)
	}
}

// The clamp only ever lowers: an operator's lower CARGO_BUILD_JOBS or GOFLAGS
// -p survives, a higher one is cut to the limit with the rest of GOFLAGS kept,
// and MAKEFLAGS is written only when there is none.
func TestClampBuildParallelismNeverRaisesOperatorValues(t *testing.T) {
	get := func(env []string, name string) (string, bool) {
		for i := len(env) - 1; i >= 0; i-- {
			if k, v, ok := strings.Cut(env[i], "="); ok && k == name {
				return v, true
			}
		}
		return "", false
	}

	lower := []string{"CARGO_BUILD_JOBS=1", "GOFLAGS=-mod=mod -p=1", "MAKEFLAGS=-j8 -k"}
	env, changed := clampBuildParallelism(slices.Clone(lower), 2)
	if len(changed) != 0 || !slices.Equal(env, lower) {
		t.Fatalf("lower operator values were changed: env=%v changed=%v", env, changed)
	}

	higher := []string{"CARGO_BUILD_JOBS=16", "GOFLAGS=-p=8 -mod=mod"}
	env, changed = clampBuildParallelism(slices.Clone(higher), 2)
	if v, _ := get(env, "CARGO_BUILD_JOBS"); v != "2" {
		t.Fatalf("CARGO_BUILD_JOBS = %q, want 2", v)
	}
	if v, _ := get(env, "GOFLAGS"); v != "-p=2 -mod=mod" {
		t.Fatalf("GOFLAGS = %q, want -p=2 with -mod=mod kept", v)
	}
	if v, _ := get(env, "MAKEFLAGS"); v != "-j2" {
		t.Fatalf("MAKEFLAGS = %q, want -j2 when unset", v)
	}
	if len(changed) != 3 {
		t.Fatalf("changed = %v, want three entries", changed)
	}

	env, _ = clampBuildParallelism(nil, 3)
	for name, want := range map[string]string{"CARGO_BUILD_JOBS": "3", "GOFLAGS": "-p=3", "MAKEFLAGS": "-j3"} {
		if v, ok := get(env, name); !ok || v != want {
			t.Fatalf("%s = %q (set=%v), want %q", name, v, ok, want)
		}
	}
	if _, ok := get(env, "GOMAXPROCS"); ok {
		t.Fatal("clamp set GOMAXPROCS")
	}
}

// The operator's verification command runs under the same capped environment
// as devcouncil_exec_command, and the cap is reported as degraded.
func TestRunVerifyCommandIsClampedUnderPressureAndSaysSo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command requires unix")
	}
	dir := t.TempDir()
	reg := &Registry{deps: Deps{
		Root: dir,
		PressureSnapshot: func() (PressureSnapshot, bool) {
			return PressureSnapshot{Version: PressureSnapshotSchemaVersion, Tier: "severe", PressureLevel: 4, RecommendedMaxParallel: 1}, true
		},
	}}
	report := PathReport{Verdict: VerdictPassed}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reg.runVerifyCommand(ctx, `test "$CARGO_BUILD_JOBS" = 1 && test "$MAKEFLAGS" = -j1 && test -z "$GOMAXPROCS" && case " $GOFLAGS " in *" -p=1 "*) exit 0;; esac; exit 3`, &report)
	if len(report.Findings) != 0 {
		t.Fatalf("verification command did not see the capped environment: %v", report.Findings)
	}
	if !slices.ContainsFunc(report.Degraded, func(s string) bool { return strings.Contains(s, "capped build parallelism at 1") }) {
		t.Fatalf("Degraded = %v, want the clamp named", report.Degraded)
	}
}

func TestForgeRouteEnvForwardsValidatedSSHAuthSock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain sockets require unix")
	}
	// Use a short directory under /tmp to stay well within sun_path limits.
	sockDir, err := os.MkdirTemp("", "manvi-ssh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	validSock := filepath.Join(sockDir, "agent.sock")
	ln, err := net.Listen("unix", validSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	repoRoot := t.TempDir()

	hasSSHAuthSock := func(env []string) (string, bool) {
		for _, kv := range env {
			if strings.HasPrefix(kv, "SSH_AUTH_SOCK=") {
				return strings.TrimPrefix(kv, "SSH_AUTH_SOCK="), true
			}
		}
		return "", false
	}

	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "1")

	// 1) Valid absolute socket outside repoRoot is forwarded by forgeRouteEnv,
	//    but NEVER by sanitizedEnv (local agent-authored commands).
	t.Setenv("SSH_AUTH_SOCK", validSock)
	if got, ok := hasSSHAuthSock(forgeRouteEnv(repoRoot)); !ok || got != validSock {
		t.Fatalf("forgeRouteEnv SSH_AUTH_SOCK = (%q, %v), want (%q, true)", got, ok, validSock)
	}
	if got, ok := hasSSHAuthSock(sanitizedEnv(repoRoot)); ok {
		t.Fatalf("sanitizedEnv leaked SSH_AUTH_SOCK=%q", got)
	}

	// 2) Relative path is rejected.
	t.Setenv("SSH_AUTH_SOCK", "agent.sock")
	if got, ok := hasSSHAuthSock(forgeRouteEnv(repoRoot)); ok {
		t.Fatalf("relative SSH_AUTH_SOCK forwarded: %q", got)
	}

	// 3) Regular file (not a socket) is rejected.
	regFile := filepath.Join(sockDir, "not-a-sock")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_AUTH_SOCK", regFile)
	if got, ok := hasSSHAuthSock(forgeRouteEnv(repoRoot)); ok {
		t.Fatalf("non-socket SSH_AUTH_SOCK forwarded: %q", got)
	}

	// 4) Nonexistent path is rejected.
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(sockDir, "missing.sock"))
	if got, ok := hasSSHAuthSock(forgeRouteEnv(repoRoot)); ok {
		t.Fatalf("missing SSH_AUTH_SOCK forwarded: %q", got)
	}

	// 5) Socket inside repoRoot is rejected (including via symlink outside repoRoot).
	insideRoot, err := os.MkdirTemp("", "manvi-repo-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(insideRoot) })
	insideSock := filepath.Join(insideRoot, "agent.sock")
	lnInside, err := net.Listen("unix", insideSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lnInside.Close() })

	t.Setenv("SSH_AUTH_SOCK", insideSock)
	if got, ok := hasSSHAuthSock(forgeRouteEnv(insideRoot)); ok {
		t.Fatalf("in-repo SSH_AUTH_SOCK forwarded: %q", got)
	}

	symSock := filepath.Join(sockDir, "link.sock")
	if err := os.Symlink(insideSock, symSock); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_AUTH_SOCK", symSock)
	if got, ok := hasSSHAuthSock(forgeRouteEnv(insideRoot)); ok {
		t.Fatalf("symlink to in-repo SSH_AUTH_SOCK forwarded: %q", got)
	}
}

func TestForgeOffloadTimeoutConfigAndExecCommand(t *testing.T) {
	t.Run("timeout resolution order", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "")
		reg := &Registry{}
		if got, err := reg.forgeOffloadTimeout(); err != nil || got != 45*time.Minute {
			t.Fatalf("default timeout = %v, %v, want 45m", got, err)
		}

		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "20m")
		if got, err := reg.forgeOffloadTimeout(); err != nil || got != 20*time.Minute {
			t.Fatalf("env timeout = %v, %v, want 20m", got, err)
		}

		for _, bad := range []string{"not-a-duration", "-5s", "0", "0s"} {
			t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", bad)
			if got, err := reg.forgeOffloadTimeout(); err == nil {
				t.Fatalf("MANVI_FORGE_OFFLOAD_TIMEOUT=%q = %v, want an error", bad, got)
			}
		}

		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "100h")
		if got, err := reg.forgeOffloadTimeout(); err != nil || got != 4*time.Hour {
			t.Fatalf("over-cap env timeout = %v, %v, want 4h", got, err)
		}

		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "20m")
		regWithDeps := &Registry{deps: Deps{ForgeOffloadTimeout: 12 * time.Minute}}
		if got, err := regWithDeps.forgeOffloadTimeout(); err != nil || got != 12*time.Minute {
			t.Fatalf("deps timeout = %v, %v, want 12m", got, err)
		}
		regBig := &Registry{deps: Deps{ForgeOffloadTimeout: 9 * time.Hour}}
		if got, err := regBig.forgeOffloadTimeout(); err != nil || got != 4*time.Hour {
			t.Fatalf("over-cap deps timeout = %v, %v, want 4h", got, err)
		}
	})

	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	newExecReg := func(t *testing.T, fakeBin string, offloadTimeout time.Duration) *Registry {
		t.Helper()
		root := t.TempDir()
		for _, args := range [][]string{
			{"init", "-q"}, {"config", "user.email", "h@test"}, {"config", "user.name", "h"},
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
				Gate:                g,
				Root:                root,
				ForgeRouteBin:       fakeBin,
				ForgeOffloadTimeout: offloadTimeout,
			},
			session: &Session{},
		}
	}

	execCall := func(t *testing.T, reg *Registry, command string) tools.Result {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		return reg.execCommand(context.Background(), tools.Call{
			ID:        "test-1",
			Name:      "devcouncil_exec_command",
			Arguments: raw,
		})
	}

	t.Run("execCommand enforces configurable offload timeout and reports active duration", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-slow")
		if err := writeForegroundForgeRoute(fakeBin, []byte("#!/bin/sh\necho starting-offload\nsleep 10\n")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "250ms")
		reg := newExecReg(t, fakeBin, 0)

		res := execCall(t, reg, "go test ./...")
		if !res.IsError {
			t.Fatalf("expected timeout error, got success: %s", res.Text)
		}
		if !strings.Contains(res.Text, "command timed out after 250ms:") {
			t.Fatalf("expected active offload timeout in message, got: %q", res.Text)
		}
	})

	t.Run("invalid env timeout fails loud before anything runs, only for offloaded commands", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		fakeBin := filepath.Join(t.TempDir(), "forge-route-marker")
		if err := writeForegroundForgeRoute(fakeBin, []byte("#!/bin/sh\ntouch "+marker+"\n")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "soon")
		reg := newExecReg(t, fakeBin, 0)

		res := execCall(t, reg, "go test ./...")
		if !res.IsError || !strings.Contains(res.Text, "MANVI_FORGE_OFFLOAD_TIMEOUT") {
			t.Fatalf("want a loud timeout error, got IsError=%v %q", res.IsError, res.Text)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("forge-route ran despite an invalid timeout")
		}

		// A command that is never offloaded is unaffected by the setting.
		if res := execCall(t, reg, "echo local"); res.IsError || strings.Contains(res.Text, "MANVI_FORGE_OFFLOAD_TIMEOUT") {
			t.Fatalf("non-offloaded command affected by the offload timeout: %q", res.Text)
		}
	})

	t.Run("Deps.ForgeOffloadTimeout overrides env in execCommand", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-slow2")
		if err := writeForegroundForgeRoute(fakeBin, []byte("#!/bin/sh\nsleep 10\n")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "10m")
		reg := newExecReg(t, fakeBin, 200*time.Millisecond)

		res := execCall(t, reg, "go test ./...")
		if !res.IsError || !strings.Contains(res.Text, "command timed out after 200ms:") {
			t.Fatalf("expected 200ms timeout error, got IsError=%v text=%q", res.IsError, res.Text)
		}
	})
}

// With MANVI_FORGE_OFFLOAD alone (no second switch) forge-route's environment
// is byte-identical to what it was before SSH agent forwarding existed.
func TestForgeRouteEnvOmitsSSHAuthSockWithoutSecondSwitch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain sockets require unix")
	}
	sockDir, err := os.MkdirTemp("", "manvi-ssh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	root := t.TempDir()
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "")
	t.Setenv("FORGE_HOST", "ci@forge")
	t.Setenv("CLAUDE_CONFIG_DIR", "/cfg")
	t.Setenv("SSH_AUTH_SOCK", sock)
	want := append(sanitizedEnv(root), "FORGE_HOST=ci@forge", "CLAUDE_CONFIG_DIR=/cfg")
	got := forgeRouteEnv(root)
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("forgeRouteEnv differs from the pre-forwarding environment:\n got %q\nwant %q", got, want)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "1")
	if joined := strings.Join(forgeRouteEnv(root), "\n"); !strings.Contains(joined, "SSH_AUTH_SOCK="+sock) {
		t.Fatalf("second switch on but socket not forwarded: %q", joined)
	}
}

func TestOwnedByCurrentUser(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uid ownership is unix only")
	}
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !ownedByCurrentUser(info) {
		t.Fatal("a directory this process just created is not reported as owned by it")
	}
	root, err := os.Stat("/")
	if err != nil {
		t.Skip(err)
	}
	if os.Getuid() != 0 && ownedByCurrentUser(root) {
		t.Fatal("/ is reported as owned by a non-root current user")
	}
}

func TestForgeRouteEnvAllowlistForwardsCanonicalThresholdsAndDropsObsolete(t *testing.T) {
	t.Setenv("FORGE_ROUTE_LOAD1_THRESHOLD", "9.9")
	t.Setenv("FORGE_ROUTE_SWAP_THRESHOLD", "0.9")
	t.Setenv("FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD", "2.5")
	t.Setenv("FORGE_ROUTE_SWAP_MIB_THRESHOLD", "1536")
	t.Setenv("FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD", "3072")
	t.Setenv("FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD", "15")

	env := forgeRouteEnv(t.TempDir())
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, obsolete := range []string{"FORGE_ROUTE_LOAD1_THRESHOLD=", "FORGE_ROUTE_SWAP_THRESHOLD="} {
		if strings.Contains(joined, "\n"+obsolete) {
			t.Errorf("forgeRouteEnv forwarded obsolete threshold var %s", obsolete)
		}
	}
	for _, want := range []string{
		"FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD=2.5",
		"FORGE_ROUTE_SWAP_MIB_THRESHOLD=1536",
		"FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD=3072",
		"FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD=15",
	} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("forgeRouteEnv missing canonical threshold var %s", want)
		}
	}
}

func TestResolveForgeRouteStateFilePublishesSchemaVersionAndRejectsInvalid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file permissions required")
	}
	now := time.Now().UTC()
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("FORGE_ROUTE_STATE_FILE", "")

	snap := PressureSnapshot{
		Tier:          "elevated",
		PressureLevel: 2,
		Load1:         16.0,
		SwapHot:       true,
		SampledAt:     now,
	}
	statePath := resolveForgeRouteStateFile(dir, &snap, now)
	if statePath == "" {
		t.Fatal("resolveForgeRouteStateFile returned empty path")
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read published state file: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal published state file: %v", err)
	}
	if ver, ok := doc["schema_version"].(float64); !ok || int(ver) != hostSnapshotSchemaVersion {
		t.Fatalf("published state file schema_version = %v, want %d (raw=%s)", doc["schema_version"], hostSnapshotSchemaVersion, raw)
	}

	// trustedFreshStateFile rejects unknown schema_version and future timestamps.
	badSchema := filepath.Join(t.TempDir(), "bad-schema.json")
	if err := os.WriteFile(badSchema, []byte(`{"schema_version":99,"sampled_at_unix_ms":`+
		strings.TrimSpace(string(mustJSON(t, now.UnixMilli())))+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if trustedFreshStateFile(badSchema, dir, now) {
		t.Fatal("trustedFreshStateFile accepted unknown schema_version=99")
	}

	futureState := filepath.Join(t.TempDir(), "future.json")
	if err := os.WriteFile(futureState, []byte(`{"schema_version":1,"sampled_at_unix_ms":`+
		strings.TrimSpace(string(mustJSON(t, now.Add(time.Minute).UnixMilli())))+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if trustedFreshStateFile(futureState, dir, now) {
		t.Fatal("trustedFreshStateFile accepted future sampled_at_unix_ms")
	}
}

func TestExtractForgeFallbackDetail(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "empty and whitespace",
			raw:  " \t\r\n  \n",
			want: "",
		},
		{
			name: "plain output without prefix uses first non-empty line",
			raw:  "\n  forge unreachable  \nsecond line\n",
			want: "forge unreachable",
		},
		{
			name: "prefers forge-route local line after warnings and progress",
			raw:  "level=WARN msg=\"hosttelemetry: bad state\"\nforge-route: offloaded to forge job j1\nremote output\n  forge-route: local (forge wait failed)\ntrailing log\n",
			want: "forge-route: local (forge wait failed)",
		},
		{
			name: "handles carriage returns and picks last matching line",
			raw:  "progress 50%\rforge-route: local (first reason)\r\nprogress 100%\r  forge-route: local (final reason token=secret123)  \r\n",
			want: "forge-route: local (final reason token=[redacted]",
		},
		{
			name: "excludes trailing extra log line after match",
			raw:  "forge-route: local (forge tier is severe)\nsecond raw subprocess log line\n",
			want: "forge-route: local (forge tier is severe)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractForgeFallbackDetail(tc.raw); got != tc.want {
				t.Fatalf("extractForgeFallbackDetail(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestTryForgeOffloadDetailedExtractsFallbackLineAfterWarningsAndProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")

	t.Run("extracts trailing forge-route local reason after warnings and offload progress", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-noisy-fallback")
		script := `#!/bin/sh
echo 'time=2026-12-29T12:00:00Z level=WARN msg="hosttelemetry: ignoring untrusted state file"' >&2
echo 'forge-route: offloaded to forge job abc123' >&2
echo 'remote build stdout line'
echo 'forge-route: local (forge wait failed: connection reset token=dummy-secret-val)' >&2
echo 'trailing extra debug line' >&2
exit 78
`
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
		_, _, timedOut, offloaded, reason, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
		if offloaded || timedOut || runErr != nil {
			t.Fatalf("got offloaded=%v timedOut=%v runErr=%v, want local fallback", offloaded, timedOut, runErr)
		}
		want := "forge-route local fallback (exit 78): forge-route: local (forge wait failed: connection reset token=[redacted]"
		if reason != want {
			t.Fatalf("fallbackReason = %q, want %q", reason, want)
		}
		for _, forbidden := range []string{"hosttelemetry", "offloaded to forge job", "remote build stdout", "dummy-secret-val", "trailing extra debug line"} {
			if strings.Contains(reason, forbidden) {
				t.Errorf("fallbackReason leaked %q: %q", forbidden, reason)
			}
		}
	})

	t.Run("plain fallback output without prefix still uses first sanitized line", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-plain-fallback")
		script := "#!/bin/sh\necho 'forge unreachable' >&2\necho 'second debug line' >&2\nexit 78\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
		_, _, timedOut, offloaded, reason, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
		if offloaded || timedOut || runErr != nil {
			t.Fatalf("got offloaded=%v timedOut=%v runErr=%v, want local fallback", offloaded, timedOut, runErr)
		}
		want := "forge-route local fallback (exit 78): forge unreachable"
		if reason != want {
			t.Fatalf("fallbackReason = %q, want %q", reason, want)
		}
	})

	t.Run("empty exit 78 output keeps default fallback message", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-empty-fallback")
		script := "#!/bin/sh\nexit 78\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
		_, _, timedOut, offloaded, reason, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
		if offloaded || timedOut || runErr != nil {
			t.Fatalf("got offloaded=%v timedOut=%v runErr=%v, want local fallback", offloaded, timedOut, runErr)
		}
		want := "forge-route requested local fallback (exit 78)"
		if reason != want {
			t.Fatalf("fallbackReason = %q, want %q", reason, want)
		}
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type liveSignalWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	needle  string
	seen    chan struct{}
	once    sync.Once
	failErr error
}

func (w *liveSignalWriter) Write(p []byte) (int, error) {
	if w.failErr != nil {
		return 0, w.failErr
	}
	w.mu.Lock()
	_, _ = w.buf.Write(p)
	matched := w.needle != "" && strings.Contains(w.buf.String(), w.needle)
	w.mu.Unlock()
	if matched && w.seen != nil {
		w.once.Do(func() { close(w.seen) })
	}
	return len(p), nil
}

func (w *liveSignalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestTryForgeOffloadStreamsLiveOutputAndKeepsFailureTail(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	t.Run("streams start line before exit and retains head, single truncation note, and failure tail", func(t *testing.T) {
		root := t.TempDir()
		gateFile := filepath.Join(t.TempDir(), "release-gate")
		fakeBin := filepath.Join(t.TempDir(), "forge-route")
		script := "#!/bin/sh\n" +
			"printf 'FORGE_OFFLOAD_START_LINE\\n'\n" +
			"i=0\n" +
			"while [ ! -f \"" + gateFile + "\" ] && [ $i -lt 500 ]; do\n" +
			"  sleep 0.02\n" +
			"  i=$((i + 1))\n" +
			"done\n" +
			"head -c 1400000 /dev/zero | tr '\\0' 'a'\n" +
			"printf '\\nFORGE_FAILURE_SUMMARY: test Foo failed (exit 1)\\n' >&2\n" +
			"exit 1\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}

		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		sink := &liveSignalWriter{
			needle: "FORGE_OFFLOAD_START_LINE",
			seen:   make(chan struct{}),
		}
		reg := &Registry{
			deps: Deps{
				Root:               root,
				ForgeRouteBin:      fakeBin,
				ForgeOffloadOutput: sink,
			},
		}

		type offloadOutcome struct {
			outText        string
			exitCode       int
			timedOut       bool
			runErr         error
			offloaded      bool
			fallbackReason string
		}
		done := make(chan offloadOutcome, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		go func() {
			out, code, timedOut, offloaded, fb, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
			done <- offloadOutcome{out, code, timedOut, runErr, offloaded, fb}
		}()

		select {
		case <-sink.seen:
			// Confirmed: live output arrived before the gate file was written.
		case res := <-done:
			t.Fatalf("tryForgeOffloadDetailed exited before live start line was observed: offloaded=%v code=%d err=%v out=%q",
				res.offloaded, res.exitCode, res.runErr, res.outText)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for live start line on ForgeOffloadOutput")
		}

		// Ensure the process is still waiting on the gate before we release it.
		select {
		case res := <-done:
			t.Fatalf("fake forge-route exited before gate file was created: code=%d err=%v", res.exitCode, res.runErr)
		default:
		}

		if err := os.WriteFile(gateFile, []byte("go\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		res := <-done
		if !res.offloaded || res.timedOut || res.runErr != nil || res.exitCode != 1 || res.fallbackReason != "" {
			t.Fatalf("unexpected outcome: offloaded=%v code=%d timedOut=%v err=%v fb=%q",
				res.offloaded, res.exitCode, res.timedOut, res.runErr, res.fallbackReason)
		}
		if !strings.Contains(res.outText, "FORGE_OFFLOAD_START_LINE") {
			t.Fatalf("captured output lost head start line")
		}
		if !strings.Contains(res.outText, "FORGE_FAILURE_SUMMARY: test Foo failed (exit 1)") {
			t.Fatalf("captured output lost final failure summary tail")
		}
		if count := strings.Count(res.outText, "[output truncated:"); count != 1 {
			t.Fatalf("expected exactly 1 truncation marker, got %d", count)
		}
		if !strings.Contains(sink.String(), "FORGE_FAILURE_SUMMARY: test Foo failed (exit 1)") {
			t.Fatalf("live sink did not receive final failure summary")
		}
	})

	t.Run("nil ForgeOffloadOutput keeps head and tail cleanly", func(t *testing.T) {
		root := t.TempDir()
		fakeBin := filepath.Join(t.TempDir(), "forge-route-nil")
		script := "#!/bin/sh\n" +
			"printf 'HEAD_NIL_SINK\\n'\n" +
			"head -c 1300000 /dev/zero | tr '\\0' 'b'\n" +
			"printf '\\nTAIL_NIL_SINK\\n'\n" +
			"exit 2\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}

		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := &Registry{deps: Deps{Root: root, ForgeRouteBin: fakeBin}}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		out, code, timedOut, offloaded, fb, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
		if !offloaded || timedOut || runErr != nil || code != 2 || fb != "" {
			t.Fatalf("unexpected outcome: offloaded=%v code=%d timedOut=%v err=%v fb=%q", offloaded, code, timedOut, runErr, fb)
		}
		if !strings.Contains(out, "HEAD_NIL_SINK") || !strings.Contains(out, "TAIL_NIL_SINK") {
			t.Fatalf("expected both head and tail in output")
		}
		if count := strings.Count(out, "[output truncated:"); count != 1 {
			t.Fatalf("expected exactly 1 truncation marker, got %d", count)
		}
	})

	t.Run("failing ForgeOffloadOutput writer does not fail or SIGPIPE subprocess", func(t *testing.T) {
		root := t.TempDir()
		doneFile := filepath.Join(t.TempDir(), "completed")
		fakeBin := filepath.Join(t.TempDir(), "forge-route-errsink")
		script := "#!/bin/sh\n" +
			"printf 'HEAD_FAILING_SINK\\n'\n" +
			"head -c 1300000 /dev/zero | tr '\\0' 'c'\n" +
			"printf '\\nTAIL_FAILING_SINK\\n'\n" +
			"touch \"" + doneFile + "\"\n" +
			"exit 0\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}

		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := &Registry{
			deps: Deps{
				Root:               root,
				ForgeRouteBin:      fakeBin,
				ForgeOffloadOutput: &liveSignalWriter{failErr: errors.New("broken output sink")},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		out, code, timedOut, offloaded, fb, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
		if !offloaded || timedOut || runErr != nil || code != 0 || fb != "" {
			t.Fatalf("unexpected outcome: offloaded=%v code=%d timedOut=%v err=%v fb=%q", offloaded, code, timedOut, runErr, fb)
		}
		if _, err := os.Stat(doneFile); err != nil {
			t.Fatalf("script did not complete with failing sink: %v", err)
		}
		if !strings.Contains(out, "HEAD_FAILING_SINK") || !strings.Contains(out, "TAIL_FAILING_SINK") {
			t.Fatalf("expected head and tail despite failing sink")
		}
	})

	t.Run("exit 78 fallback preserves sanitized first-line advisory", func(t *testing.T) {
		root := t.TempDir()
		fakeBin := filepath.Join(t.TempDir(), "forge-route-fb78")
		script := "#!/bin/sh\n" +
			"printf 'forge-route: local fallback (mac calm)\\n' >&2\n" +
			"head -c 1200000 /dev/zero | tr '\\0' 'd'\n" +
			"printf '\\nTRAILING_LINE\\n'\n" +
			"exit 78\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}

		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		sink := &liveSignalWriter{}
		reg := &Registry{
			deps: Deps{
				Root:               root,
				ForgeRouteBin:      fakeBin,
				ForgeOffloadOutput: sink,
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		out, code, timedOut, offloaded, fb, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
		if offloaded || timedOut || runErr != nil || code != 0 || out != "" {
			t.Fatalf("unexpected fallback outcome: offloaded=%v code=%d timedOut=%v err=%v out=%q", offloaded, code, timedOut, runErr, out)
		}
		if !strings.Contains(fb, "forge-route local fallback (exit 78): forge-route: local fallback (mac calm)") {
			t.Fatalf("fallbackReason = %q, want sanitized first line", fb)
		}
	})
}

func TestTryForgeOffloadDetachedReattachWithOffsetsAndDedup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	stateDir := t.TempDir()
	callsFile := filepath.Join(stateDir, "calls.log")
	attemptFile := filepath.Join(stateDir, "attempt.txt")
	fakeBin := filepath.Join(t.TempDir(), "forge-route")

	script := `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "` + callsFile + `"
if [ "${1:-}" = "attach" ]; then
  job_id="${2:-}"
  offset=0
  shift 2 || true
  while [ $# -gt 0 ]; do
    case "$1" in
      --offset)
        offset="${2:-0}"
        shift 2
        ;;
      *)
        shift
        ;;
    esac
  done
  n=0
  if [ -f "` + attemptFile + `" ]; then
    n=$(cat "` + attemptFile + `")
  fi
  n=$((n + 1))
  printf '%s' "$n" > "` + attemptFile + `"
  full_log=$'line-1-alpha\nline-2-beta\nline-3-gamma\n'
  if [ "$n" -eq 1 ]; then
    # Emit first 13 bytes ("line-1-alpha\n") and simulate SSH drop (255).
    printf '%s' "${full_log:$offset:13}"
    echo "ssh: connection reset" >&2
    exit 255
  fi
  if [ "$n" -eq 2 ]; then
    # Simulate daemon restart (69) with no additional bytes.
    echo "forge-sched: daemon unavailable" >&2
    exit 69
  fi
  # Attempt 3: emit remaining unseen bytes from offset and succeed.
  printf '%s' "${full_log:$offset}"
  exit 0
fi

# Submit path must pass --detach and --heartbeat-ttl 180.
has_detach=0
has_ttl=0
prev=""
for arg in "$@"; do
  if [ "$arg" = "--detach" ]; then
    has_detach=1
  fi
  if [ "$prev" = "--heartbeat-ttl" ] && [ "$arg" = "180" ]; then
    has_ttl=1
  fi
  prev="$arg"
done
if [ "$has_detach" -ne 1 ] || [ "$has_ttl" -ne 1 ]; then
  echo "missing --detach or --heartbeat-ttl 180: $*" >&2
  exit 99
fi
echo "forge-route: offloaded to forge job job-reattach-7" >&2
echo "job-reattach-7"
exit 0
`
	if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out, code, timedOut, offloaded, fallbackReason, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
	if !offloaded || timedOut || runErr != nil || code != 0 || fallbackReason != "" {
		t.Fatalf("tryForgeOffloadDetailed = (code=%d timedOut=%v err=%v offloaded=%v fallback=%q out=%q), want exit 0 offloaded",
			code, timedOut, runErr, offloaded, fallbackReason, out)
	}
	wantOut := "line-1-alpha\nline-2-beta\nline-3-gamma\n"
	if out != wantOut {
		t.Fatalf("combined stdout = %q, want deduplicated %q", out, wantOut)
	}
	rawCalls, err := readStubFile(callsFile)
	if err != nil {
		t.Fatalf("read calls log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawCalls)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 forge-route invocations (1 submit + 3 attach), got %d:\n%s", len(lines), string(rawCalls))
	}
	if !strings.Contains(lines[0], "--detach") || !strings.Contains(lines[0], "--heartbeat-ttl 180") {
		t.Fatalf("submit call missing --detach --heartbeat-ttl 180: %q", lines[0])
	}
	wantAttach := []string{
		"attach job-reattach-7 --offset 0",
		"attach job-reattach-7 --offset 13",
		"attach job-reattach-7 --offset 13",
	}
	for i, want := range wantAttach {
		if lines[i+1] != want {
			t.Errorf("attach attempt %d = %q, want %q", i+1, lines[i+1], want)
		}
	}
}

func TestTryForgeOffloadCancelDuringAttachCallsForgeRouteCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	stateDir := t.TempDir()
	attachedMarker := filepath.Join(stateDir, "attached")
	cancelFile := filepath.Join(stateDir, "canceled.txt")
	fakeBin := filepath.Join(t.TempDir(), "forge-route")

	script := `#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = "attach" ]; then
  touch "` + attachedMarker + `"
  sleep 30
  exit 0
fi
if [ "${1:-}" = "cancel" ]; then
  printf '%s\n' "${2:-}" > "` + cancelFile + `"
  exit 0
fi
echo "job-cancel-99"
exit 0
`
	if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(attachedMarker); err == nil {
				cancel()
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	_, _, _, offloaded, _, _ := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
	if !offloaded {
		t.Fatal("expected offloaded=true")
	}
	canceled, err := readStubFile(cancelFile)
	if err != nil {
		t.Fatalf("expected forge-route cancel <job-id> to be invoked on ctx cancel, read %s: %v", cancelFile, err)
	}
	if strings.TrimSpace(string(canceled)) != "job-cancel-99" {
		t.Fatalf("canceled job id = %q, want %q", strings.TrimSpace(string(canceled)), "job-cancel-99")
	}
}

func TestTryForgeOffloadFallsBackToStandardOffloadOnOlderForgeRoute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	fakeBin := filepath.Join(t.TempDir(), "forge-route-legacy")
	script := `#!/usr/bin/env bash
set -euo pipefail
for arg in "$@"; do
  if [ "$arg" = "--heartbeat-ttl" ]; then
    echo "flag provided but not defined: -heartbeat-ttl" >&2
    exit 2
  fi
done
echo "legacy offload ok"
exit 0
`
	if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, code, timedOut, offloaded, fallbackReason, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
	if !offloaded || timedOut || runErr != nil || code != 0 || fallbackReason != "" {
		t.Fatalf("legacy fallback = (code=%d timedOut=%v err=%v offloaded=%v fallback=%q out=%q)",
			code, timedOut, runErr, offloaded, fallbackReason, out)
	}
	if strings.TrimSpace(out) != "legacy offload ok" {
		t.Fatalf("legacy fallback stdout = %q, want %q", out, "legacy offload ok\n")
	}
}

func TestTryForgeOffloadDetailedArtifactsAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	script := `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$@" > ` + argsFile + `
if [ "${FAKE_FALLBACK:-}" = "1" ]; then
  echo "forge-route: local (forge unreachable)" >&2
  exit 78
fi
while [ "$1" != --artifact-dir ]; do shift; done
mkdir -p "$2/dist" "$2/reports"
echo app > "$2/dist/app"
echo cover > "$2/reports/coverage.out"
echo "build ok"
exit 0
`
	if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Artifact patterns forward to forge-route with --artifact <pat> and an --artifact-dir
	//    outside the repository, and the files put there are written to the repository.
	patterns := &artifactRequest{patterns: []string{"dist/app", "reports/*.out"}, admit: func(string) error { return nil }}
	outcome := reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", patterns)
	out, code, timedOut, offloaded, fallbackReason, runErr := offloadParts(outcome)
	retrieved := outcome.retrieved
	if !offloaded || timedOut || runErr != nil || code != 0 || fallbackReason != "" {
		t.Fatalf("offload with artifacts: offloaded=%v code=%d timedOut=%v err=%v fallback=%q out=%q", offloaded, code, timedOut, runErr, fallbackReason, out)
	}
	rawArgs, err := readStubFile(argsFile)
	if err != nil {
		t.Fatalf("read captured args: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	dirIdx := slices.Index(gotArgs, "--artifact-dir")
	if dirIdx < 0 || dirIdx+1 >= len(gotArgs) {
		t.Fatalf("missing --artifact-dir in forge-route argv: %v", gotArgs)
	}
	staged := gotArgs[dirIdx+1]
	if pathWithin(dir, staged) {
		t.Fatalf("forge-route was told to write artifacts to %q, inside the repository", staged)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("the directory artifacts were received in is still there: %v", err)
	}
	joinedArgs := strings.Join(gotArgs, "\n")
	for _, want := range []string{"--artifact\ndist/app", "--artifact\nreports/*.out"} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("forge-route argv missing %q:\n%s", want, joinedArgs)
		}
	}
	wantRetrieved := []string{"dist/app", "reports/coverage.out"}
	if !slices.Equal(retrieved, wantRetrieved) {
		t.Fatalf("retrieved artifacts = %v, want %v", retrieved, wantRetrieved)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "dist", "app")); err != nil || string(got) != "app\n" {
		t.Fatalf("dist/app = %q, %v", got, err)
	}

	// 2. Exit 78 local fallback is preserved when artifact patterns are passed.
	fakeFallback := filepath.Join(t.TempDir(), "forge-route-fb")
	fbScript := `#!/usr/bin/env bash
printf '%s\n' "$@" > ` + argsFile + `
echo "forge-route: local (forge tier severe)" >&2
exit 78
`
	if err := execfiletest.WriteFile(fakeFallback, []byte(fbScript)); err != nil {
		t.Fatal(err)
	}
	regFB := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeFallback}}
	outcome = regFB.tryForgeOffloadDetailed(ctx, "go test ./...", "", patterns)
	_, _, _, offloaded, fallbackReason, _ = offloadParts(outcome)
	retrieved = outcome.retrieved
	if offloaded {
		t.Fatal("exit 78 with artifacts should fall back locally (offloaded=false)")
	}
	if !strings.Contains(fallbackReason, "exit 78") {
		t.Fatalf("fallbackReason = %q, want mention of exit 78", fallbackReason)
	}
	if len(retrieved) != 0 {
		t.Fatalf("retrieved artifacts on fallback = %v, want empty", retrieved)
	}
}

func TestForgeOffloadExplicitPriorityFlag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir := t.TempDir()
	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	script := "#!/usr/bin/env bash\nprintf 'argv: %s\\n' \"$*\"\nexit 0\n"
	if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: dir, ForgeRouteBin: fakeBin}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, code, timedOut, offloaded, fb, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", forgeOffloadPriorityInteractive, nil))
	if !offloaded || timedOut || runErr != nil || code != 0 || fb != "" {
		t.Fatalf("interactive offload failed: offloaded=%v code=%d timedOut=%v err=%v fb=%q out=%q", offloaded, code, timedOut, runErr, fb, out)
	}
	if !strings.Contains(out, "--priority gate") {
		t.Fatalf("interactive offload omitted explicit --priority gate: %q", out)
	}

	out, code, timedOut, offloaded, fb, runErr = offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", forgeOffloadPriorityBackground, nil))
	if !offloaded || timedOut || runErr != nil || code != 0 || fb != "" {
		t.Fatalf("background offload failed: offloaded=%v code=%d timedOut=%v err=%v fb=%q out=%q", offloaded, code, timedOut, runErr, fb, out)
	}
	if !strings.Contains(out, "--priority adhoc") {
		t.Fatalf("background offload omitted explicit --priority adhoc: %q", out)
	}

	out, code, timedOut, offloaded, fb, runErr = offloadParts(reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil))
	if !offloaded || timedOut || runErr != nil || code != 0 || fb != "" {
		t.Fatalf("default priority offload failed: offloaded=%v code=%d timedOut=%v err=%v fb=%q out=%q", offloaded, code, timedOut, runErr, fb, out)
	}
	if !strings.Contains(out, "--priority gate") {
		t.Fatalf("empty priority offload did not default to explicit --priority gate: %q", out)
	}
}

func TestForgeRouteEnvForwardsCalmMacSpillVars(t *testing.T) {
	t.Setenv("FORGE_ROUTE_FORGE_SPEEDUP", "3.5")
	t.Setenv("FORGE_ROUTE_CALM_SPILL", "1")
	t.Setenv("FORGE_ROUTE_CALM_SPILL_MIN_MEM_MIB", "4096")
	t.Setenv("FORGE_ROUTE_SHARDS", "auto")

	root := t.TempDir()
	for name, env := range map[string][]string{
		"ForgeRouteProbeEnv": ForgeRouteProbeEnv(root),
		"forgeRouteEnv":      forgeRouteEnv(root),
	} {
		joined := "\n" + strings.Join(env, "\n") + "\n"
		for _, want := range []string{
			"FORGE_ROUTE_FORGE_SPEEDUP=3.5",
			"FORGE_ROUTE_CALM_SPILL=1",
			"FORGE_ROUTE_CALM_SPILL_MIN_MEM_MIB=4096",
			"FORGE_ROUTE_SHARDS=auto",
		} {
			if !strings.Contains(joined, "\n"+want+"\n") {
				t.Errorf("%s missing %s", name, want)
			}
		}
	}
}

func TestTryForgeOffloadDetailedCalmMacWithoutForce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	root := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("FORGE_ROUTE_FORCE", "")
	t.Setenv("FORGE_ROUTE_FORGE_SPEEDUP", "3.5")
	t.Setenv("FORGE_ROUTE_CALM_SPILL", "1")
	t.Setenv("FORGE_ROUTE_CALM_SPILL_MIN_MEM_MIB", "4096")

	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	script := `#!/usr/bin/env bash
set -euo pipefail
for arg in "$@"; do
  if [ "$arg" = "--force" ]; then
    echo "unexpected --force flag" >&2
    exit 78
  fi
done
if [ -n "${FORGE_ROUTE_FORCE:-}" ]; then
  echo "unexpected FORGE_ROUTE_FORCE=$FORGE_ROUTE_FORCE" >&2
  exit 78
fi
if [ "${FORGE_ROUTE_FORGE_SPEEDUP:-}" != "3.5" ] || [ "${FORGE_ROUTE_CALM_SPILL:-}" != "1" ] || [ "${FORGE_ROUTE_CALM_SPILL_MIN_MEM_MIB:-}" != "4096" ]; then
  echo "missing calm-mac spill env vars" >&2
  exit 78
fi
if [ -z "${FORGE_ROUTE_STATE_FILE:-}" ] || [ ! -f "$FORGE_ROUTE_STATE_FILE" ]; then
  echo "missing calm FORGE_ROUTE_STATE_FILE" >&2
  exit 78
fi
echo "calm-mac offload ok: $*"
exit 0
`
	if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	calmSnap := PressureSnapshot{
		Tier:          "clear",
		PressureLevel: hosttelemetry.PressureNormal,
		Load1:         1.0,
		SwapHot:       false,
		SampledAt:     now,
	}
	reg := &Registry{
		deps: Deps{
			Root:          root,
			ForgeRouteBin: fakeBin,
			PressureSnapshot: func() (PressureSnapshot, bool) {
				return calmSnap, true
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, code, timedOut, offloaded, fallbackReason, runErr := offloadParts(reg.tryForgeOffloadDetailed(ctx, "cargo test --workspace", "", nil))
	if !offloaded || code != 0 || timedOut || runErr != nil || fallbackReason != "" {
		t.Fatalf("tryForgeOffloadDetailed(calm Mac without FORGE_ROUTE_FORCE): offloaded=%v code=%d timedOut=%v err=%v fallback=%q out=%q",
			offloaded, code, timedOut, runErr, fallbackReason, out)
	}
	if !strings.Contains(out, "calm-mac offload ok:") {
		t.Fatalf("unexpected offload output: %q", out)
	}
}
