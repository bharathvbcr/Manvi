package lessons

import (
	"errors"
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
