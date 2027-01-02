package session

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// Save and Load share one bound: a final turn past what Load will read is
// refused, the previous generation is untouched and still loads.
func TestSaveRefusesAFileLoadWouldRefuse(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates ~65 MiB of payload")
	}
	dir := t.TempDir()
	store := newTestStore(t, dir)
	id := newID(t)
	log := NewLog()
	conversation(t, log, "kept", "tool", "done")
	first, err := store.Save(id, log)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(first.Path)
	if err != nil {
		t.Fatal(err)
	}

	mustAppend(t, log, TurnStart, nil)
	mustAppend(t, log, UserMessage, MessageData{Message: user(strings.Repeat("x", maxLoadBytes+1024))})
	_, err = store.Save(id, log)
	var tooLarge *TooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("Save of a file over the load bound returned %v, want *TooLargeError", err)
	}
	if tooLarge.Limit != maxLoadBytes || tooLarge.Size <= maxLoadBytes {
		t.Errorf("error carries size %d limit %d", tooLarge.Size, tooLarge.Limit)
	}

	after, err := os.ReadFile(first.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the previous generation changed (err %v)", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != sqliteDBName && name != sqliteDBName+"-wal" && name != sqliteDBName+"-shm" {
			t.Errorf("unexpected file %q left in directory after a refused save", name)
		}
	}
	loaded, report, err := newTestStore(t, dir).Load(id)
	if err != nil || report.Generation != 1 || loaded.Len() != first.Events {
		t.Fatalf("the earlier session no longer loads: gen %d, err %v", report.Generation, err)
	}
}

// A file exactly at the bound is saved and loads; the attempts that land over
// it are refused, so the search below also exercises the one-byte-over side.
func TestSaveAcceptsAFileExactlyAtTheLoadBound(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates ~65 MiB of payload")
	}
	// The header's timestamps vary in width, so the padding is tuned by what
	// each attempt actually wrote rather than predicted.
	pad := maxLoadBytes - 2048
	for attempt := 0; attempt < 12; attempt++ {
		dir := t.TempDir()
		store := newTestStore(t, dir)
		id := newID(t)
		log := NewLog()
		mustAppend(t, log, TurnStart, nil)
		mustAppend(t, log, UserMessage, MessageData{Message: user(strings.Repeat("x", pad))})
		report, err := store.Save(id, log)
		var tooLarge *TooLargeError
		switch {
		case errors.As(err, &tooLarge):
			pad -= tooLarge.Size - maxLoadBytes
			continue
		case err != nil:
			t.Fatal(err)
		}
		info, err := os.Stat(report.Path)
		if err != nil {
			t.Fatal(err)
		}
		if int(info.Size()) < maxLoadBytes {
			pad += maxLoadBytes - int(info.Size())
			continue
		}
		if _, _, err := newTestStore(t, dir).Load(id); err != nil {
			t.Fatalf("a file exactly at the bound does not load: %v", err)
		}
		return
	}
	t.Fatal("could not land a file exactly on the bound")
}

func TestSaveEvictsPrunedSessionIDsFromTrackingMaps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := newTestStore(t, dir)
	store.setLimits(0, 3)
	store.Now = func() time.Time { return now }

	ids := make([]string, 6)
	for i := range ids {
		now = now.Add(time.Second)
		id := newID(t)
		ids[i] = id
		log := NewLog()
		conversation(t, log, "prompt", "tool", "answer")
		if _, err := store.Save(id, log); err != nil {
			t.Fatalf("Save(%d, %s): %v", i, id, err)
		}
	}

	listed, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("List() returned %d sessions, want 3", len(listed))
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.knownGen) != 3 || len(store.knownLastSeq) != 3 || len(store.knownTrimmed) != 3 || len(store.knownCreatedAt) != 3 {
		t.Fatalf("tracking map lengths = (gen:%d, lastSeq:%d, trimmed:%d, createdAt:%d), want all 3",
			len(store.knownGen), len(store.knownLastSeq), len(store.knownTrimmed), len(store.knownCreatedAt))
	}
	for _, prunedID := range ids[:3] {
		if _, ok := store.knownGen[prunedID]; ok {
			t.Errorf("knownGen still contains pruned session %s", prunedID)
		}
		if _, ok := store.knownLastSeq[prunedID]; ok {
			t.Errorf("knownLastSeq still contains pruned session %s", prunedID)
		}
		if _, ok := store.knownTrimmed[prunedID]; ok {
			t.Errorf("knownTrimmed still contains pruned session %s", prunedID)
		}
		if _, ok := store.knownCreatedAt[prunedID]; ok {
			t.Errorf("knownCreatedAt still contains pruned session %s", prunedID)
		}
	}
	for _, keptID := range ids[3:] {
		if store.knownGen[keptID] != 1 {
			t.Errorf("knownGen[%s] = %d, want 1", keptID, store.knownGen[keptID])
		}
		if store.knownLastSeq[keptID] == 0 {
			t.Errorf("knownLastSeq[%s] = 0, want > 0", keptID)
		}
		if _, ok := store.knownTrimmed[keptID]; !ok {
			t.Errorf("knownTrimmed missing kept session %s", keptID)
		}
		if store.knownCreatedAt[keptID].IsZero() {
			t.Errorf("knownCreatedAt[%s] is zero", keptID)
		}
	}
}
