//go:build unix

package treefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO at a name must be refused without blocking: opening one for reading
// waits for a writer that never comes.
func TestReadFileRefusesAFifoWithoutBlocking(t *testing.T) {
	anchor, _ := tree(t)
	if err := syscall.Mkfifo(filepath.Join(anchor, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	done := make(chan error, 1)
	go func() {
		_, err := ReadFile(root, "pipe", ReadOptions{Limit: 10})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("got %v, want a refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO blocked")
	}
}

// A character device the repository links to is a link, and is refused as one.
func TestReadFileRefusesALinkToADevice(t *testing.T) {
	anchor, _ := tree(t)
	link(t, os.DevNull, filepath.Join(anchor, "zero"))
	if err := os.Symlink("/dev/zero", filepath.Join(anchor, "z")); err != nil {
		t.Skip(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{"zero", "z"} {
		if _, err := ReadFile(root, name, ReadOptions{Limit: 10}); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The macOS CI leak (Manvi#33, go-test (macos-latest), zw24_residue_test.go:398:
// 1 of 252928 reads returned the outside file), injected rather than raced. One
// lstat is a lookup of the name and then a read of the attributes of the file it
// found, and those are two moments: an unlink of the in-tree name that lands
// between them gives a lookup that found the name and a link count, read after
// the unlink, of one. The lookup here finds the name, the name is unlinked, and
// the attributes returned are the file's own after the unlink (read through its
// outside name), which is what such a straddled lstat reports. The name is
// unlinked before the handle is counted and relinked before the lookup, as in
// TestAnOutsideFileIsNeverReadWhenTheNameIsUnlinkedAgainAfterTheLookup, and
// relinked once more after the read, so that a confirmation after the read that
// repeats the same lookup is straddled again rather than finding the name gone.
// Linux refuses this through handleStillNamed (the entry the handle was opened
// through is gone); the other unix targets refuse it through the change-time
// bracket around the lookup (the unlink moved the file's change time between
// the handle's stat before the lookup and the lookup's own), on a file system
// whose change time is finer than the race, as the test directory's is here
// (APFS on macOS); on a coarser one the bracket cannot see it (see confirmNamed).
func TestAnOutsideFileIsNeverReadThroughALookupThatStraddledAnUnlink(t *testing.T) {
	root, entry, secret := outsideEntry(t, "entry")
	var ran []string
	hook(t, &beforeLinkCount, onceLogged(t, &ran, "unlink before the count", func() error { return os.Remove(entry) }))
	hook(t, &afterLinkCount, onceLogged(t, &ran, "relink before the lookup", func() error { return os.Link(secret, entry) }))
	hook(t, &afterRead, onceLogged(t, &ran, "relink after the read", func() error { return os.Link(secret, entry) }))
	saved := lookupName
	t.Cleanup(func() { lookupName = saved })
	straddled := 0
	lookupName = func(r *os.Root, name string) (fs.FileInfo, error) {
		found, err := saved(r, name)
		if err != nil {
			return found, err
		}
		// The lookup found the name; the unlink lands before its attributes are read.
		if err := os.Remove(entry); err != nil {
			t.Errorf("unlink inside the lookup: %v", err)
			return found, nil
		}
		straddled++
		return os.Lstat(secret)
	}
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	t.Logf("steps that ran: %q; lookups straddled: %d; outcome: %v", ran, straddled, err)
	if string(data) == "outside data" {
		t.Fatalf("read %q, %v: the outside file was read through a lookup whose count was read after the name's unlink", data, err)
	}
	if want := []string{"unlink before the count", "relink before the lookup"}; len(ran) < 2 || !slices.Equal(ran[:2], want) || straddled == 0 {
		t.Fatalf("steps that ran: %q, lookups straddled: %d; want %q and at least one straddled lookup", ran, straddled, want)
	}
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrUnstable) {
		t.Fatalf("read %q, %v: want the name reported gone or unstable once its lookup is seen to have straddled the unlink", data, err)
	}
}

// The bracket's other side: a change to the file's status between the handle's
// stat before the lookup and the lookup's own, here a chmod, is not told apart
// from a link or an unlink, so the read goes round again rather than trusting the
// count, and the second round, with nothing changing, reads the in-tree file.
func TestAStatusChangeDuringTheLookupSendsTheReadRoundAgain(t *testing.T) {
	anchor, _ := tree(t)
	entry := filepath.Join(anchor, "entry")
	if err := os.WriteFile(entry, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A change time that is coarser than this test must still move at the chmod.
	time.Sleep(50 * time.Millisecond)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	saved := lookupName
	t.Cleanup(func() { lookupName = saved })
	lookups, chmods := 0, 0
	lookupName = func(r *os.Root, name string) (fs.FileInfo, error) {
		if lookups++; lookups == 1 {
			if err := os.Chmod(entry, 0o640); err != nil {
				t.Errorf("chmod before the lookup: %v", err)
			} else {
				chmods++
			}
		}
		return saved(r, name)
	}
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if err != nil || string(data) != "inside" {
		t.Fatalf("read %q, %v; want the in-tree file", data, err)
	}
	// One lookup in the open that saw the chmod, one in the open that did not, and
	// one after the read.
	if chmods != 1 || lookups != 3 {
		t.Fatalf("lookups: %d, chmods: %d; want 3 lookups, the first of them sent round again by the chmod", lookups, chmods)
	}
}

// The file systems this suite's trees and checkout sit on must be ones a
// single-link read is allowed on, or every single-link test here would be
// testing the refusal instead; logged, so CI shows what its runners use.
func TestTheTestTreeIsOnAFileSystemSingleLinkReadsAllow(t *testing.T) {
	for what, dir := range map[string]string{"t.TempDir": t.TempDir(), "the package directory": "."} {
		d, err := os.Open(dir) // #nosec G304 -- this test's own directories
		if err != nil {
			t.Fatal(err)
		}
		name, err := handleFileSystem(d)
		_ = d.Close()
		if err != nil {
			t.Fatalf("%s (%s): %v", what, dir, err)
		}
		allowed := singleLinkFileSystemAllowed(runtime.GOOS, name)
		t.Logf("%s (%s) is on %q on %s: single-link reads allowed: %v", what, dir, name, runtime.GOOS, allowed)
		if !allowed && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
			t.Errorf("%s is on %q, where single-link reads are refused; the single-link tests here would only see the refusal", what, name)
		}
	}
}

// A single-link read on a file system it cannot confirm on fails closed as
// unsupported, naming the file system, for an ordinary in-tree file: not a
// refusal of the file, not a race reported after retries.
func TestASingleLinkReadOnAFileSystemItCannotConfirmFailsClosedAsUnsupported(t *testing.T) {
	anchor, _ := tree(t)
	if err := os.WriteFile(filepath.Join(anchor, "entry"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	saved := fileSystemOf
	t.Cleanup(func() { fileSystemOf = saved })
	fileSystemOf = func(*os.File) (string, error) { return "nfs", nil }
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if data != nil || !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, ErrRefused) || errors.Is(err, ErrUnstable) {
		t.Fatalf("read %q, %v: want unsupported", data, err)
	}
	var typed *UnsupportedFileSystemError
	if !errors.As(err, &typed) || typed.FileSystem != "nfs" || typed.Path != filepath.Join(anchor, "entry") {
		t.Fatalf("%v (%+v): want an *UnsupportedFileSystemError naming nfs and the file", err, typed)
	}
	if !strings.Contains(err.Error(), "nfs") || !strings.Contains(err.Error(), filepath.Join(anchor, "entry")) {
		t.Fatalf("%v: want the file system and the path named", err)
	}
	if err := Check(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Check: %v; want unsupported", err)
	}
	// Without SingleLink the file system is not asked.
	if data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10}); err != nil || string(data) != "inside" {
		t.Fatalf("a read without SingleLink = %q, %v", data, err)
	}
	// A file system that cannot be asked fails closed too.
	fileSystemOf = func(*os.File) (string, error) { return "", syscall.EIO }
	if _, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("a file system that could not be asked: %v; want its error", err)
	}
}

// statOnly is a FileInfo that carries no stat.
type statOnly struct{ fs.FileInfo }

func (statOnly) Sys() any { return nil }

// A stat without a change time cannot be bracketed: that is unsupported, not a
// change to be retried until it is reported unstable.
func TestAStatWithoutAChangeTimeIsUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	real, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := unchangedAcross(real, real, real); err != nil || !same {
		t.Fatalf("three equal stats = %v, %v; want unchanged", same, err)
	}
	for i, infos := range [][3]fs.FileInfo{
		{statOnly{real}, real, real},
		{real, statOnly{real}, real},
		{real, real, statOnly{real}},
	} {
		same, err := unchangedAcross(infos[0], infos[1], infos[2])
		if same || !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, ErrUnstable) {
			t.Errorf("stat %d without a change time = %v, %v; want unsupported", i, same, err)
		}
	}
}

// The three answers a single-link read gives never share an error value or a
// message: a verified read, a link detected (ErrRefused) and a link that could
// not be verified because the file system cannot confirm it
// (ErrUnsupportedFileSystem). A caller tells them apart with errors.Is and
// errors.As alone.
func TestASingleLinkReadAnswersVerifiedLinkDetectedOrUnsupportedAndNeverConfusesThem(t *testing.T) {
	anchor, outside := tree(t)
	if err := os.WriteFile(filepath.Join(anchor, "single"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(anchor, "linked")); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	o := ReadOptions{Limit: 1 << 10, SingleLink: true}
	var typed *UnsupportedFileSystemError
	isUnsupported := func(err error) bool {
		return errors.Is(err, ErrUnsupportedFileSystem) && errors.Is(err, errors.ErrUnsupported) &&
			errors.As(err, &typed) && !errors.Is(err, ErrRefused)
	}

	// Where the test tree's own file system is not allowed (every unix but
	// macOS and Linux), every single-link read is the unsupported answer, the
	// in-tree file and the linked one alike.
	d, err := os.Open(anchor) // #nosec G304 -- this test's own directory
	if err != nil {
		t.Fatal(err)
	}
	here, fsErr := handleFileSystem(d)
	_ = d.Close()
	if fsErr != nil {
		t.Fatal(fsErr)
	}
	if !singleLinkFileSystemAllowed(runtime.GOOS, here) {
		for _, name := range []string{"single", "linked"} {
			if data, err := ReadFile(root, name, o); data != nil || !isUnsupported(err) {
				t.Errorf("%s on %q (%s): %q, %v; want the unsupported answer", name, here, runtime.GOOS, data, err)
			}
		}
		return
	}

	data, err := ReadFile(root, "single", o)
	if err != nil || string(data) != "inside" {
		t.Fatalf("verified: %q, %v", data, err)
	}

	_, linked := ReadFile(root, "linked", o)
	if !errors.Is(linked, ErrRefused) || errors.Is(linked, ErrUnsupportedFileSystem) ||
		errors.Is(linked, errors.ErrUnsupported) || errors.As(linked, &typed) {
		t.Fatalf("link detected: %v; want ErrRefused alone", linked)
	}

	saved := fileSystemOf
	t.Cleanup(func() { fileSystemOf = saved })
	fileSystemOf = func(*os.File) (string, error) { return "nfs", nil }
	_, unsupported := ReadFile(root, "single", o)
	if !isUnsupported(unsupported) {
		t.Fatalf("unsupported: %v; want ErrUnsupportedFileSystem, errors.ErrUnsupported and the type, never ErrRefused", unsupported)
	}
	if linked.Error() == unsupported.Error() || strings.Contains(unsupported.Error(), "refused:") ||
		strings.Contains(linked.Error(), "safety refusal, not a bad") {
		t.Fatalf("the two messages are not distinct:\n%v\n%v", linked, unsupported)
	}
}

// A publish of a file that will be read single-link is refused before its name
// lands on a file system where that read is refused, and leaves nothing behind:
// no name, no stage, and a file it would have replaced untouched. Without
// SingleLink the file system is not asked.
func TestAPublishForASingleLinkReadOnARefusedFileSystemLeavesNothing(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := os.WriteFile(filepath.Join(anchor, "kept"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := fileSystemOf
	t.Cleanup(func() { fileSystemOf = saved })
	fileSystemOf = func(*os.File) (string, error) { return "nfs", nil }

	for _, c := range []struct {
		name    string
		replace bool
	}{{"entry", false}, {"kept", true}} {
		err := Publish(root, c.name, []byte("new"), PublishOptions{Replace: c.replace, SingleLink: true})
		var typed *UnsupportedFileSystemError
		if !errors.As(err, &typed) || !typed.OnWrite || typed.FileSystem != "nfs" ||
			typed.Path != filepath.Join(anchor, c.name) || errors.Is(err, ErrRefused) {
			t.Fatalf("%s: %v (%+v); want the typed refusal of the write, naming the file", c.name, err, typed)
		}
		if !strings.Contains(err.Error(), "was not written") || !strings.Contains(err.Error(), "nfs") {
			t.Fatalf("%s: %v; want it worded as a write refused on nfs", c.name, err)
		}
	}
	entries, err := os.ReadDir(anchor)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "kept" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("left behind: %q; want kept alone", names)
	}
	if got, err := os.ReadFile(filepath.Join(anchor, "kept")); err != nil || string(got) != "old" { // #nosec G304 -- this test's own tree
		t.Fatalf("the file a refused replace would have replaced is %q, %v", got, err)
	}
	if err := Publish(root, "entry", []byte("new"), PublishOptions{}); err != nil {
		t.Fatalf("a publish without SingleLink asked the file system: %v", err)
	}
	// A file system that cannot be asked refuses the write too, as could-not-tell.
	fileSystemOf = func(*os.File) (string, error) { return "", syscall.EIO }
	if err := Publish(root, "other", []byte("x"), PublishOptions{SingleLink: true}); !errors.Is(err, syscall.EIO) || errors.Is(err, ErrUnsupportedFileSystem) {
		t.Fatalf("a file system that could not be asked: %v; want its error, not the unsupported answer", err)
	}
	if _, err := os.Lstat(filepath.Join(anchor, "other")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a write whose file system could not be asked landed: %v", err)
	}
}

// A probe asks the directory itself, or the nearest one that exists when it
// does not, and creates nothing; it answers supported, refused or could not be
// determined with the read's own decision.
func TestAProbeAsksTheNearestExistingDirectoryAndCreatesNothing(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "state", "artifacts")
	probe, err := ProbeSingleLinkFileSystem(missing)
	if err != nil || probe.Probed != base || !singleLinkFileSystemAllowed(runtime.GOOS, probe.FileSystem) {
		t.Fatalf("probe of a missing store = %+v, %v; want %s on an allowed file system", probe, err, base)
	}
	if _, err := os.Lstat(filepath.Join(base, "state")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the probe created something: %v", err)
	}
	if probe, err := ProbeSingleLinkFileSystem(base); err != nil || probe.Probed != base {
		t.Fatalf("probe of an existing directory = %+v, %v", probe, err)
	}

	saved := fileSystemOf
	t.Cleanup(func() { fileSystemOf = saved })
	fileSystemOf = func(*os.File) (string, error) { return "nfs", nil }
	probe, err = ProbeSingleLinkFileSystem(missing)
	var typed *UnsupportedFileSystemError
	if !errors.As(err, &typed) || typed.FileSystem != "nfs" || probe.FileSystem != "nfs" || probe.Probed != base {
		t.Fatalf("probe on nfs = %+v, %v; want the typed refusal", probe, err)
	}
	fileSystemOf = func(*os.File) (string, error) { return "", syscall.EIO }
	probe, err = ProbeSingleLinkFileSystem(missing)
	if !errors.Is(err, ErrFileSystemUnknown) || !errors.Is(err, syscall.EIO) || errors.As(err, &typed) {
		t.Fatalf("probe that could not ask = %+v, %v; want could-not-determine", probe, err)
	}
	fileSystemOf = saved

	// A file where a directory of the path should be cannot be probed through.
	blocker := filepath.Join(base, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeSingleLinkFileSystem(filepath.Join(blocker, "artifacts")); !errors.Is(err, ErrFileSystemUnknown) || errors.As(err, &typed) {
		t.Fatalf("probe through a file = %v; want could-not-determine", err)
	}
}

// The exported stub cannot fail open: asked to stand in for a file system the
// decision allows here, it panics instead of making reads pass on it.
func TestStubFileSystemForTestRefusesAnAllowedFileSystem(t *testing.T) {
	allowed := ""
	for _, name := range []string{"apfs", "ext2/ext3/ext4", "xfs", "btrfs", "tmpfs", "f2fs"} {
		if singleLinkFileSystemAllowed(runtime.GOOS, name) {
			allowed = name
			break
		}
	}
	if allowed == "" {
		// No file system is allowed on this platform, so no name could fail open.
		for _, name := range []string{"apfs", "ext2/ext3/ext4", "ufs", "zfs", "nfs"} {
			if singleLinkFileSystemAllowed(runtime.GOOS, name) {
				t.Fatalf("%s allows %q but the probe list above missed it", runtime.GOOS, name)
			}
		}
		return
	}
	saved := fileSystemOf
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "stubs only a refused file system") {
				t.Fatalf("stubbing the allowed %q: recovered %v; want a panic", allowed, r)
			}
		}()
		StubFileSystemForTest(t, allowed)
	}()
	if fmt.Sprintf("%p", fileSystemOf) != fmt.Sprintf("%p", saved) {
		t.Fatal("a refused stub still replaced the file-system question")
	}
	// A refused name is stubbed, restored by restore and again by the cleanup.
	restore := StubFileSystemForTest(t, "nfs")
	if name, _ := fileSystemOf(nil); name != "nfs" {
		t.Fatalf("stubbed name = %q", name)
	}
	restore()
	restore()
	if fmt.Sprintf("%p", fileSystemOf) != fmt.Sprintf("%p", saved) {
		t.Fatal("restore did not put the real question back")
	}
}
