package devcouncil

import (
	"context"
	"os"
	"path/filepath"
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
