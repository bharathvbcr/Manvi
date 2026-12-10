package session

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Two goroutines saving distinct session IDs on a shared Store must execute
// their disk I/O in parallel without blocking each other on Store.mu.
func TestConcurrentSavesDistinctSessionsOverlapInWriteStep(t *testing.T) {
	store := NewStore(t.TempDir())
	idA, idB := newID(t), newID(t)

	logA, logB := NewLog(), NewLog()
	conversation(t, logA, "prompt A", "tool A", "answer A")
	conversation(t, logB, "prompt B", "tool B", "answer B")

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	store.writeStep = func(step string) {
		if step == "written" {
			entered <- struct{}{}
			<-release
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tc := range []struct {
		id  string
		log *Log
	}{{idA, logA}, {idB, logB}} {
		wg.Add(1)
		go func(id string, log *Log) {
			defer wg.Done()
			if _, err := store.Save(id, log); err != nil {
				errs <- err
			}
		}(tc.id, tc.log)
	}

	// Both saves must reach writeStep("written") while the other is still held
	// inside it; if Store.mu serialized them, the second would never arrive.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-timer.C:
			close(release)
			wg.Wait()
			t.Fatal("distinct sessions did not overlap in writeStep; Store.Save is still serialized across session IDs")
		}
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Save failed: %v", err)
	}

	for _, id := range []string{idA, idB} {
		if _, _, err := NewStore(store.Dir()).Load(id); err != nil {
			t.Fatalf("Load(%s) after concurrent save: %v", id, err)
		}
	}
}

// Saving an already-cached session in a full 50-session directory must verify
// the previous generation via os.Stat/os.SameFile and unlink it directly,
// without re-reading the previous generation's bytes or scanning/opening the
// other 49 session files.
//
// The save is forced onto the checkpoint (compaction) path: a FormatVersion 2
// steady-state save would otherwise append to the journal and keep the
// generation. That path opens the previous checkpoint only to take the
// cross-process advisory lock, so only the unrelated files are made unreadable;
// the previous generation's bytes are proven unread by the cached identity
// check rather than by permissions.
func TestCachedSaveInFullDirectoryDoesNotReadUnrelatedOrPreviousFiles(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	store.setCompactionLimits(1, 0)

	var unrelatedPaths []string
	for i := 0; i < DefaultMaxSessions-1; i++ {
		id := newID(t)
		log := NewLog()
		conversation(t, log, "unrelated", "result", "done")
		report, err := store.Save(id, log)
		if err != nil {
			t.Fatalf("seed unrelated %d: %v", i, err)
		}
		unrelatedPaths = append(unrelatedPaths, report.Path)
	}

	targetID := newID(t)
	targetLog := NewLog()
	conversation(t, targetLog, "first", "result", "done")
	firstReport, err := store.Save(targetID, targetLog)
	if err != nil {
		t.Fatalf("seed target: %v", err)
	}

	// Any full directory scan during the steady-state save trips afterList.
	store.afterList = func() {
		t.Error("steady-state save of a cached session ran a full directory scan")
	}

	// On non-root Unix, removing read permissions on all 49 unrelated session
	// files proves that neither readCurrent nor writtenAt opens or reads them
	// (os.Stat and os.Remove depend only on directory permissions).
	chmodChecked := false
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		for _, p := range unrelatedPaths {
			if err := os.Chmod(p, 0o000); err != nil {
				t.Fatalf("chmod 0000 %s: %v", p, err)
			}
			path := p
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		}
		if f, err := os.Open(unrelatedPaths[0]); err == nil {
			_ = f.Close()
		} else {
			chmodChecked = true
		}
	}

	conversation(t, targetLog, "second", "result", "done")
	secondReport, err := store.Save(targetID, targetLog)
	if err != nil {
		t.Fatalf("cached steady-state Save failed (chmodChecked=%v): %v", chmodChecked, err)
	}
	if secondReport.Generation != 2 {
		t.Fatalf("Generation = %d, want 2", secondReport.Generation)
	}
	if _, err := os.Stat(firstReport.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("previous generation %s was not unlinked directly (stat err=%v)", firstReport.Path, err)
	}

	restored, loadReport, err := NewStore(dir).Load(targetID)
	if err != nil {
		t.Fatalf("Load after cached steady-state save: %v", err)
	}
	if loadReport.Generation != 2 || loadReport.Turns != 2 || restored.Len() != targetLog.Len() {
		t.Fatalf("unexpected restored state: report=%+v events=%d want=%d", loadReport, restored.Len(), targetLog.Len())
	}
}

// When the cached file identity no longer matches on disk (in-place edit,
// replacement inode, or newer generation published by another run), Save must
// fall back to readCurrent and return ConflictError.
func TestCachedSaveFallsBackToReadCurrentOnExternalModification(t *testing.T) {
	t.Run("modified_in_place", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(dir)
		id := newID(t)
		log := NewLog()
		conversation(t, log, "first", "result", "done")
		report, err := store.Save(id, log)
		if err != nil {
			t.Fatal(err)
		}

		// Alter the file on disk (different size and content).
		raw, err := os.ReadFile(report.Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(report.Path, append(raw, ' '), 0o600); err != nil {
			t.Fatal(err)
		}

		conversation(t, log, "second", "result", "done")
		_, err = store.Save(id, log)
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("Save after in-place modification returned %v, want *ConflictError", err)
		}
	})

	t.Run("newer_generation_already_linked", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(dir)
		id := newID(t)
		log := NewLog()
		conversation(t, log, "first", "result", "done")
		if _, err := store.Save(id, log); err != nil {
			t.Fatal(err)
		}

		// Simulate another process that linked generation 2 before unlinking generation 1.
		gen2 := filepath.Join(dir, name(id, 2))
		if err := os.WriteFile(gen2, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		conversation(t, log, "second", "result", "done")
		_, err := store.Save(id, log)
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("Save with generation 2 already linked returned %v, want *ConflictError", err)
		}
	})
}

// Steady-state saves do not scan the directory on every turn, but once the
// periodic sweep threshold is reached, stale temporary files are swept in a
// single pass.
func TestPeriodicSweepCleansStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	id := newID(t)
	log := NewLog()
	conversation(t, log, "seed", "result", "done")
	if _, err := store.Save(id, log); err != nil {
		t.Fatal(err)
	}

	staleTmp := filepath.Join(dir, ".session-abandoned.tmp")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-tempMaxAge - time.Hour)
	if err := os.Chtimes(staleTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < periodicSweepInterval; i++ {
		if _, err := store.Save(id, log); err != nil {
			t.Fatalf("Save %d: %v", i, err)
		}
	}

	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale temp file %s survived %d steady-state saves (stat err=%v)", staleTmp, periodicSweepInterval, err)
	}
}
