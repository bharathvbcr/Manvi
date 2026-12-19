package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func savedSession(t *testing.T) (*Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	s := newTestStore(t, dir)
	log := NewLog()
	if _, err := log.Append(TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	report, err := s.Save(id, log)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	return s, id, report.Path
}

func TestLoadRefusesASymlinkedSessionFile(t *testing.T) {
	s, id, path := savedSession(t)
	target := filepath.Join(t.TempDir(), "elsewhere.sqlite")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := s.Load(id); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a symlinked session loaded: %v", err)
	}
}

func TestLoadRefusesAnOversizeSessionFileWithoutReadingIt(t *testing.T) {
	dir := t.TempDir()
	s := newTestStore(t, dir)
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	// Legacy JSON file over maxLoadBytes must be refused by readBounded without reading it.
	legacyPath := filepath.Join(dir, name(id, 1))
	if err := os.WriteFile(legacyPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(legacyPath, maxLoadBytes+1); err != nil { // sparse: no real disk is spent
		t.Fatal(err)
	}
	if _, _, err := s.Load(id); err == nil || !strings.Contains(err.Error(), "load bound") {
		t.Fatalf("an oversize session loaded: %v", err)
	}
}
