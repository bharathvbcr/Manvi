package devcouncil

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
)

// TestGrepPartitionedSubsearchesRunConcurrentlyUpToBound verifies that when a
// withheld file forces partitioned subsearches, targets execute concurrently up
// to grepSubsearchWorkers without exceeding that bound. If execution reverts to
// sequential order, peak in-flight stays at 1 and the barrier times out.
func TestGrepPartitionedSubsearchesRunConcurrentlyUpToBound(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=secret\n")

	numTargets := grepSubsearchWorkers * 2
	for i := range numTargets {
		writeRepoFile(t, f.root, fmt.Sprintf("dir%02d/a.txt", i), fmt.Sprintf("needle in %02d\n", i))
	}

	var (
		mu          sync.Mutex
		inFlight    int
		peak        int
		barrierOnce sync.Once
		barrier     = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > peak {
			peak = inFlight
		}
		if inFlight >= grepSubsearchWorkers {
			barrierOnce.Do(func() { close(barrier) })
		}
		mu.Unlock()

		select {
		case <-barrier:
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}

		mu.Lock()
		inFlight--
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	standin := installStandin(t, "dcgrep-pool", standinSpec{
		Mode:                "dcgrep-concurrency",
		RealGrep:            testsupport.DCGrep(t),
		CoordinatorURL:      srv.URL,
		DisableExcludePaths: true,
	})
	f.reg.deps.Grep = dcgrep.New(standin, f.root)

	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern":         "needle",
		"include_ignored": true,
	})

	mu.Lock()
	gotPeak, gotInFlight := peak, inFlight
	mu.Unlock()

	if gotPeak != grepSubsearchWorkers {
		t.Fatalf("peak concurrent subsearches = %d, want %d", gotPeak, grepSubsearchWorkers)
	}
	if gotInFlight != 0 {
		t.Fatalf("in-flight subsearches after return = %d, want 0", gotInFlight)
	}

	gotPaths := grepPaths(t, payload)
	if len(gotPaths) != numTargets {
		t.Fatalf("matched paths = %d, want %d (%v)", len(gotPaths), numTargets, gotPaths)
	}
	for i := range numTargets {
		want := fmt.Sprintf("dir%02d/a.txt", i)
		if gotPaths[i] != want {
			t.Fatalf("matches[%d].path = %q, want %q (all: %v)", i, gotPaths[i], want, gotPaths)
		}
	}
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules[".env"] != "path.secret_read" {
		t.Fatalf("withheld rules = %v, want .env under path.secret_read", rules)
	}
}

// TestGrepPartitionedSubsearchCancelsSiblingsOnError verifies that when one
// partitioned subsearch fails, in-flight siblings are canceled promptly,
// queued targets are not started, and all worker goroutines exit before return.
func TestGrepPartitionedSubsearchCancelsSiblingsOnError(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=secret\n")

	numTargets := grepSubsearchWorkers * 3
	for i := range numTargets {
		writeRepoFile(t, f.root, fmt.Sprintf("dir%02d/a.txt", i), fmt.Sprintf("needle in %02d\n", i))
	}
	failTarget := "dir02"

	var (
		mu      sync.Mutex
		started int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		started++
		mu.Unlock()

		if r.URL.Query().Get("target") == failTarget {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(15 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	standin := installStandin(t, "dcgrep-cancel", standinSpec{
		Mode:                "dcgrep-concurrency",
		RealGrep:            testsupport.DCGrep(t),
		CoordinatorURL:      srv.URL,
		FailTarget:          failTarget,
		DisableExcludePaths: true,
	})
	f.reg.deps.Grep = dcgrep.New(standin, f.root)

	start := time.Now()
	res := f.call("devcouncil_grep", map[string]any{
		"pattern":         "needle",
		"include_ignored": true,
	})
	elapsed := time.Since(start)

	if !res.IsError {
		t.Fatalf("expected error when target %s fails, got success: %s", failTarget, res.Text)
	}
	if elapsed >= 10*time.Second {
		t.Fatalf("cancellation took %v; in-flight siblings were not canceled promptly", elapsed)
	}

	mu.Lock()
	gotStarted := started
	mu.Unlock()
	if gotStarted >= numTargets {
		t.Fatalf("started %d of %d targets despite early failure; queued targets were not canceled", gotStarted, numTargets)
	}
}

// TestGrepPartitionedSubsearchDeterministicFolding verifies that concurrent
// partitioned execution preserves exact match ordering, truncation, limit,
// complete files_searched counts across all targets, skipped counts, and
// withheld reporting.
func TestGrepPartitionedSubsearchDeterministicFolding(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=secret\n")

	const numDirs = 20
	for i := range numDirs {
		writeRepoFile(t, f.root, fmt.Sprintf("d%02d/f.txt", i), "match one\nmatch two\n")
	}
	binPath := filepath.Join(f.root, "d05", "blob.bin")
	if err := os.WriteFile(binPath, append([]byte("match\n"), 0x00, 0x01, 0x02), 0o600); err != nil {
		t.Fatal(err)
	}

	standin := installStandin(t, "dcgrep-fold", standinSpec{
		Mode:                "dcgrep-concurrency",
		RealGrep:            testsupport.DCGrep(t),
		DisableExcludePaths: true,
	})
	f.reg.deps.Grep = dcgrep.New(standin, f.root)

	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern":         "match",
		"include_ignored": true,
		"max_results":     7,
	})

	if payload["count"] != float64(7) {
		t.Fatalf("count = %v, want 7", payload["count"])
	}
	if payload["truncated"] != true || payload["limit"] != float64(7) {
		t.Fatalf("expected truncated=true limit=7, got %v", payload)
	}
	if applied, _ := payload["ignore_rules_applied"].(bool); applied {
		t.Fatalf("ignore_rules_applied = true, want false")
	}

	rawMatches, ok := payload["matches"].([]any)
	if !ok || len(rawMatches) != 7 {
		t.Fatalf("matches = %v, want 7 entries", payload["matches"])
	}
	wantPairs := []struct {
		path string
		line float64
	}{
		{"d00/f.txt", 1},
		{"d00/f.txt", 2},
		{"d01/f.txt", 1},
		{"d01/f.txt", 2},
		{"d02/f.txt", 1},
		{"d02/f.txt", 2},
		{"d03/f.txt", 1},
	}
	for i, want := range wantPairs {
		m := jsonObj(t, rawMatches[i], fmt.Sprintf("matches[%d]", i))
		if m["path"] != want.path || m["line_number"] != want.line {
			t.Fatalf("matches[%d] = (%v, %v), want (%s, %v)", i, m["path"], m["line_number"], want.path, want.line)
		}
	}

	// All 20 text files plus the fixture's seed.txt must be counted even though
	// matches hit limit=7 early, so the walked-file check sees complete totals.
	if searched, _ := payload["files_searched"].(float64); searched != float64(numDirs+1) {
		t.Fatalf("files_searched = %v, want %d", searched, numDirs+1)
	}
	skipped := jsonObj(t, payload["skipped"], "skipped")
	if skipped["binary"] != float64(1) {
		t.Fatalf("skipped.binary = %v, want 1", skipped["binary"])
	}
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules[".env"] != "path.secret_read" {
		t.Fatalf("withheld rules = %v, want .env under path.secret_read", rules)
	}
}

// TestGrepExcludePathsSpawnsSingleSearchWhenFileWithheld verifies that when
// dcgrep advertises exclude_paths support and a file like .env is withheld,
// devcouncil_grep runs a single post-listing search with exclude_paths rather
// than partitioning the tree into per-directory subsearches.
func TestGrepExcludePathsSpawnsSingleSearchWhenFileWithheld(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=needle\n")

	const numDirs = 12
	for i := range numDirs {
		writeRepoFile(t, f.root, fmt.Sprintf("dir%02d/a.txt", i), fmt.Sprintf("needle in %02d\n", i))
	}

	var (
		mu       sync.Mutex
		spawns   int
		excludes []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		spawns++
		excludes = append(excludes, r.URL.Query().Get("exclude"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	standin := installStandin(t, "dcgrep-exclude", standinSpec{
		Mode:           "dcgrep-concurrency",
		RealGrep:       testsupport.DCGrep(t),
		CoordinatorURL: srv.URL,
	})
	f.reg.deps.Grep = dcgrep.New(standin, f.root)

	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern":         "needle",
		"include_ignored": true,
	})

	mu.Lock()
	gotSpawns := spawns
	gotExcludes := append([]string(nil), excludes...)
	mu.Unlock()

	if gotSpawns != 1 {
		t.Fatalf("post-listing search spawns = %d, want 1 (excludes=%v)", gotSpawns, gotExcludes)
	}
	if len(gotExcludes) != 1 || gotExcludes[0] != ".env" {
		t.Fatalf("exclude_paths passed to search = %v, want [\".env\"]", gotExcludes)
	}

	gotPaths := grepPaths(t, payload)
	if len(gotPaths) != numDirs {
		t.Fatalf("matched paths = %d, want %d (%v)", len(gotPaths), numDirs, gotPaths)
	}
	for i := range numDirs {
		want := fmt.Sprintf("dir%02d/a.txt", i)
		if gotPaths[i] != want {
			t.Fatalf("matches[%d].path = %q, want %q (all: %v)", i, gotPaths[i], want, gotPaths)
		}
	}
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules[".env"] != "path.secret_read" {
		t.Fatalf("withheld rules = %v, want .env under path.secret_read", rules)
	}
}
