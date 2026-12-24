package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

func resolveLiveDevCouncilBinary(t *testing.T, name, envKey string) string {
	t.Helper()
	if explicit := strings.TrimSpace(os.Getenv(envKey)); explicit != "" {
		if info, err := os.Stat(explicit); err == nil && !info.IsDir() {
			return explicit
		}
		t.Fatalf("%s=%q does not exist", envKey, explicit)
	}
	if found, err := exec.LookPath(name); err == nil {
		return found
	}
	exeName := name
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	// Check sibling DevCouncil checkout (e.g. /app/DevCouncil/rust/target/{release,debug}).
	wd, err := os.Getwd()
	if err == nil {
		repoRoot := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
		parent := filepath.Dir(repoRoot)
		for _, profile := range []string{"release", "debug"} {
			candidate := filepath.Join(parent, "DevCouncil", "rust", "target", profile, exeName)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

// allowSlowLiveProbes raises doctor's time budgets for one test. The live tests
// check what real binaries report, not how fast an unoptimized build answers on
// a loaded runner: a debug devmap went past the 5s budget on macOS CI. 30s is
// the longest probe timeout dc-compat accepts.
func allowSlowLiveProbes(t *testing.T) {
	t.Helper()
	probe, group := compatProbeBudget, doctorProbeGroupBudget
	compatProbeBudget, doctorProbeGroupBudget = 30*time.Second, 2*time.Minute
	t.Cleanup(func() { compatProbeBudget, doctorProbeGroupBudget = probe, group })
}

// TestDoctorLiveRealCompatAndCompanionBinaries exercises manvi doctor against
// real compiled dc-compat, devmap, and dcstore binaries. The real dc-compat is
// named through DC_COMPAT_BINARY, the only way Manvi consults it, so every
// verdict must pass both the in-process verifier and the real dc-compat, whose
// reported manifest digest must match the one Manvi pins.
func TestDoctorLiveRealCompatAndCompanionBinaries(t *testing.T) {
	dcCompat := resolveLiveDevCouncilBinary(t, "dc-compat", "DC_LIVE_DC_COMPAT_BIN")
	devmap := resolveLiveDevCouncilBinary(t, "devmap", "DC_LIVE_DEVMAP_BIN")
	dcstore := resolveLiveDevCouncilBinary(t, "dcstore", "DC_LIVE_DCSTORE_BIN")

	if dcCompat == "" || devmap == "" || dcstore == "" {
		if os.Getenv("DC_LIVE_REQUIRE_BINARIES") == "1" {
			t.Fatalf("missing live DevCouncil binaries: dc-compat=%q devmap=%q dcstore=%q", dcCompat, devmap, dcstore)
		}
		t.Skipf("skipping live contract test (real dc-compat/devmap/dcstore binaries not found; set DC_LIVE_REQUIRE_BINARIES=1 to require)")
	}

	allowSlowLiveProbes(t)

	// Name the real dc-compat explicitly: Manvi never looks dc-compat up on
	// PATH, so this is what makes it a second, independent verifier here.
	t.Setenv(envCompatBinary, dcCompat)
	pathDirs := []string{
		filepath.Dir(dcCompat),
		filepath.Dir(devmap),
		filepath.Dir(dcstore),
	}
	if cur := os.Getenv("PATH"); cur != "" {
		pathDirs = append(pathDirs, cur)
	}
	t.Setenv("PATH", strings.Join(pathDirs, string(os.PathListSeparator)))
	t.Setenv("MANVI_STORE_BINARY", dcstore)
	t.Setenv("MANVI_MAP_BINARY", devmap)

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "dcstore", path: dcstore},
		{name: "devmap", path: devmap},
	} {
		res, err := verifyCompanionBinary(t.Context(), tc.name, tc.path)
		if err != nil {
			t.Fatalf("verifyCompanionBinary(%s, %s) failed against real dc-compat: %v", tc.name, tc.path, err)
		}
		if !res.OK || res.Status != "compatible" {
			t.Fatalf("real dc-compat rejected %s: status=%q detail=%q mismatches=%+v missing=%+v", tc.name, res.Status, res.Detail, res.Mismatches, res.MissingFields)
		}
	}

	root := t.TempDir()
	t.Chdir(root)
	defer setProjectRootForTest(root)()
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, forbidden := range []string{
		"stale `dc-compat` verifier",
		"compatibility verifier failed closed",
		"manifest_digest=",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("manvi doctor failed compatibility check against real binaries (found %q):\n%s", forbidden, text)
		}
	}
}
