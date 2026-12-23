package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcverify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

func liveCompatRequired() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_REQUIRE_LIVE_COMPAT"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func resolveLiveCompatBinary(t *testing.T, primaryEnv, fallbackEnv, binName string) string {
	t.Helper()
	for _, key := range []string{primaryEnv, fallbackEnv} {
		if key == "" {
			continue
		}
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			info, err := os.Stat(v)
			if err != nil || info.IsDir() {
				t.Fatalf("%s=%q is not an executable file: %v", key, v, err)
			}
			return v
		}
	}
	if liveCompatRequired() {
		t.Fatalf("MANVI_REQUIRE_LIVE_COMPAT=1 requires %s (or %s) to point to a compiled %s binary", primaryEnv, fallbackEnv, binName)
	}
	if p, err := exec.LookPath(binName); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		t.Skipf("%s binary is not built on Windows CI", binName)
	}
	t.Skipf("live %s binary not available; set %s or MANVI_REQUIRE_LIVE_COMPAT=1 in CI", binName, primaryEnv)
	return ""
}

// TestLiveCompatEntrypointDevmap is the explicit cross-repo compatibility
// entrypoint for DevCouncil's `devmap` binary (status + stdio v4 repo-map).
func TestLiveCompatEntrypointDevmap(t *testing.T) {
	devmapBin := resolveLiveCompatBinary(t, "MANVI_MAP_BINARY", "DEVMAP_BIN", "devmap")
	root := initLiveDevmapFixture(t, devmapBin)
	ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer cancel()

	client := devmap.New(devmapBin, root)
	status, err := client.Status(devmap.WithCall(ctx))
	if err != nil {
		t.Fatalf("devmap client.Status failed: %v", err)
	}
	if status == nil || status.HostContractVersion != devmap.HostContractVersion || !status.QueryReady || !status.IsFresh {
		t.Fatalf("unexpected devmap status: %+v (want HostContractVersion=%d)", status, devmap.HostContractVersion)
	}

	repoMapOut := runLiveDevmapCLI(ctx, t, devmapBin, root, "--root", root, "repo-map", "--json")
	var repoMap map[string]any
	if err := json.Unmarshal(repoMapOut, &repoMap); err != nil {
		t.Fatalf("devmap repo-map --json returned invalid JSON: %v\n%s", err, repoMapOut)
	}
	walkVal, ok := repoMap["walk_incomplete"]
	if !ok {
		t.Fatalf("devmap repo-map --json omitted walk_incomplete field: %s", repoMapOut)
	}
	if walkVal != nil {
		if _, isStr := walkVal.(string); !isStr {
			t.Fatalf("devmap repo-map --json walk_incomplete = %T (%v), want null or string", walkVal, walkVal)
		}
	}
}

// TestLiveCompatEntrypointDCVerify is the explicit cross-repo compatibility
// entrypoint for DevCouncil's `dcverify` binary.
func TestLiveCompatEntrypointDCVerify(t *testing.T) {
	verifyBin := resolveLiveCompatBinary(t, "DCVERIFY_BIN", "MANVI_VERIFY_BINARY", "dcverify")
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer cancel()

	client := dcverify.New(verifyBin, root)
	if err := client.Available(ctx); err != nil {
		t.Fatalf("dcverify Available failed: %v", err)
	}
	health, err := client.Health(ctx)
	if err != nil {
		t.Fatalf("dcverify Health failed: %v", err)
	}
	if health == nil || !health.OK {
		t.Fatalf("dcverify Health returned not ok: %+v", health)
	}
}

// TestLiveCompatEntrypointDCStore is the explicit cross-repo compatibility
// entrypoint for DevCouncil's `dcstore` binary.
func TestLiveCompatEntrypointDCStore(t *testing.T) {
	storeBin := resolveLiveCompatBinary(t, "DCSTORE_BIN", "MANVI_STORE_BINARY", "dcstore")
	dbPath := filepath.Join(t.TempDir(), "compat.sqlite")
	ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer cancel()

	client := storeguard.NewClient(t, storeBin, dbPath)

	// Touch the store to initialize the SQLite schema, then verify health and ready RPCs.
	if _, err := client.ActiveLeases(ctx); err != nil {
		t.Fatalf("dcstore ActiveLeases failed: %v", err)
	}
	if err := client.Available(ctx); err != nil {
		t.Fatalf("dcstore Available failed: %v", err)
	}
	if _, err := client.ReadyTasks(ctx, store.ReadyEnforce); err != nil {
		t.Fatalf("dcstore ReadyTasks failed: %v", err)
	}
}

// TestLiveCompatEntrypointDCGrep is the explicit cross-repo compatibility
// entrypoint for DevCouncil's `dcgrep` binary.
func TestLiveCompatEntrypointDCGrep(t *testing.T) {
	grepBin := resolveLiveCompatBinary(t, "DCGREP_BIN", "MANVI_GREP_BINARY", "dcgrep")
	root := t.TempDir()
	seedGrepTree(t, root)
	ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer cancel()

	client := dcgrep.New(grepBin, root)
	if err := client.Available(ctx); err != nil {
		t.Fatalf("dcgrep Available failed: %v", err)
	}
	res, err := client.Search(ctx, dcgrep.Request{Pattern: "grepNeedle"})
	if err != nil {
		t.Fatalf("dcgrep Search failed: %v", err)
	}
	if res == nil || !res.OK || len(res.Matches) != 1 || res.Matches[0].Path != "src/handler.go" {
		t.Fatalf("unexpected dcgrep Search result: %+v", res)
	}
}
