package lessons

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/artifacts"
)

// unsupportedStore answers every read as a store on a file system that cannot
// confirm a single-link read.
type unsupportedStore struct{ gets, writes int }

func (s *unsupportedStore) Get(name string) (*artifacts.Artifact, error) {
	s.gets++
	return nil, &artifacts.UnsupportedFileSystemError{Path: "/store/" + name, FileSystem: "nfs", Platform: "linux"}
}

func (s *unsupportedStore) Create(string, string, artifacts.Metadata) (*artifacts.Artifact, error) {
	s.writes++
	return nil, errors.New("not reached")
}

func (s *unsupportedStore) UpdateIfRevision(string, string, *artifacts.Metadata, int) (*artifacts.Artifact, error) {
	s.writes++
	return nil, errors.New("not reached")
}

// Save on such a store says so at once: one read, no write, the typed reason,
// and not "kept changing under this save" after every attempt.
func TestSaveOnAnUnsupportedFileSystemSaysSoAtOnce(t *testing.T) {
	st := &unsupportedStore{}
	_, _, err := save(st, "gitpulse", "sess-1", parsed(t))
	var typed *artifacts.UnsupportedFileSystemError
	if !errors.Is(err, artifacts.ErrUnsupportedFileSystem) || !errors.As(err, &typed) || strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("save = %v; want the typed unsupported-file-system reason", err)
	}
	if st.gets != 1 || st.writes != 0 {
		t.Fatalf("reads %d, writes %d; want one read and no write", st.gets, st.writes)
	}
}

// newOnUnsupportedStore is an empty store on a file system it cannot read back:
// Get finds nothing, and Create refuses the write.
type newOnUnsupportedStore struct{ gets, creates, updates int }

func (s *newOnUnsupportedStore) Get(name string) (*artifacts.Artifact, error) {
	s.gets++
	return nil, fmt.Errorf("artifacts: artifact %q %w", name, artifacts.ErrNotFound)
}

func (s *newOnUnsupportedStore) Create(name, _ string, _ artifacts.Metadata) (*artifacts.Artifact, error) {
	s.creates++
	return nil, fmt.Errorf("artifacts: %w", &artifacts.UnsupportedFileSystemError{Path: "/store/" + name, FileSystem: "nfs", Platform: "linux", OnWrite: true})
}

func (s *newOnUnsupportedStore) UpdateIfRevision(string, string, *artifacts.Metadata, int) (*artifacts.Artifact, error) {
	s.updates++
	return nil, errors.New("not reached")
}

// A first lesson on such a store is refused when it is written, at once, with
// the typed reason, instead of being written and then refused on every later
// save. This pins save's handling of the refusal (one Get, one Create, no
// retry, the error returned as it came); that the store really refuses the
// write is TestSaveOnARealRefusedStoreStoresNothing's.
func TestSaveOfANewLessonOnAnUnsupportedFileSystemIsRefusedAtTheWrite(t *testing.T) {
	st := &newOnUnsupportedStore{}
	_, _, err := save(st, "gitpulse", "sess-1", parsed(t))
	var typed *artifacts.UnsupportedFileSystemError
	if !errors.As(err, &typed) || !typed.OnWrite || strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("save = %v; want the typed refusal of the write", err)
	}
	if st.gets != 1 || st.creates != 1 || st.updates != 0 {
		t.Fatalf("gets %d, creates %d, updates %d; want one of each read and write, no retry", st.gets, st.creates, st.updates)
	}
}
