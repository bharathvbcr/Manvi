//go:build unix

package treefile

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
)

// fileSystemOf names the file system that holds a handle (handleFileSystem); a
// variable so a test can stand in for a file system a single-link read refuses.
var fileSystemOf = handleFileSystem

// countNameLinks is the hard-link count the file system reported for the name in
// the lookup that gave its identity (named, the lookup's lstat), which
// confirmNamed brackets with the handle's change time. It first asks which file
// system holds f, and fails closed, unsupported, on one where that confirmation
// is not known to hold (singleLinkFileSystemAllowed), with an
// *UnsupportedFileSystemError. known is false only if the
// lookup carries no stat, which does not happen on unix.
func countNameLinks(root *os.Root, f *os.File, named fs.FileInfo, name string) (n uint64, known bool, err error) {
	if err := singleLinkFileSystem(root, f, name); err != nil {
		return 0, false, err
	}
	st, isStat := named.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, false, nil
	}
	// Nlink is uint16 on darwin, uint32 on linux/arm64 and uint64 on linux/amd64,
	// so the conversion is needed on some unix targets and redundant on others.
	return uint64(st.Nlink), true, nil //nolint:unconvert,gosec // Stat_t field widths differ per GOOS; a link count is not negative
}

// singleLinkFileSystem asks which file system holds f, whose name below root is
// name, and answers an *UnsupportedFileSystemError where a single-link read
// cannot be confirmed on it (singleLinkFileSystemAllowed). It is the one
// decision a read (countNameLinks), a publish of a file that will be read that
// way (PublishOptions.SingleLink) and a probe of a directory
// (ProbeSingleLinkFileSystem) all take.
func singleLinkFileSystem(root *os.Root, f *os.File, name string) error {
	_, err := singleLinkFileSystemNamed(root, f, name)
	return err
}

// singleLinkFileSystemNamed is singleLinkFileSystem that also names the file
// system it asked about, empty where it could not be asked.
func singleLinkFileSystemNamed(root *os.Root, f *os.File, name string) (string, error) {
	fileSystem, err := fileSystemOf(f)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrFileSystemUnknown, cannotConfirm(err))
	}
	if !singleLinkFileSystemAllowed(runtime.GOOS, fileSystem) {
		return fileSystem, &UnsupportedFileSystemError{
			Path:       filepath.Join(root.Name(), filepath.FromSlash(name)),
			FileSystem: fileSystem,
			Platform:   runtime.GOOS,
		}
	}
	return fileSystem, nil
}

// probeDirectory asks the decision above of the directory root itself.
func probeDirectory(root *os.Root) (string, error) {
	d, err := root.Open(".")
	if err != nil {
		return "", fmt.Errorf("%w: opening %s: %w", ErrFileSystemUnknown, QuotePath(root.Name()), err)
	}
	defer func() { _ = d.Close() }()
	return singleLinkFileSystemNamed(root, d, ".")
}

// errNoChangeTime is a stat that carries no change time, so the name's lookup
// cannot be bracketed (see unchangedAcross). It fails the read closed, as
// unsupported, rather than sending it round until it is reported unstable.
var errNoChangeTime = fmt.Errorf("a stat carried no change time, so the name's lookup cannot be confirmed as one observation: %w", ErrCannotConfirmSingleLink)

// unchangedAcross reports whether the file's status did not change between the
// handle's stat taken before the name was looked up (before), the lookup's own
// stat (named) and the handle's stat taken after the count (after). Every link
// and every unlink of any of the file's names sets its change time, so equal
// change times mean its link count did not move from before the lookup found
// the name to after its count was read, and the lookup's identity and count are
// one observation even where the lookup and the read of its attributes are two
// moments (see confirmNamed). A stat that carries no change time is
// errNoChangeTime.
func unchangedAcross(before, named, after fs.FileInfo) (bool, error) {
	b, okBefore := before.Sys().(*syscall.Stat_t)
	n, okNamed := named.Sys().(*syscall.Stat_t)
	a, okAfter := after.Sys().(*syscall.Stat_t)
	if !okBefore || !okNamed || !okAfter {
		return false, errNoChangeTime
	}
	return sameChangeTime(b, n) && sameChangeTime(n, a), nil
}

// StubFileSystemForTest makes every single-link decision in this process, read,
// publish and probe, see the file system named name until the test ends (or
// restore is called, which may be called any number of times). It exists so a
// test in another package (the artifact store, lessons, doctor) can drive a
// real refused write or read end to end on a host whose file system is
// allowed. It cannot make a refused file system read as allowed, whoever calls
// it: it panics outside go test (testing.Testing) and when name is a file
// system the decision allows on this platform. Stubs nest: each restores the
// question it replaced, so nested stubs restore last in, first out, which is
// also the order t.Cleanup runs them in. It is not safe to use from parallel
// tests.
func StubFileSystemForTest(t testing.TB, name string) (restore func()) {
	t.Helper()
	if !testing.Testing() {
		panic("treefile: StubFileSystemForTest called outside go test")
	}
	if singleLinkFileSystemAllowed(runtime.GOOS, name) {
		panic(fmt.Sprintf("treefile: StubFileSystemForTest stubs only a refused file system, and %q is allowed on %s", name, runtime.GOOS))
	}
	saved := fileSystemOf
	fileSystemOf = func(*os.File) (string, error) { return name, nil }
	var once sync.Once
	restore = func() { once.Do(func() { fileSystemOf = saved }) }
	t.Cleanup(restore)
	return restore
}
