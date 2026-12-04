package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// stubArtifactProbe makes doctor's probe answer probe and err.
func stubArtifactProbe(t *testing.T, probe treefile.FileSystemProbe, err error) {
	t.Helper()
	saved := probeArtifactFileSystem
	t.Cleanup(func() { probeArtifactFileSystem = saved })
	probeArtifactFileSystem = func(string) (treefile.FileSystemProbe, error) { return probe, err }
}

func reportFor(dir string) string {
	var out bytes.Buffer
	reportArtifactFileSystem(&out, dir)
	return out.String()
}

// The test host's own file system is one the store is offered on (APFS on
// macOS, ext4 on Linux, a local NTFS drive on Windows), and doctor says so,
// naming it and the directory it asked.
func TestDoctorReportsASupportedArtifactFileSystem(t *testing.T) {
	dir := t.TempDir()
	text := reportFor(dir)
	if !strings.HasPrefix(text, "  artifact fs     supported: ") || !strings.Contains(text, dir) ||
		strings.Contains(text, "REFUSED") || strings.Contains(text, "UNDETERMINED") || strings.Contains(text, "does not exist yet") {
		t.Fatalf("doctor on the test host:\n%s", text)
	}
}

// A store that does not exist yet is answered for the nearest directory that
// does, which is said, and nothing is created.
func TestDoctorProbesTheNearestExistingDirectoryOfAStoreNotMadeYet(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, ".devcouncil", "artifacts")
	text := reportFor(store)
	if !strings.Contains(text, "supported: ") || !strings.Contains(text, " at "+base+"\n") ||
		!strings.Contains(text, store+" does not exist yet; probed its nearest existing directory") {
		t.Fatalf("doctor on a store not made yet:\n%s", text)
	}
	if _, err := os.Lstat(filepath.Join(base, ".devcouncil")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created the store's directory: %v", err)
	}
}

// A refused file system is REFUSED, with treefile's reason (the file system,
// the path and the remedy), and is never shown as supported.
func TestDoctorReportsARefusedArtifactFileSystem(t *testing.T) {
	dir := t.TempDir()
	stubArtifactProbe(t, treefile.FileSystemProbe{Probed: dir, FileSystem: "nfs"},
		&treefile.UnsupportedFileSystemError{Path: dir, FileSystem: "nfs", Platform: "linux"})
	text := reportFor(dir)
	for _, want := range []string{"artifact fs     REFUSED: ", "nfs", dir, "safety refusal", "Move the artifact store", "will be refused there"} {
		if !strings.Contains(text, want) {
			t.Errorf("want %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "supported:") || strings.Contains(text, "UNDETERMINED") {
		t.Fatalf("a refused file system reads as something else:\n%s", text)
	}
}

// A file system that could not be asked is UNDETERMINED, said not to be a
// pass, and never shown as supported or as REFUSED.
func TestDoctorNeverShowsAnUndeterminedArtifactFileSystemAsSupported(t *testing.T) {
	dir := t.TempDir()
	stubArtifactProbe(t, treefile.FileSystemProbe{Probed: dir}, errors.Join(treefile.ErrFileSystemUnknown, syscall.EIO))
	text := reportFor(dir)
	if !strings.Contains(text, "artifact fs     UNDETERMINED (not a pass): ") || !strings.Contains(text, syscall.EIO.Error()) ||
		strings.Contains(text, "supported:") || strings.Contains(text, "REFUSED") {
		t.Fatalf("doctor on an undetermined file system:\n%s", text)
	}
}

// The row is in doctor's report, for the store under the state directory, and
// a refused state directory is not probed through.
func TestDoctorReportIncludesTheArtifactFileSystem(t *testing.T) {
	isolatedUserConfig(t)
	t.Setenv("MANVI_MODEL", "")
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")
	state := t.TempDir()
	t.Setenv("MANVI_STATE_DIR", state)
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var asked string
	stubArtifactProbe(t, treefile.FileSystemProbe{}, nil)
	probeArtifactFileSystem = func(dir string) (treefile.FileSystemProbe, error) {
		asked = dir
		return treefile.FileSystemProbe{Probed: dir, FileSystem: "apfs"}, nil
	}
	var out bytes.Buffer
	if err := doctor(&out, reg); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(state, "artifacts"); asked != want || !strings.Contains(out.String(), "artifact fs     supported: apfs at "+want) {
		t.Fatalf("doctor asked about %q; want %q, reported:\n%s", asked, want, out.String())
	}

	asked = ""
	out.Reset()
	if err := doctorWithState(&out, reg, errors.New("the state directory is a link")); err != nil {
		t.Fatal(err)
	}
	if asked != "" || !strings.Contains(out.String(), "artifact fs     NOT PROBED: the state directory was refused") {
		t.Fatalf("a refused state directory was probed (%q) or not said:\n%s", asked, out.String())
	}
}
