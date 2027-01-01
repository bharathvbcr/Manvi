//go:build windows

package treefile

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// rootOf opens anchor as a root for the test.
func rootOf(t *testing.T, anchor string) *os.Root {
	t.Helper()
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// withHandle runs fn on the Windows handle of the file or directory at path.
func withHandle(t *testing.T, path string, fn func(windows.Handle)) {
	t.Helper()
	f, err := os.Open(path) // #nosec G304 -- a path under this test's own t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	raw, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(func(fd uintptr) { fn(windows.Handle(fd)) }); err != nil {
		t.Fatal(err)
	}
}

// The offsets linkList reads are checked against the file system itself: a file
// with one name has that name's parent as the directory's FILE_ID_INFO ID, its
// name where the layout puts it, and a second name is counted.
func TestTheLinkListLayoutMatchesTheFileSystem(t *testing.T) {
	anchor, outside := tree(t)
	sub := filepath.Join(anchor, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(sub, "entry")
	if err := os.WriteFile(entry, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	var dir fileID
	withHandle(t, sub, func(h windows.Handle) {
		var err error
		if dir, err = handleFileID(h); err != nil {
			t.Fatal(err)
		}
	})
	withHandle(t, entry, func(h windows.Handle) {
		file, err := handleFileID(h)
		if err != nil {
			t.Fatal(err)
		}
		if file.volume != dir.volume {
			t.Errorf("file volume %x, directory volume %x", file.volume, dir.volume)
		}
		d, err := directoryFacts(rootOf(t, anchor), "sub")
		if err != nil {
			t.Fatal(err)
		}
		facts, serial, err := fileVolume(h)
		if err != nil {
			t.Fatal(err)
		}
		policy, err := policyFor(facts, d.local, d.localErr)
		t.Logf("the file's volume: %+v, serial %d; the directory: local %v (%v), serial %d; link policy %d (%v)",
			facts, serial, d.local, d.localErr, d.serial, policy, err)
		if !d.local || d.localErr != nil || !facts.hardLinks || serial != d.serial || d.id.volume != file.volume {
			t.Errorf("the runner's temporary directory and its file do not read as one local volume with hard links")
		}
		var ignored windows.IO_STATUS_BLOCK
		probe := make([]uint64, linksBufferWords)
		probeBuf := unsafe.Slice((*byte)(unsafe.Pointer(&probe[0])), linksBufferBytes) // #nosec G103 -- a byte view of probe, which outlives the call
		t.Logf("class %d asked directly: %v", linksFullID.class,
			windows.NtQueryInformationFile(h, &ignored, &probeBuf[0], linksBufferBytes, linksFullID.class))
		n, parent, layout, overflow, err := queryLinks(h, policyFullIDThen64)
		if err != nil || n != 1 || overflow || parent != dir.id {
			t.Fatalf("queryLinks = %d, %x, class %d, %v, %v; want one name whose parent is %x", n, parent, layout.class, overflow, err, dir.id)
		}
		t.Logf("the file system answered class %d; the directory's ID is %x", layout.class, dir.id)

		// The name sits at layout.nameOffset, its length at layout.nameLengthOffset.
		words := make([]uint64, linksBufferWords)
		buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), linksBufferBytes) // #nosec G103 -- a byte view of words, which outlives the call
		var iosb windows.IO_STATUS_BLOCK
		if err := windows.NtQueryInformationFile(h, &iosb, &buf[0], linksBufferBytes, layout.class); err != nil {
			t.Fatal(err)
		}
		e := buf[linksHeaderSize:]
		length := uint64(binary.LittleEndian.Uint32(e[layout.nameLengthOffset:]))
		decode := func(units uint64) string {
			if layout.nameOffset+2*units > uint64(len(e)) {
				return ""
			}
			u := make([]uint16, units)
			for i := range units {
				u[i] = binary.LittleEndian.Uint16(e[layout.nameOffset+2*i:])
			}
			return string(utf16.Decode(u))
		}
		switch {
		case decode(length) == "entry":
			t.Logf("FileNameLength %d is in characters", length)
		case decode(length/2) == "entry":
			t.Logf("FileNameLength %d is in bytes", length)
		default:
			t.Fatalf("no name \"entry\" at offset %d with length %d: %q / %q", layout.nameOffset, length, decode(length), decode(length/2))
		}
	})

	if err := os.Link(entry, filepath.Join(outside, "second")); err != nil {
		t.Fatal(err)
	}
	withHandle(t, entry, func(h windows.Handle) {
		if n, _, _, _, err := queryLinks(h, policyFullIDThen64); err != nil || n != 2 {
			t.Fatalf("queryLinks after a second link = %d, %v; want 2", n, err)
		}
	})
}

// A file with more names than the answer buffer holds is reached through
// STATUS_BUFFER_OVERFLOW and counted as more than one, and a SingleLink read of it
// is refused.
func TestALinkListThatDoesNotFitIsMoreThanOneName(t *testing.T) {
	anchor, _ := tree(t)
	entry := filepath.Join(anchor, "entry")
	if err := os.WriteFile(entry, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Each name of 240 characters takes at least 20+480 bytes, so 12 of them
	// overflow 4 KiB in either class.
	for i := range 12 {
		name := strings.Repeat(string(rune('a'+i)), 240)
		if err := os.Link(entry, filepath.Join(anchor, name)); err != nil {
			t.Fatalf("linking name %d: %v", i, err)
		}
	}
	withHandle(t, entry, func(h windows.Handle) {
		n, _, layout, overflow, err := queryLinks(h, policyFullIDThen64)
		if err != nil || !overflow || n < 2 {
			t.Fatalf("queryLinks = %d, class %d, overflow %v, %v; want an overflow counted as at least two", n, layout.class, overflow, err)
		}
	})
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("read %q, %v; want a refusal", data, err)
	}
}

// A file whose one name is in another directory than the one the name was looked
// up in is not the name, even with one link: countNameLinks says so with
// errNotThisName, which confirmNamed turns into a retry.
func TestAFileWhoseOneNameIsInAnotherDirectoryIsNotTheName(t *testing.T) {
	anchor, _ := tree(t)
	for _, d := range []string{"here", "there"} {
		if err := os.Mkdir(filepath.Join(anchor, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(anchor, "there", "entry"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Join("there", "entry"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if n, known, err := countNameLinks(root, f, nil, "there/entry"); err != nil || !known || n != 1 {
		t.Fatalf("the name's own directory: countNameLinks = %d, %v, %v; want one link", n, known, err)
	}
	if n, known, err := countNameLinks(root, f, nil, "here/entry"); !errors.Is(err, errNotThisName) {
		t.Fatalf("another directory: countNameLinks = %d, %v, %v; want errNotThisName", n, known, err)
	}
}

// A junction in the tree is never a directory: no read goes through one, by any
// entry point. treefile's containment rests on os.Root refusing a link whose
// target is absolute, as every junction's (and mount point's) is, and on Child
// refusing an entry Lstat does not call a directory; this runs both on Windows
// rather than reading them from Go's source. The junction points at a directory
// on the same volume, outside the tree, holding an ordinary single-link file.
// mklink /J needs no administrator.
func TestAJunctionInTheTreeIsNeverADirectory(t *testing.T) {
	anchor, outside := tree(t)
	target := filepath.Join(outside, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "entry"), []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(anchor, "j")
	out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", junction, target).CombinedOutput() // #nosec G204 -- cmd's own mklink, on paths under this test's t.TempDir
	if err != nil {
		t.Skipf("creating a junction failed, so there is nothing to test: %v: %s", err, out)
	}
	if info, err := os.Lstat(junction); err != nil || info.IsDir() {
		t.Fatalf("Lstat of the junction = %v, %v; want an entry that is not a directory", info, err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	for _, single := range []bool{true, false} {
		opts := ReadOptions{Limit: 1 << 10, SingleLink: single}
		data, err := ReadFile(root, "j/entry", opts)
		if err == nil || data != nil || !errors.Is(err, ErrRefused) {
			t.Errorf("ReadFile(j/entry, SingleLink %v) = %q, %v; want a refusal", single, data, err)
		} else {
			t.Logf("ReadFile(j/entry, SingleLink %v): %v", single, err)
		}
		if err := Check(root, "j/entry", opts); err == nil || !errors.Is(err, ErrRefused) {
			t.Errorf("Check(j/entry, SingleLink %v) = %v; want a refusal", single, err)
		}
	}
	if child, err := Child(root, "j", 0); err == nil {
		_ = child.Close()
		t.Errorf("Child opened the junction as a directory")
	} else if !errors.Is(err, ErrRefused) {
		t.Errorf("Child(j) = %v; want a refusal", err)
	}
	if f, err := root.Open(filepath.Join("j", "entry")); err == nil {
		_ = f.Close()
		t.Errorf("os.Root followed the junction out of the tree")
	} else {
		t.Logf("os.Root.Open(j\\entry): %v", err)
	}
}

// The directory in a failed lookup is a name in the tree, whose spelling is the
// repository's, so it is quoted as every such name is: slash-separated, with %q.
func TestDirectoryFactsQuotesTheDirectoryAsANameInTheTree(t *testing.T) {
	anchor, _ := tree(t)
	_, err := directoryFacts(rootOf(t, anchor), "missing\\a\u202eb")
	if err == nil || !strings.Contains(err.Error(), `"missing/a\u202eb"`) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("directoryFacts = %v; want the directory quoted as a name in the tree, and not an absence", err)
	}
}
