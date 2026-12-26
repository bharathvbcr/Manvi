package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

const liveDevmapScanTimeout = 30 * time.Second

func requireLiveDevmapBinary(t *testing.T) string {
	t.Helper()
	if envBin := strings.TrimSpace(os.Getenv("MANVI_MAP_BINARY")); envBin != "" {
		info, err := os.Stat(envBin)
		if err != nil || info.IsDir() {
			t.Fatalf("MANVI_MAP_BINARY=%q is not an executable file: %v", envBin, err)
		}
		return envBin
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	manviRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	candidates := []string{
		filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "debug", "devmap"),
		filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "release", "devmap"),
	}
	if p, err := exec.LookPath("devmap"); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		info, err := os.Stat(c)
		if err == nil && !info.IsDir() {
			return c
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("devmap binary is not built on Windows CI")
	}
	t.Skip("pinned devmap binary not available on host; set MANVI_MAP_BINARY or build ../DevCouncil/rust")
	return ""
}

func runLiveDevmapCLI(ctx context.Context, t *testing.T, bin, dir string, args ...string) []byte {
	t.Helper()
	runCtx, cancel := context.WithTimeout(ctx, liveDevmapScanTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // G204: bin is the pinned devmap binary under test, args are fixed by the test
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("devmap %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func TestLiveDevmapScanUntestedFlagsOnlyUntestedChangedFiles(t *testing.T) {
	devmapBin := requireLiveDevmapBinary(t)
	ctx := t.Context()

	root := scanRepo(t, map[string]string{
		"go.mod": "module example.com/scanlive\n\ngo 1.24\n",
		"pkg/covered.go": `package pkg

func CoveredHelper(x int) int {
	return x + 1
}
`,
		"pkg/covered_test.go": `package pkg

import "testing"

func TestCoveredHelper(t *testing.T) {
	if got := CoveredHelper(1); got != 2 {
		t.Fatalf("got %d, want 2", got)
	}
}
`,
		"pkg/untested.go": `package pkg

func UntestedHelper(x int) int {
	return x * 3
}
`,
	})
	base := gitIn(t, root, "rev-parse", "HEAD")

	writeFiles(t, root, map[string]string{
		"pkg/covered.go": `package pkg

func CoveredHelper(x int) int {
	return x + 2
}
`,
		"pkg/untested.go": `package pkg

func UntestedHelper(x int) int {
	return x * 4
}
`,
	})
	gitIn(t, root, "commit", "-q", "-am", "modify covered and untested helpers")

	buildOut := runLiveDevmapCLI(ctx, t, devmapBin, root, "--root", root, "build", "--manifest", "--json")
	if !json.Valid(buildOut) {
		t.Fatalf("devmap build --manifest --json returned invalid JSON: %s", buildOut)
	}

	runner, err := NewScanRunner(ScanDeps{
		Devmap: func(_ context.Context, r string) ScanDevmap { return mapclient.New(devmapBin, r) },
		Text: func(context.Context, string) ScanText {
			return &scanFakeText{refs: map[string][]string{}, truncated: map[string]bool{}}
		},
		Board:    &scanFakeBoard{},
		Deadline: liveDevmapScanTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	startGot, startErr := runner.Start(ctx, json.RawMessage(fmt.Sprintf(`{"repo_root":%q,"since":%q}`, root, base)))
	if startErr != nil {
		t.Fatalf("Start failed: %+v", startErr)
	}
	scanID := asScanView(t, startGot).ScanID

	deadline := time.Now().Add(liveDevmapScanTimeout)
	var v ScanView
	for time.Now().Before(deadline) {
		got, getErr := runner.Get(json.RawMessage(fmt.Sprintf(`{"scan_id":%q}`, scanID)))
		if getErr != nil {
			t.Fatalf("Get failed: %+v", getErr)
		}
		v = asScanView(t, got)
		if v.State != scanRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v.State != scanDone {
		t.Fatalf("scan state = %q error=%q coverage=%+v", v.State, v.Error, v.Coverage)
	}

	cov := coverageOf(t, v, scanUntested)
	if cov.Status != "ok" {
		t.Fatalf("changed_untested coverage = %+v, want status ok", cov)
	}

	var untestedTitles []string
	for _, p := range v.Proposals {
		if p.Category == scanUntested {
			untestedTitles = append(untestedTitles, p.Title)
		}
	}
	if len(untestedTitles) != 1 || !strings.Contains(untestedTitles[0], "pkg/untested.go") {
		t.Fatalf("changed_untested proposals = %v, want only pkg/untested.go", untestedTitles)
	}
}
