package main

import (
	"fmt"
	"math"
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

const (
	// maxInitClockMS is the init clock budget of `manvi version`.
	maxInitClockMS = 4.0
	// The clock is wall time, so a busy machine can only lengthen it, and the
	// lowest run is the one nearest the real cost. On two CPUs shared with 4 to
	// 16 busy processes the lowest of 3 runs of a 1 ms init was over budget in up
	// to 16% of tries, the lowest of 10 or 20 never. An init that is really over
	// budget is over it in every run.
	minInitTraceRuns = 3
	maxInitTraceRuns = 20
)

// initTraceSample is the lowest clock and the highest allocation count seen over
// a number of runs. top names the first run's largest allocators.
type initTraceSample struct {
	runs                     int
	totalMS, nonDCMS         float64
	totalAllocs, nonDCAllocs int
	top                      []string
}

// sampleInitTrace calls run, which returns one process's inittrace output, at
// least minInitTraceRuns times, and goes on to maxInitTraceRuns only while the
// lowest clock is over budget.
func sampleInitTrace(run func() (string, error)) (initTraceSample, error) {
	best := initTraceSample{totalMS: math.Inf(1), nonDCMS: math.Inf(1)}
	for best.runs < minInitTraceRuns || (best.runs < maxInitTraceRuns && best.totalMS >= maxInitClockMS) {
		out, err := run()
		if err != nil {
			return best, fmt.Errorf("run %d: manvi version failed: %w\n%s", best.runs, err, out)
		}
		type entry struct {
			pkg    string
			allocs int
		}
		var entries []entry
		var totalMS, nonDCMS float64
		var totalAllocs, nonDCAllocs int
		for line := range strings.SplitSeq(out, "\n") {
			m := initTraceLineRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			ms, err := strconv.ParseFloat(m[2], 64)
			if err != nil {
				return best, fmt.Errorf("run %d: init clock in %q: %w", best.runs, line, err)
			}
			allocs, err := strconv.Atoi(m[4])
			if err != nil {
				return best, fmt.Errorf("run %d: init allocations in %q: %w", best.runs, line, err)
			}
			totalMS += ms
			totalAllocs += allocs
			if !strings.HasPrefix(m[1], "github.com/bharathvbcr/DevCouncil/") {
				nonDCMS += ms
				nonDCAllocs += allocs
			}
			entries = append(entries, entry{pkg: m[1], allocs: allocs})
		}
		if len(entries) == 0 {
			return best, fmt.Errorf("run %d: no GODEBUG=inittrace=1 lines observed in output:\n%s", best.runs, out)
		}
		if best.runs == 0 {
			sort.Slice(entries, func(i, j int) bool { return entries[i].allocs > entries[j].allocs })
			for _, e := range entries[:min(len(entries), 10)] {
				best.top = append(best.top, e.pkg+"="+strconv.Itoa(e.allocs))
			}
		}
		best.runs++
		best.totalMS = min(best.totalMS, totalMS)
		best.nonDCMS = min(best.nonDCMS, nonDCMS)
		best.totalAllocs = max(best.totalAllocs, totalAllocs)
		best.nonDCAllocs = max(best.nonDCAllocs, nonDCAllocs)
	}
	return best, nil
}

// TestSampleInitTraceOutlastsABusyMachine covers the CI failure where all three
// runs landed on a busy runner: later runs must be taken, and an init that is
// slow in every run must still come out over budget.
func TestSampleInitTraceOutlastsABusyMachine(t *testing.T) {
	line := func(ms float64, allocs int) string {
		return fmt.Sprintf("init main @1.0 ms, %.2f ms clock, 64 bytes, %d allocs\n", ms, allocs)
	}
	for _, tc := range []struct {
		name     string
		clocks   []float64 // the last one repeats
		wantRuns int
		wantMS   float64
	}{
		{"fast every time", []float64{1.2}, 3, 1.2},
		{"busy for five runs", []float64{4.46, 9, 5, 7, 6, 1.21}, 6, 1.21},
		{"slow every time", []float64{4.5}, 20, 4.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := sampleInitTrace(func() (string, error) {
				ms := tc.clocks[min(calls, len(tc.clocks)-1)]
				calls++
				return line(ms, 10*calls), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.runs != tc.wantRuns || got.totalMS != tc.wantMS || got.nonDCMS != tc.wantMS {
				t.Errorf("runs=%d total=%.2f non-DevCouncil=%.2f, want runs=%d clock=%.2f", got.runs, got.totalMS, got.nonDCMS, tc.wantRuns, tc.wantMS)
			}
			if got.totalAllocs != 10*tc.wantRuns {
				t.Errorf("allocations = %d, want the highest run's %d", got.totalAllocs, 10*tc.wantRuns)
			}
		})
	}
	if _, err := sampleInitTrace(func() (string, error) { return "manvi v1\n", nil }); err == nil {
		t.Error("output without inittrace lines was accepted")
	}
}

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

	got, err := sampleInitTrace(func() (string, error) {
		cmd := exec.CommandContext(t.Context(), binPath, "version")
		cmd.Env = append(os.Environ(),
			"GODEBUG=inittrace=1",
			"MANVI_HARNESS_INIT_ENABLED=false",
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	})
	if err != nil {
		t.Fatal(err)
	}
	minTotalMS, minNonDCMS := got.totalMS, got.nonDCMS
	totalAllocs, nonDCAllocs, dcAllocs := got.totalAllocs, got.nonDCAllocs, got.totalAllocs-got.nonDCAllocs
	topLines := got.top

	t.Logf("inittrace: runs=%d total_allocs=%d (non_devcouncil=%d, devcouncil=%d) min_total_ms=%.2f min_non_dc_ms=%.2f top=%v",
		got.runs, totalAllocs, nonDCAllocs, dcAllocs, minTotalMS, minNonDCMS, topLines)

	// Manvi + stdlib packages must stay well below 2,000 init allocs and 4 ms.
	const maxNonDCAllocs = 2000
	if nonDCAllocs >= maxNonDCAllocs {
		t.Errorf("non-DevCouncil init allocations = %d, want < %d (top: %v)", nonDCAllocs, maxNonDCAllocs, topLines)
	}
	if minNonDCMS >= maxInitClockMS {
		t.Errorf("min non-DevCouncil init clock = %.2f ms over %d runs, want < %.2f ms", minNonDCMS, got.runs, maxInitClockMS)
	}

	// Once the pinned DevCouncil module includes the lazy-init fixes, enforce
	// the full-binary < 4,000 allocs and < 4.0 ms total init budget.
	if dcAllocs < 500 {
		const maxTotalAllocs = 4000
		if totalAllocs >= maxTotalAllocs {
			t.Errorf("total init allocations = %d, want < %d (top: %v)", totalAllocs, maxTotalAllocs, topLines)
		}
		if minTotalMS >= maxInitClockMS {
			t.Errorf("min total init clock = %.2f ms over %d runs, want < %.2f ms", minTotalMS, got.runs, maxInitClockMS)
		}
	}
}
