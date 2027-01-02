package session

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSQLiteReplacementConnectionRetainsPragmasAndCascade(t *testing.T) {
	dir := t.TempDir()
	store := newTestStore(t, dir)
	id := newID(t)

	log := NewLog()
	conversation(t, log, "hello", "ok", "world")
	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Save: %v", err)
	}

	db, err := store.openDB(false)
	if err != nil {
		t.Fatalf("openDB(false): %v", err)
	}

	// Force database/sql to close the idle connection and open a replacement.
	db.SetMaxIdleConns(0)
	db.SetMaxIdleConns(1)
	if closed := db.Stats().MaxIdleClosed; closed < 1 {
		t.Fatalf("expected pool to close idle connection, got MaxIdleClosed=%d", closed)
	}

	var busyTimeout, synchronous, foreignKeys int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if err := db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}

	if busyTimeout != 5000 {
		t.Errorf("replacement connection busy_timeout = %d, want 5000", busyTimeout)
	}
	if synchronous != 2 {
		t.Errorf("replacement connection synchronous = %d, want 2 (FULL)", synchronous)
	}
	if foreignKeys != 1 {
		t.Errorf("replacement connection foreign_keys = %d, want 1 (ON)", foreignKeys)
	}

	if _, err := db.Exec(`DELETE FROM sessions WHERE id = ?`, id); err != nil {
		t.Fatalf("DELETE FROM sessions: %v", err)
	}
	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ?`, id).Scan(&remaining); err != nil {
		t.Fatalf("counting events: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("DELETE FROM sessions left %d orphaned event rows; ON DELETE CASCADE did not fire on replacement connection", remaining)
	}
}

func TestSQLiteOpenDBCreateFailureCleansUpNewFile(t *testing.T) {
	t.Run("new_directory_cleanup", func(t *testing.T) {
		dir := t.TempDir()
		store := newTestStore(t, dir)
		dbFile := store.dbPath()
		injected := errors.New("simulated disk full during schema init")

		store.initSchema = func(db *sql.DB) error {
			// Confirm the database file was created before schema init failed.
			if _, err := os.Stat(dbFile); err != nil {
				t.Errorf("expected %s to exist during schema init: %v", dbFile, err)
			}
			// Simulate a 0-byte file left behind by ENOSPC.
			if err := os.Truncate(dbFile, 0); err != nil {
				t.Errorf("truncating %s: %v", dbFile, err)
			}
			return injected
		}

		db, err := store.openDB(true)
		if !errors.Is(err, injected) {
			if db != nil {
				_ = db.Close()
			}
			t.Fatalf("openDB(true) error = %v, want %v", err, injected)
		}

		for _, suffix := range []string{"", "-wal", "-shm"} {
			p := dbFile + suffix
			if _, statErr := os.Stat(p); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("expected %s to be removed after failed create, stat err = %v", p, statErr)
			}
		}

		store.initSchema = nil
		readDB, err := store.openDB(false)
		if err != nil {
			t.Fatalf("openDB(false) after failed create returned error %v, want nil", err)
		}
		if readDB != nil {
			t.Fatalf("openDB(false) after failed create returned non-nil *sql.DB")
		}
	})

	t.Run("preexisting_file_preserved", func(t *testing.T) {
		dir := t.TempDir()
		seed := newTestStore(t, dir)
		id := newID(t)
		log := NewLog()
		conversation(t, log, "keep me", "ok", "saved")
		if _, err := seed.Save(id, log); err != nil {
			t.Fatalf("seed Save: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("seed Close: %v", err)
		}

		store := newTestStore(t, dir)
		injected := errors.New("simulated schema failure on existing db")
		store.initSchema = func(*sql.DB) error {
			return injected
		}

		if _, err := store.openDB(true); !errors.Is(err, injected) {
			t.Fatalf("openDB(true) error = %v, want %v", err, injected)
		}

		if _, err := os.Stat(store.dbPath()); err != nil {
			t.Fatalf("pre-existing %s was removed on failed openDB(true): %v", store.dbPath(), err)
		}

		loaded, _, err := newTestStore(t, dir).Load(id)
		if err != nil {
			t.Fatalf("Load after failed openDB(true) on existing db: %v", err)
		}
		if len(loaded.Events()) == 0 {
			t.Fatalf("expected pre-existing session events to remain intact")
		}
	})
}

func TestSQLiteSaveCommitFailurePreservesPagedLog(t *testing.T) {
	dir := t.TempDir()
	store := newTestStore(t, dir)
	id := newID(t)

	log := NewLog()
	conversation(t, log, "turn 1 "+strings.Repeat("a", 2048), "ok", "reply 1 "+strings.Repeat("b", 2048))
	conversation(t, log, "turn 2 "+strings.Repeat("c", 2048), "ok", "reply 2 "+strings.Repeat("d", 2048))

	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	// Record all entries that were evicted to SQLite after the initial save.
	var initialPagedSeqs []int
	log.mu.RLock()
	for _, e := range log.entries {
		if e.paged {
			initialPagedSeqs = append(initialPagedSeqs, e.seq)
		}
	}
	log.mu.RUnlock()
	if len(initialPagedSeqs) == 0 {
		t.Fatalf("expected initial Save to page entries to SQLite")
	}

	// Install a deferred foreign-key violation triggered by UPDATE sessions so
	// Store.Save runs retention trimming (from > 0) and then fails at COMMIT.
	db, err := store.openDB(false)
	if err != nil {
		t.Fatalf("openDB(false): %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE test_commit_blocker (
			ref TEXT REFERENCES sessions(id) DEFERRABLE INITIALLY DEFERRED
		);
		CREATE TRIGGER test_fail_commit AFTER UPDATE ON sessions
		BEGIN
			INSERT INTO test_commit_blocker(ref) VALUES ('nonexistent-session-id');
		END;
	`); err != nil {
		t.Fatalf("installing commit-failure trigger: %v", err)
	}

	// Append a third turn and tighten maxBytes so retention trimming drops
	// earlier turns (from > 0) during this Save.
	conversation(t, log, "turn 3 "+strings.Repeat("e", 2048), "ok", "reply 3 "+strings.Repeat("f", 2048))
	store.maxBytes = 4096

	_, err = store.Save(id, log)
	if err == nil {
		t.Fatalf("expected Save to fail at COMMIT, got nil")
	}
	if !strings.Contains(err.Error(), "committing transaction") {
		t.Fatalf("expected COMMIT error, got: %v", err)
	}

	// Every entry that was paged before the failed Save must remain paged in RAM.
	log.mu.RLock()
	pagedBySeq := make(map[int]bool, len(log.entries))
	dataLenBySeq := make(map[int]int, len(log.entries))
	for _, e := range log.entries {
		pagedBySeq[e.seq] = e.paged
		dataLenBySeq[e.seq] = len(e.data)
	}
	log.mu.RUnlock()

	for _, seq := range initialPagedSeqs {
		if !pagedBySeq[seq] || dataLenBySeq[seq] != 0 {
			t.Errorf("entry seq=%d was mutated in RAM on failed COMMIT: paged=%v dataLen=%d (want paged=true dataLen=0)",
				seq, pagedBySeq[seq], dataLenBySeq[seq])
		}
	}

	// Rolled-back rows must still be readable via Events().
	if evs := log.Events(); len(evs) == 0 {
		t.Fatalf("expected Events() to remain readable after rolled-back COMMIT")
	}
}

func TestSQLiteOpenDBSpecialPathCharacters(t *testing.T) {
	dirName := "sessions with spaces #1 100%"
	if runtime.GOOS != "windows" {
		dirName += " what?"
	}
	dir := filepath.Join(t.TempDir(), dirName)
	store := newTestStore(t, dir)
	id := newID(t)

	log := NewLog()
	conversation(t, log, "special path", "ok", "worked")
	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Save in %q: %v", dir, err)
	}
	if _, err := os.Stat(store.dbPath()); err != nil {
		t.Fatalf("expected %q to exist on disk: %v", store.dbPath(), err)
	}

	reader := newTestStore(t, dir)
	db, err := reader.openDB(false)
	if err != nil {
		t.Fatalf("openDB(false) in %q: %v", dir, err)
	}
	if db == nil {
		t.Fatalf("openDB(false) in %q returned nil *sql.DB", dir)
	}

	summaries, err := reader.List()
	if err != nil {
		t.Fatalf("List in %q: %v", dir, err)
	}
	if len(summaries) != 1 || summaries[0].ID != id {
		t.Fatalf("List in %q = %+v, want session %s", dir, summaries, id)
	}

	loaded, _, err := reader.Load(id)
	if err != nil {
		t.Fatalf("Load in %q: %v", dir, err)
	}
	if len(loaded.Events()) == 0 {
		t.Fatalf("Load in %q returned 0 events", dir)
	}
}
