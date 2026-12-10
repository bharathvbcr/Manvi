package session

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestJournalReplayMatchesFullHistory(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	id := newID(t)

	log := NewLog()
	conversation(t, log, "turn-0", "tool-0", "answer-0")
	first, err := store.Save(id, log)
	if err != nil {
		t.Fatalf("initial Save: %v", err)
	}
	if first.Generation != 1 {
		t.Fatalf("initial Generation = %d, want 1", first.Generation)
	}

	// Append 10 more turns; each should append to the paired WAL without
	// bumping the checkpoint generation.
	for i := 1; i <= 10; i++ {
		conversation(t, log, fmt.Sprintf("turn-%d", i), fmt.Sprintf("tool-%d", i), fmt.Sprintf("answer-%d", i))
		rep, err := store.Save(id, log)
		if err != nil {
			t.Fatalf("turn %d Save: %v", i, err)
		}
		if rep.Generation != 1 {
			t.Fatalf("turn %d bumped generation to %d, want steady-state WAL append on gen 1", i, rep.Generation)
		}
		if rep.Events != log.Len() {
			t.Fatalf("turn %d SaveReport.Events = %d, want %d", i, rep.Events, log.Len())
		}
	}

	walPath := filepath.Join(dir, walName(id, 1))
	walInfo, err := os.Stat(walPath)
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty WAL at %s, err=%v", walPath, err)
	}

	restored, report, err := NewStore(dir).Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if report.Generation != 1 {
		t.Errorf("LoadReport.Generation = %d, want 1", report.Generation)
	}
	if report.Events != log.Len() {
		t.Errorf("LoadReport.Events = %d, want %d", report.Events, log.Len())
	}
	if report.Turns != 11 {
		t.Errorf("LoadReport.Turns = %d, want 11", report.Turns)
	}
	if !reflect.DeepEqual(restored.Events(), log.Events()) {
		t.Fatalf("replayed events differ from original log")
	}
	if derived(t, restored) != derived(t, log) {
		t.Fatalf("replayed DeriveMessages differs from original log")
	}
}

func TestPartialFrameCrashRecovery(t *testing.T) {
	cases := []struct {
		name      string
		extraData func(frame []byte) []byte
	}{
		{
			name:      "truncated_header",
			extraData: func(frame []byte) []byte { return frame[:walHeaderSize/2] },
		},
		{
			name:      "truncated_payload",
			extraData: func(frame []byte) []byte { return frame[:walHeaderSize+10] },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewStore(dir)
			id := newID(t)

			log := NewLog()
			conversation(t, log, "first", "r1", "a1")
			if _, err := store.Save(id, log); err != nil {
				t.Fatal(err)
			}
			conversation(t, log, "second", "r2", "a2")
			if _, err := store.Save(id, log); err != nil {
				t.Fatal(err)
			}

			// Build a valid 3rd-turn frame, then append only a partial slice of
			// it to simulate a process killed mid-write.
			extraLog := NewLog()
			conversation(t, extraLog, "third", "r3", "a3")
			ev, enc, err := extraLog.persistableEncoded()
			if err != nil {
				t.Fatal(err)
			}
			baseSeq := log.Events()[log.Len()-1].Seq
			for i := range ev {
				ev[i].Seq = baseSeq + i + 1
				raw, _ := json.Marshal(ev[i])
				enc[i] = raw
			}
			frame, _, err := encodeWALFrame(ev, enc, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}

			walPath := filepath.Join(dir, walName(id, 1))
			f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(tc.extraData(frame)); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			_ = f.Close()

			// Load must recover the 2 committed turns cleanly.
			loader := NewStore(dir)
			loaded, report, err := loader.Load(id)
			if err != nil {
				t.Fatalf("Load after partial frame: %v", err)
			}
			if report.Turns != 2 || loaded.Len() != log.Len() {
				t.Fatalf("Load returned %d turns / %d events, want 2 / %d", report.Turns, loaded.Len(), log.Len())
			}

			// Saving on top of a recovered torn WAL compacts cleanly to gen 2.
			conversation(t, loaded, "recovered", "r4", "a4")
			saveRep, err := loader.Save(id, loaded)
			if err != nil {
				t.Fatalf("Save after partial-frame recovery: %v", err)
			}
			if saveRep.Generation != 2 {
				t.Fatalf("Save after torn WAL compacted to gen %d, want 2", saveRep.Generation)
			}
			if _, err := os.Stat(walPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("superseded torn WAL %s still exists: %v", walPath, err)
			}

			finalLog, finalRep, err := NewStore(dir).Load(id)
			if err != nil {
				t.Fatalf("final Load: %v", err)
			}
			if finalRep.Turns != 3 || derived(t, finalLog) != derived(t, loaded) {
				t.Fatalf("final Load returned %d turns, want 3", finalRep.Turns)
			}
		})
	}
}

func TestJournalCorruptionReturnsCorruptError(t *testing.T) {
	setup := func(t *testing.T) (string, string, string) {
		t.Helper()
		dir := t.TempDir()
		store := NewStore(dir)
		id := newID(t)
		log := NewLog()
		conversation(t, log, "first", "r1", "a1")
		if _, err := store.Save(id, log); err != nil {
			t.Fatal(err)
		}
		conversation(t, log, "second", "hello world payload", "a2")
		if _, err := store.Save(id, log); err != nil {
			t.Fatal(err)
		}
		return dir, id, filepath.Join(dir, walName(id, 1))
	}

	t.Run("checksum_mismatch", func(t *testing.T) {
		dir, id, walPath := setup(t)
		raw, err := os.ReadFile(walPath)
		if err != nil {
			t.Fatal(err)
		}
		altered := strings.Replace(string(raw), "hello world payload", "hello world payloae", 1)
		if altered == string(raw) {
			t.Fatal("test setup: payload not found in WAL")
		}
		if err := os.WriteFile(walPath, []byte(altered), 0o600); err != nil {
			t.Fatal(err)
		}
		log, _, err := NewStore(dir).Load(id)
		var corrupt *CorruptError
		if !errors.As(err, &corrupt) || log != nil {
			t.Fatalf("Load returned log=%v err=%v, want nil and *CorruptError", log, err)
		}
	})

	t.Run("bad_magic", func(t *testing.T) {
		dir, id, walPath := setup(t)
		raw, err := os.ReadFile(walPath)
		if err != nil {
			t.Fatal(err)
		}
		raw[0] = 'X'
		if err := os.WriteFile(walPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		log, _, err := NewStore(dir).Load(id)
		var corrupt *CorruptError
		if !errors.As(err, &corrupt) || log != nil {
			t.Fatalf("Load returned log=%v err=%v, want nil and *CorruptError", log, err)
		}
	})

	t.Run("out_of_order_sequence", func(t *testing.T) {
		dir, id, walPath := setup(t)
		raw, err := os.ReadFile(walPath)
		if err != nil {
			t.Fatal(err)
		}
		// Overwrite firstSeq in header with 1 (already in checkpoint).
		binary.BigEndian.PutUint64(raw[8:16], 1)
		if err := os.WriteFile(walPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		log, _, err := NewStore(dir).Load(id)
		var corrupt *CorruptError
		if !errors.As(err, &corrupt) || log != nil {
			t.Fatalf("Load returned log=%v err=%v, want nil and *CorruptError", log, err)
		}
	})
}

func TestCrossProcessWALConflictDetection(t *testing.T) {
	dir := t.TempDir()
	id := newID(t)

	seed := NewLog()
	conversation(t, seed, "seed", "r", "a")
	if _, err := NewStore(dir).Save(id, seed); err != nil {
		t.Fatal(err)
	}

	// Simulate two concurrent processes loading the same v2 session.
	procA, procB := NewStore(dir), NewStore(dir)
	logA, _, err := procA.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	logB, _, err := procB.Load(id)
	if err != nil {
		t.Fatal(err)
	}

	conversation(t, logA, "from-A", "rA", "aA")
	conversation(t, logB, "from-B", "rB", "aB")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = procA.Save(id, logA)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = procB.Save(id, logB)
	}()
	wg.Wait()

	wins, conflicts := 0, 0
	for _, err := range errs {
		if err == nil {
			wins++
			continue
		}
		var conflict *ConflictError
		if errors.As(err, &conflict) {
			conflicts++
			continue
		}
		t.Fatalf("unexpected error from concurrent writer: %v", err)
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 winner and 1 ConflictError, got wins=%d conflicts=%d (errs=%v)", wins, conflicts, errs)
	}

	// The surviving session must load cleanly with only the winner's turn.
	restored, rep, err := NewStore(dir).Load(id)
	if err != nil {
		t.Fatalf("Load after conflict: %v", err)
	}
	if rep.Turns != 2 {
		t.Fatalf("Load returned %d turns, want 2 (no interleaved frames)", rep.Turns)
	}
	got := derived(t, restored)
	hasA := strings.Contains(got, "from-A")
	hasB := strings.Contains(got, "from-B")
	if hasA == hasB {
		t.Fatalf("expected exactly one writer's turn to survive: hasA=%v hasB=%v", hasA, hasB)
	}
}

func TestFormatVersion1BackwardCompatibilityAndMigration(t *testing.T) {
	dir := t.TempDir()
	id := newID(t)

	log := NewLog()
	conversation(t, log, "v1-turn", "v1-tool", "v1-answer")
	events, perEvent, err := log.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}
	encoded := joinArray(perEvent)
	created := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	v1Body, err := json.Marshal(header{
		Version:   1,
		ID:        id,
		CreatedAt: created,
		UpdatedAt: created.Add(time.Second),
		Turns:     countTurns(events),
		Checksum:  digest(encoded),
		Events:    encoded,
	})
	if err != nil {
		t.Fatal(err)
	}
	v1Body = append(v1Body, '\n')
	v1Path := filepath.Join(dir, name(id, 1))
	if err := os.WriteFile(v1Path, v1Body, 0o600); err != nil {
		t.Fatal(err)
	}

	store := NewStore(dir)
	loaded, loadRep, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load v1 session: %v", err)
	}
	if loadRep.Generation != 1 || loadRep.Turns != 1 || loadRep.Events != len(events) {
		t.Fatalf("v1 LoadReport = %+v, want gen 1, 1 turn, %d events", loadRep, len(events))
	}
	if derived(t, loaded) != derived(t, log) {
		t.Fatalf("v1 loaded history differs from original")
	}

	// Next Save migrates to FormatVersion = 2 at generation 2.
	conversation(t, loaded, "v2-turn", "v2-tool", "v2-answer")
	saveRep, err := store.Save(id, loaded)
	if err != nil {
		t.Fatalf("Save migrating v1->v2: %v", err)
	}
	if saveRep.Generation != 2 {
		t.Fatalf("migrated Generation = %d, want 2", saveRep.Generation)
	}
	if _, err := os.Stat(v1Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("superseded v1 file %s still exists: %v", v1Path, err)
	}
	rawV2, err := os.ReadFile(saveRep.Path)
	if err != nil {
		t.Fatal(err)
	}
	var doc header
	if err := json.Unmarshal(rawV2, &doc); err != nil || doc.Version != FormatVersion {
		t.Fatalf("migrated file version = %d (err=%v), want %d", doc.Version, err, FormatVersion)
	}
	if !doc.CreatedAt.Equal(created) {
		t.Errorf("migrated CreatedAt = %v, want preserved %v", doc.CreatedAt, created)
	}

	// Subsequent save appends to gen 2's WAL.
	conversation(t, loaded, "v2-wal-turn", "r", "a")
	walRep, err := store.Save(id, loaded)
	if err != nil {
		t.Fatalf("WAL append after migration: %v", err)
	}
	if walRep.Generation != 2 {
		t.Fatalf("expected WAL append on gen 2, got gen %d", walRep.Generation)
	}
	finalLog, finalRep, err := NewStore(dir).Load(id)
	if err != nil {
		t.Fatalf("Load after v2 WAL append: %v", err)
	}
	if finalRep.Turns != 3 || derived(t, finalLog) != derived(t, loaded) {
		t.Fatalf("final Load = %+v, want 3 turns", finalRep)
	}
}

func TestPeriodicCheckpointCompactionAndPruning(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	store.setCompactionLimits(0, 3) // compact after 3 WAL frames
	id := newID(t)

	log := NewLog()
	conversation(t, log, "t0", "r0", "a0")
	if rep, err := store.Save(id, log); err != nil || rep.Generation != 1 {
		t.Fatalf("t0: rep=%+v err=%v", rep, err)
	}
	for i := 1; i <= 3; i++ {
		conversation(t, log, fmt.Sprintf("t%d", i), "r", "a")
		rep, err := store.Save(id, log)
		if err != nil || rep.Generation != 1 {
			t.Fatalf("t%d: rep=%+v err=%v, want gen 1 WAL append", i, rep, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, walName(id, 1))); err != nil {
		t.Fatalf("expected gen 1 WAL before compaction: %v", err)
	}

	// 4th WAL frame exceeds frame limit (3) -> compacts to generation 2 and
	// deletes gen 1 checkpoint + gen 1 WAL.
	conversation(t, log, "t4", "r4", "a4")
	rep, err := store.Save(id, log)
	if err != nil {
		t.Fatalf("t4 Save: %v", err)
	}
	if rep.Generation != 2 {
		t.Fatalf("t4 Generation = %d, want 2 (compacted)", rep.Generation)
	}
	for _, old := range []string{name(id, 1), walName(id, 1)} {
		if _, err := os.Stat(filepath.Join(dir, old)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("superseded %s was not removed after compaction (err=%v)", old, err)
		}
	}

	restored, loadRep, err := NewStore(dir).Load(id)
	if err != nil {
		t.Fatalf("Load after compaction: %v", err)
	}
	if loadRep.Generation != 2 || loadRep.Turns != 5 || derived(t, restored) != derived(t, log) {
		t.Fatalf("Load after compaction = %+v, want gen 2, 5 turns", loadRep)
	}
}

func TestConcurrentSavesToDistinctSessionsDoNotBlockEachOther(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	idA, idB := newID(t), newID(t)

	logA, logB := NewLog(), NewLog()
	conversation(t, logA, "a1", "r", "done")
	conversation(t, logB, "b1", "r", "done")

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var blocked atomic.Bool
	store.writeStep = func(step string) {
		if step == "created" && blocked.CompareAndSwap(false, true) {
			close(enteredA)
			<-releaseA
		}
	}

	doneA := make(chan error, 1)
	go func() {
		_, err := store.Save(idA, logA)
		doneA <- err
	}()

	// Wait until session A is actively inside Save holding its per-session lock.
	<-enteredA

	// Saving session B on the SAME Store must complete while A is blocked.
	doneB := make(chan error, 1)
	go func() {
		_, err := store.Save(idB, logB)
		doneB <- err
	}()

	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("session B Save failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(releaseA)
		t.Fatal("session B Save blocked on session A's lock")
	}

	close(releaseA)
	if err := <-doneA; err != nil {
		t.Fatalf("session A Save failed: %v", err)
	}
}

func TestLinearDiskWriteGrowthOver100Turns(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	id := newID(t)

	log := NewLog()
	conversation(t, log, "turn-0", strings.Repeat("x", 200), "done")
	firstRep, err := store.Save(id, log)
	if err != nil {
		t.Fatal(err)
	}
	firstInfo, err := os.Stat(firstRep.Path)
	if err != nil {
		t.Fatal(err)
	}
	totalWritten := firstInfo.Size()
	prevWalSize := int64(0)
	walPath := filepath.Join(dir, walName(id, 1))

	for i := 1; i < 100; i++ {
		conversation(t, log, fmt.Sprintf("turn-%d", i), strings.Repeat("x", 200), "done")
		rep, err := store.Save(id, log)
		if err != nil {
			t.Fatalf("turn %d Save: %v", i, err)
		}
		if rep.Generation != 1 {
			t.Fatalf("turn %d compacted unexpectedly to gen %d", i, rep.Generation)
		}
		info, err := os.Stat(walPath)
		if err != nil {
			t.Fatalf("turn %d stat WAL: %v", i, err)
		}
		delta := info.Size() - prevWalSize
		if delta <= 0 {
			t.Fatalf("turn %d did not append to WAL", i)
		}
		totalWritten += delta
		prevWalSize = info.Size()
	}

	// Quadratic full-file rewrites over 100 turns of ~1.5 KiB each would write
	// ~100*101/2 * 1.5 KiB ≈ 7.5 MiB. Linear WAL writes must stay close to 1x
	// the final session size (< 500 KiB).
	if totalWritten > 500<<10 {
		t.Fatalf("total bytes written over 100 turns = %d, exceeds linear bound (500 KiB)", totalWritten)
	}

	restored, rep, err := NewStore(dir).Load(id)
	if err != nil {
		t.Fatalf("Load after 100 turns: %v", err)
	}
	if rep.Turns != 100 || restored.Len() != log.Len() {
		t.Fatalf("Load returned %d turns / %d events, want 100 / %d", rep.Turns, restored.Len(), log.Len())
	}
}

func TestListLatestResolveRespectWALTimestampsAndIgnoreOrphanedWAL(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	store.setLimits(0, 2)

	idA, idB := "aaaa000000000001", "bbbb000000000002"
	logA, logB := NewLog(), NewLog()
	conversation(t, logA, "a1", "r", "done")
	if _, err := store.Save(idA, logA); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	conversation(t, logB, "b1", "r", "done")
	if _, err := store.Save(idB, logB); err != nil {
		t.Fatal(err)
	}

	// Initially B is latest.
	if latest, err := store.Latest(); err != nil || latest != idB {
		t.Fatalf("Latest = %q (err %v), want %q", latest, err, idB)
	}

	// Append a WAL-only turn to A; now A must be latest.
	time.Sleep(2 * time.Millisecond)
	conversation(t, logA, "a2", "r", "done")
	repA, err := store.Save(idA, logA)
	if err != nil || repA.Generation != 1 {
		t.Fatalf("Save A WAL: rep=%+v err=%v", repA, err)
	}
	if latest, err := store.Latest(); err != nil || latest != idA {
		t.Fatalf("Latest after WAL append to A = %q (err %v), want %q", latest, err, idA)
	}

	// Drop orphaned .wal files (one for a non-existent session, one for a
	// non-existent generation of A). List, Latest, and Resolve must ignore them.
	orphanID := "cccc000000000003"
	if err := os.WriteFile(filepath.Join(dir, walName(orphanID, 1)), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, walName(idA, 99)), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 || sessions[0].ID != idA || sessions[1].ID != idB {
		t.Fatalf("List = %+v, want [%s, %s]", sessions, idA, idB)
	}
	if _, err := store.Resolve("cccc"); err == nil {
		t.Fatal("Resolve matched an orphaned .wal file")
	}

	// Add a WAL frame to B, then save a third session C to trigger eviction of
	// the oldest session (A) along with A's paired .wal file.
	time.Sleep(2 * time.Millisecond)
	conversation(t, logB, "b2", "r", "done")
	if _, err := store.Save(idB, logB); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	idC := "dddd000000000004"
	logC := NewLog()
	conversation(t, logC, "c1", "r", "done")
	if _, err := store.Save(idC, logC); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, name(idA, 1))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("evicted session A checkpoint still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, walName(idA, 1))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("evicted session A WAL still exists: %v", err)
	}
}
