package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// stubArtifactProbe makes doctor's probe answer probe and err.
func stubArtifactProbe(t *testing.T, probe treefile.FileSystemProbe, err error) {
	t.Helper()
	saved := probeArtifactFileSystem
	t.Cleanup(func() { probeArtifactFileSystem = saved })
	probeArtifactFileSystem = func(*artifacts.Store) (treefile.FileSystemProbe, error) { return probe, err }
}

// symlink makes the link a test is about. Every test here treats a failure the
// same way: a link that cannot be made is a test that proved nothing, so it
// fails and does not skip.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("this test needs a symbolic link (on Windows, developer mode or an administrator): %v", err)
	}
}

// reportFor is doctor's row for a store over rel below anchor.
func reportFor(t *testing.T, anchor, rel string) string {
	t.Helper()
	store, err := artifacts.NewStoreUnder(anchor, rel)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	reportArtifactFileSystem(&out, store)
	return out.String()
}

// The test host's own file system is one the store is offered on (APFS on
// macOS, ext4 on Linux, a local NTFS drive on Windows), and doctor says so,
// naming it and the directory it asked.
func TestDoctorReportsASupportedArtifactFileSystem(t *testing.T) {
	dir := t.TempDir()
	text := reportFor(t, dir, ".")
	if !strings.HasPrefix(text, "  artifact fs     supported: ") || !strings.Contains(text, dir) ||
		strings.Contains(text, "REFUSED") || strings.Contains(text, "UNDETERMINED") || strings.Contains(text, "does not exist yet") {
		t.Fatalf("doctor on the test host:\n%s", text)
	}
}

// A store that does not exist yet is answered for the nearest directory that
// does, which is said, and nothing is created.
func TestDoctorProbesTheNearestExistingDirectoryOfAStoreNotMadeYet(t *testing.T) {
	base := t.TempDir()
	rel := filepath.Join(".devcouncil", "artifacts")
	text := reportFor(t, base, rel)
	if !strings.Contains(text, "supported: ") || !strings.Contains(text, " at "+base+"\n") ||
		!strings.Contains(text, filepath.Join(base, rel)+" does not exist yet; probed its nearest existing directory") {
		t.Fatalf("doctor on a store not made yet:\n%s", text)
	}
	if _, err := os.Lstat(filepath.Join(base, ".devcouncil")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created the store's directory: %v", err)
	}
}

// The nearest-directory line is said only when the probe answered for an
// ancestor: never for a probe that stopped somewhere without answering, and
// never from comparing two spellings of one path.
func TestDoctorSaysANearestDirectoryWasProbedOnlyWhenItWas(t *testing.T) {
	dir := t.TempDir()
	stubArtifactProbe(t, treefile.FileSystemProbe{Dir: "relative/artifacts", Probed: dir, FileSystem: "apfs"}, nil)
	if text := reportFor(t, dir, "."); strings.Contains(text, "does not exist yet") {
		t.Fatalf("a probe of the store itself, spelled differently, read as an ancestor's:\n%s", text)
	}
	stubArtifactProbe(t, treefile.FileSystemProbe{Dir: filepath.Join(dir, "a", "artifacts"), Probed: dir},
		errors.Join(treefile.ErrFileSystemUnknown, syscall.EACCES))
	if text := reportFor(t, dir, "."); strings.Contains(text, "does not exist yet") || !strings.Contains(text, "UNDETERMINED") {
		t.Fatalf("a probe that could not ask was said to have probed an ancestor:\n%s", text)
	}
}

// With the real probe: a file where a directory of the store's path should be
// is REFUSED, and is not said to be a store not made yet.
func TestDoctorDoesNotCallAStoreBlockedByAFileNotMadeYet(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if text := reportFor(t, dir, filepath.Join("file", "artifacts")); strings.Contains(text, "does not exist yet") ||
		!strings.Contains(text, "REFUSED:") || strings.Contains(text, "UNDETERMINED") {
		t.Fatalf("a file blocking the store's path:\n%s", text)
	}
}

// A store reached through a link below its anchor is REFUSED, never reported
// as supported or UNDETERMINED: the store will not write through it.
func TestDoctorNeverReportsAStoreThroughALinkAsSupported(t *testing.T) {
	base := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(elsewhere, "artifacts"), 0o750); err != nil {
		t.Fatal(err)
	}
	symlink(t, elsewhere, filepath.Join(base, ".devcouncil"))
	text := reportFor(t, base, filepath.Join(".devcouncil", "artifacts"))
	if strings.Contains(text, "supported:") || !strings.Contains(text, "REFUSED:") ||
		strings.Contains(text, "UNDETERMINED") || strings.Contains(text, "does not exist yet") {
		t.Fatalf("a store through a link:\n%s", text)
	}
}

// A dangling symlink at or above the artifact store anchor must be reported as
// REFUSED, never falling back to an ancestor directory and printing supported.
func TestDoctorRefusesDanglingSymlinkAtOrAboveArtifactAnchor(t *testing.T) {
	base := t.TempDir()
	dangling := filepath.Join(base, "dangling")
	symlink(t, filepath.Join(base, "missing-target"), dangling)

	for _, tc := range []struct {
		name   string
		anchor string
		rel    string
	}{
		{name: "dangling at anchor", anchor: dangling, rel: "artifacts"},
		{name: "dangling above anchor", anchor: filepath.Join(dangling, "nested"), rel: "artifacts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := reportFor(t, tc.anchor, tc.rel)
			if !strings.Contains(text, "REFUSED:") || strings.Contains(text, "supported:") ||
				strings.Contains(text, "UNDETERMINED") || strings.Contains(text, "does not exist yet") {
				t.Fatalf("%s:\n%s", tc.name, text)
			}
		})
	}
}

// A path-escape or containment refusal (treefile.ErrRefused) prints REFUSED
// with the refusal reason rather than UNDETERMINED.
func TestDoctorReportsContainmentRefusalAsRefused(t *testing.T) {
	dir := t.TempDir()
	stubArtifactProbe(t, treefile.FileSystemProbe{Dir: filepath.Join(dir, "..", "escape"), Probed: dir},
		errors.Join(treefile.ErrRefused, errors.New("leaves the directory it is resolved under")))
	text := reportFor(t, dir, ".")
	if !strings.Contains(text, "artifact fs     REFUSED: ") || !strings.Contains(text, "leaves the directory it is resolved under") ||
		strings.Contains(text, "UNDETERMINED") || strings.Contains(text, "supported:") {
		t.Fatalf("doctor on a containment refusal:\n%s", text)
	}
}

// A refused file system is REFUSED, with treefile's reason (the file system,
// the path and the remedy), and is never shown as supported.
func TestDoctorReportsARefusedArtifactFileSystem(t *testing.T) {
	dir := t.TempDir()
	stubArtifactProbe(t, treefile.FileSystemProbe{Dir: dir, Probed: dir, FileSystem: "nfs"},
		&treefile.UnsupportedFileSystemError{Path: dir, FileSystem: "nfs", Platform: runtime.GOOS})
	text := reportFor(t, dir, ".")
	// The path in the exact form the refusal prints it (treefile.QuotePath):
	// on Windows its backslashes are not doubled.
	for _, want := range []string{"artifact fs     REFUSED: treefile: " + treefile.QuotePath(dir) + " was not read.", "nfs", "safety refusal", "Move the artifact store", "will be refused there"} {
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
	stubArtifactProbe(t, treefile.FileSystemProbe{Dir: dir, Probed: dir}, errors.Join(treefile.ErrFileSystemUnknown, syscall.EIO))
	text := reportFor(t, dir, ".")
	if !strings.Contains(text, "artifact fs     UNDETERMINED (not a pass): ") || !strings.Contains(text, syscall.EIO.Error()) ||
		strings.Contains(text, "supported:") || strings.Contains(text, "REFUSED") {
		t.Fatalf("doctor on an undetermined file system:\n%s", text)
	}
}

// The row is in doctor's report and answers for the directory the store itself
// writes to: before the first write, for the directory it would be made in;
// after, for the store's own directory, found by writing an artifact through
// newArtifactStore and looking for it there. A store that is a link, and a
// refused state directory, are not probed through.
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
	report := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := doctor(t.Context(), &out, reg); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	text := report()
	if !strings.Contains(text, "artifact fs     supported: ") || !strings.Contains(text, " at "+state+"\n") ||
		!strings.Contains(text, " does not exist yet; probed its nearest existing directory") {
		t.Fatalf("doctor before the store's first write:\n%s", text)
	}

	store, err := newArtifactStore()
	if err != nil {
		t.Fatal(err)
	}
	art, err := store.Create("probe-target.md", "x", artifacts.Metadata{})
	if err != nil {
		t.Fatal(err)
	}
	written := filepath.Dir(art.Path)
	if _, err := os.Stat(filepath.Join(written, "probe-target.md")); err != nil {
		t.Fatalf("the artifact is not where the store says: %v", err)
	}
	text = report()
	if !strings.Contains(text, "artifact fs     supported: ") || !strings.Contains(text, " at "+written+"\n") ||
		strings.Contains(text, "does not exist yet") {
		t.Fatalf("doctor did not answer for %s, where the store wrote:\n%s", written, text)
	}

	asked := false
	stubArtifactProbe(t, treefile.FileSystemProbe{}, nil)
	probeArtifactFileSystem = func(*artifacts.Store) (treefile.FileSystemProbe, error) {
		asked = true
		return treefile.FileSystemProbe{}, nil
	}
	if err := os.RemoveAll(written); err != nil {
		t.Fatal(err)
	}
	symlink(t, t.TempDir(), written)
	if text := report(); asked || !strings.Contains(text, "artifact fs     NOT PROBED: the artifact store was refused") {
		t.Fatalf("a store that is a link was probed (%v) or not said:\n%s", asked, text)
	}

	var out bytes.Buffer
	if err := doctorWithState(t.Context(), &out, reg, errors.New("the state directory is a link")); err != nil {
		t.Fatal(err)
	}
	if asked || !strings.Contains(out.String(), "artifact fs     NOT PROBED: the state directory was refused") {
		t.Fatalf("a refused state directory was probed (%v) or not said:\n%s", asked, out.String())
	}
}
