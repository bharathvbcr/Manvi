package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var initTraceLineRe = regexp.MustCompile(`^init (\S+) @\S+ ms, ([0-9.]+) ms clock, (\d+) bytes, (\d+) allocs`)

// TestStartupInitTraceBudget enforces that package init() before main() stays
// lean on `manvi version`. Baseline bharathvbcr/Manvi@1937cf24 spent ~16.94 ms
// and 39,672 allocations in init() (22,308 from jsonschema/v6, ~9,400 from
// Manvi packages, and ~7,500 from pinned DevCouncil packages).
func TestStartupInitTraceBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary build in -short mode")
	}

	binPath := filepath.Join(t.TempDir(), "manvi")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", binPath, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build manvi: %v\n%s", err, out)
	}

	// Take the minimum init clock of at least 3 runs, while verifying deterministic
	// allocation counts on every run. A loaded CI host can slow three runs in a row,
	// so keep sampling while the minimum is over budget: real init work never gets
	// under it, however many runs there are.
	const (
		minRuns   = 3
		maxRuns   = 30
		maxInitMS = 4.0
	)
	var (
		minTotalMS  = 1e9
		minNonDCMS  = 1e9
		totalAllocs int
		nonDCAllocs int
		dcAllocs    int
		topLines    []string
	)

	for run := 0; run < maxRuns && (run < minRuns || minTotalMS >= maxInitMS); run++ {
		cmd := exec.CommandContext(t.Context(), binPath, "version")
		cmd.Env = append(os.Environ(),
			"GODEBUG=inittrace=1",
			"MANVI_HARNESS_INIT_ENABLED=false",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run %d: manvi version failed: %v\n%s", run, err, out)
		}

		var runTotalMS, runNonDCMS float64
		var runTotalAllocs, runNonDCAllocs, runDCAllocs int
		type entry struct {
			pkg    string
			ms     float64
			allocs int
		}
		var entries []entry
		for _, line := range strings.Split(string(out), "\n") {
			m := initTraceLineRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			pkg := m[1]
			ms, _ := strconv.ParseFloat(m[2], 64)
			allocs, _ := strconv.Atoi(m[4])
			runTotalMS += ms
			runTotalAllocs += allocs
			if strings.HasPrefix(pkg, "github.com/bharathvbcr/DevCouncil/") {
				runDCAllocs += allocs
			} else {
				runNonDCMS += ms
				runNonDCAllocs += allocs
			}
			entries = append(entries, entry{pkg: pkg, ms: ms, allocs: allocs})
		}
		if len(entries) == 0 {
			t.Fatalf("no GODEBUG=inittrace=1 lines observed in output:\n%s", out)
		}
		if runTotalMS < minTotalMS {
			minTotalMS = runTotalMS
		}
		if runNonDCMS < minNonDCMS {
			minNonDCMS = runNonDCMS
		}
		totalAllocs = runTotalAllocs
		nonDCAllocs = runNonDCAllocs
		dcAllocs = runDCAllocs
		if run == 0 {
			sort.Slice(entries, func(i, j int) bool { return entries[i].allocs > entries[j].allocs })
			for i := 0; i < len(entries) && i < 10; i++ {
				topLines = append(topLines, entries[i].pkg+"="+strconv.Itoa(entries[i].allocs))
			}
		}
	}

	t.Logf("inittrace: total_allocs=%d (non_devcouncil=%d, devcouncil=%d) min_total_ms=%.2f min_non_dc_ms=%.2f top=%v",
		totalAllocs, nonDCAllocs, dcAllocs, minTotalMS, minNonDCMS, topLines)

	// Manvi + stdlib packages must stay well below 2,000 init allocs and 4 ms.
	const maxNonDCAllocs = 2000
	if nonDCAllocs >= maxNonDCAllocs {
		t.Errorf("non-DevCouncil init allocations = %d, want < %d (top: %v)", nonDCAllocs, maxNonDCAllocs, topLines)
	}
	if minNonDCMS >= maxInitMS {
		t.Errorf("min non-DevCouncil init clock = %.2f ms, want < %.2f ms", minNonDCMS, maxInitMS)
	}

	// Once the pinned DevCouncil module includes the lazy-init fixes, enforce
	// the full-binary < 4,000 allocs and < 4.0 ms total init budget.
	if dcAllocs < 500 {
		const maxTotalAllocs = 4000
		if totalAllocs >= maxTotalAllocs {
			t.Errorf("total init allocations = %d, want < %d (top: %v)", totalAllocs, maxTotalAllocs, topLines)
		}
		if minTotalMS >= maxInitMS {
			t.Errorf("min total init clock = %.2f ms, want < %.2f ms", minTotalMS, maxInitMS)
		}
	}
}
