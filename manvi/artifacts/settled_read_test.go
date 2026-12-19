package artifacts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// settledStore is a store holding "doc" at revision 2, so an Update has already
// replaced its content and record once, and the path of the entry's lock file.
func settledStore(t *testing.T) (*Store, string) {
	t.Helper()
	anchor := filepath.Join(t.TempDir(), "anchor")
	if err := os.Mkdir(anchor, 0o750); err != nil {
		t.Fatal(err)
	}
	s, err := NewStoreUnder(anchor, "store")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("doc", "v0", Metadata{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update("doc", "v1", nil); err != nil {
		t.Fatal(err)
	}
	return s, filepath.Join(anchor, "store", ".doc."+lockNonce+".tmp")
}

// unstable is the error treefile gives a reader that lost every one of its
// bounded retries to a writer replacing the name.
func unstable(rel string) error {
	return fmt.Errorf("treefile: %q was replaced 4 times while it was being opened, so it was not read: %w", rel, treefile.ErrUnstable)
}

// lockIsHeld reports whether the entry lock at path is held by someone else:
// a second taker in this process gives up when its short wait runs out.
func lockIsHeld(t *testing.T, path string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	unlock, err := filelock.Lock(ctx, path)
	if err != nil {
		return true
	}
	unlock()
	return false
}

// A reader descheduled across every one of treefile's retries while Updates
// keep replacing the entry gets ErrUnstable for a file that existed throughout.
// Get and List must not pass that on: the read is made once more holding the
// entry's lock, which every Update holds across its replaces. The stand-in
// readers model exactly that writer: a read made without the lock always loses
// the race, and a read made holding it never does.
func TestAReadThatKeepsLosingToAnUpdateIsReadAgainUnderTheEntryLock(t *testing.T) {
	s, lockPath := settledStore(t)
	savedRead, savedCheck := readTree, checkTree
	t.Cleanup(func() { readTree, checkTree = savedRead, savedCheck })
	locked := map[string]int{}
	lose := func(rel string) error {
		if !lockIsHeld(t, lockPath) {
			return unstable(rel)
		}
		locked[rel]++
		return nil
	}
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		if err := lose(rel); err != nil {
			return nil, err
		}
		return savedRead(root, rel, o)
	}
	checkTree = func(root *os.Root, rel string, o treefile.ReadOptions) error {
		if err := lose(rel); err != nil {
			return err
		}
		return savedCheck(root, rel, o)
	}

	art, err := s.Get("doc")
	if err != nil {
		t.Fatalf("Get of an entry an Update kept replacing = %v; want it read", err)
	}
	if art.Content != "v1" || art.Revision != 2 {
		t.Fatalf("Get = %q at revision %d; want v1 at revision 2", art.Content, art.Revision)
	}
	if locked["doc"] != 1 || locked["doc"+metaSuffix] != 1 {
		t.Fatalf("Get's reads under the entry lock = %v; want the content and the record once each", locked)
	}

	clear(locked)
	arts, err := s.List()
	if err != nil || len(arts) != 1 || arts[0].Revision != 2 {
		t.Fatalf("List = %v, %v; want doc at revision 2 and no skipped entry", arts, err)
	}
	if locked["doc"] != 1 || locked["doc"+metaSuffix] != 1 {
		t.Fatalf("List's reads under the entry lock = %v; want the content and the record once each", locked)
	}
	if lockIsHeld(t, lockPath) {
		t.Fatal("the entry's lock is still held after the read that took it")
	}
}

// A read that is still unstable holding the lock, or that cannot take the
// lock, fails, and says both what the read met and why the lock did not help.
// Only ErrUnstable takes the lock: a refusal is returned as it was found.
func TestAnUnsettledReadReportsTheRaceAndTheLock(t *testing.T) {
	s, lockPath := settledStore(t)
	savedRead, savedCheck, savedWait := readTree, checkTree, lockWait
	t.Cleanup(func() { readTree, checkTree, lockWait = savedRead, savedCheck, savedWait })
	readTree = func(_ *os.Root, rel string, _ treefile.ReadOptions) ([]byte, error) { return nil, unstable(rel) }
	checkTree = func(_ *os.Root, rel string, _ treefile.ReadOptions) error { return unstable(rel) }

	if _, err := s.Get("doc"); !errors.Is(err, treefile.ErrUnstable) {
		t.Fatalf("Get that never settles = %v; want ErrUnstable", err)
	}

	unlock, err := filelock.Lock(t.Context(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	lockWait = 100 * time.Millisecond
	_, err = s.Get("doc")
	unlock()
	if !errors.Is(err, treefile.ErrUnstable) || !errors.Is(err, ErrLocked) {
		t.Fatalf("Get with the entry lock held elsewhere = %v; want ErrUnstable joined with ErrLocked", err)
	}

	refused := fmt.Errorf("%w: %q has 2 hard links", treefile.ErrRefused, "doc")
	locked := false
	readTree = func(*os.Root, string, treefile.ReadOptions) ([]byte, error) {
		locked = locked || lockIsHeld(t, lockPath)
		return nil, refused
	}
	if _, err := s.Get("doc"); !errors.Is(err, treefile.ErrRefused) || !strings.Contains(err.Error(), "refusing to read") {
		t.Fatalf("Get of a refused entry = %v; want the refusal", err)
	}
	if locked {
		t.Fatal("a refused read took the entry lock; only a read lost to a writer may")
	}
}
