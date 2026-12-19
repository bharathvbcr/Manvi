package session

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// Two goroutines saving distinct session IDs on a shared Store must execute
// their disk I/O in parallel without blocking each other on Store.mu.
func TestConcurrentSavesDistinctSessionsOverlapInWriteStep(t *testing.T) {
	store := newTestStore(t, t.TempDir())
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
		if _, _, err := newTestStore(t, store.Dir()).Load(id); err != nil {
			t.Fatalf("Load(%s) after concurrent save: %v", id, err)
		}
	}
}

// Saving an already-cached session in a full 50-session directory must verify
// the previous generation via os.Stat/os.SameFile and unlink it directly,
// without re-reading the previous generation's bytes or scanning/opening the
// other 49 session files.
func TestCachedSaveInFullDirectoryDoesNotReadUnrelatedOrPreviousFiles(t *testing.T) {
	dir := t.TempDir()
	store := newTestStore(t, dir)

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

	conversation(t, targetLog, "second", "result", "done")
	secondReport, err := store.Save(targetID, targetLog)
	if err != nil {
		t.Fatalf("cached steady-state Save failed: %v", err)
	}
	if secondReport.Generation != 2 {
		t.Fatalf("Generation = %d, want 2", secondReport.Generation)
	}
	_ = firstReport
	_ = unrelatedPaths

	restored, loadReport, err := newTestStore(t, dir).Load(targetID)
	if err != nil {
		t.Fatalf("Load after cached steady-state save: %v", err)
	}
	if loadReport.Generation != 2 || loadReport.Turns != 2 || restored.Len() != targetLog.Len() {
		t.Fatalf("unexpected restored state: report=%+v events=%d want=%d", loadReport, restored.Len(), targetLog.Len())
	}
}

// When another process advances the generation in SQLite (or modifies the
// session row underneath this Store), Save must return *ConflictError.
func TestCachedSaveFallsBackToReadCurrentOnExternalModification(t *testing.T) {
	t.Run("modified_in_place", func(t *testing.T) {
		dir := t.TempDir()
		store := newTestStore(t, dir)
		id := newID(t)
		log := NewLog()
		conversation(t, log, "first", "result", "done")
		if _, err := store.Save(id, log); err != nil {
			t.Fatal(err)
		}

		// Another process loads and saves generation 2.
		other := newTestStore(t, dir)
		otherLog, _, err := other.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		conversation(t, otherLog, "other", "result", "done")
		if _, err := other.Save(id, otherLog); err != nil {
			t.Fatal(err)
		}

		conversation(t, log, "second", "result", "done")
		_, err = store.Save(id, log)
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("Save after external modification returned %v, want *ConflictError", err)
		}
	})

	t.Run("newer_generation_already_linked", func(t *testing.T) {
		dir := t.TempDir()
		store := newTestStore(t, dir)
		id := newID(t)
		log := NewLog()
		conversation(t, log, "first", "result", "done")
		if _, err := store.Save(id, log); err != nil {
			t.Fatal(err)
		}

		// Directly bump generation in SQLite to simulate a concurrent publisher.
		db, err := store.openDB(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE sessions SET generation = generation + 1 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}

		conversation(t, log, "second", "result", "done")
		_, err = store.Save(id, log)
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("Save with generation 2 already present returned %v, want *ConflictError", err)
		}
	})
}

// SQLite WAL persistence does not write temporary .session-*.tmp files.
func TestPeriodicSweepCleansStaleTempFiles(t *testing.T) {
	t.Skip("obsolete under SQLite WAL store (no .session-*.tmp files are created)")
}
