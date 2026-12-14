package treefile

import (
	"errors"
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

// A publish by link leaves its stage behind until the end. If the name has landed
// and the stage then cannot be removed, the write took effect: it must not read
// as a plain failure, or a caller retries a write that is already there.
func TestAFailedStageRemovalAfterTheLinkLandedStillReportsAPublishedWrite(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	// Between the link and the removal, the stage is swapped for a directory that
	// has something in it, which Remove refuses on every platform.
	breakStage := func(dir *os.Root) error {
		d, err := dir.Open(".")
		if err != nil {
			return err
		}
		names, err := d.Readdirnames(-1)
		_ = d.Close()
		if err != nil {
			return err
		}
		for _, n := range names {
			if strings.HasPrefix(n, ".entry.") && strings.HasSuffix(n, ".tmp") {
				if err := dir.Remove(n); err != nil {
					return err
				}
				if err := dir.Mkdir(n, 0o750); err != nil {
					return err
				}
				f, err := dir.Create(filepath.Join(n, "held"))
				if err != nil {
					return err
				}
				return f.Close()
			}
		}
		return errors.New("no stage to break")
	}
	// The link fallback, which leaves the stage behind to be removed; where the OS
	// has the atomic rename there is no stage to fail to remove.
	saved := noReplaceRename
	defer func() { noReplaceRename = saved }()
	noReplaceRename = func(dir *os.Root, stage, name string) error {
		if err := dir.Link(stage, name); err != nil {
			return err
		}
		return breakStage(dir) // the link landed; now the stage cannot be removed
	}
	err = Publish(root, "entry", []byte("payload"), PublishOptions{})
	if err == nil {
		t.Fatal("a stage that could not be removed was not reported at all")
	}
	if !errors.Is(err, ErrPublishedUnsynced) {
		t.Fatalf("the write took effect but reads as a failure: %v", err)
	}
	got, rerr := os.ReadFile(filepath.Join(anchor, "entry")) // #nosec G304 -- a path under this test's own t.TempDir
	if rerr != nil || string(got) != "payload" {
		t.Fatalf("the name did not land: %q, %v", got, rerr)
	}
}

// A regular file that keeps being replaced while it is opened is a race. It was
// reported as a dangling symbolic link, which it is not.
func TestARegularFileThatKeepsBeingReplacedIsNotCalledADanglingLink(t *testing.T) {
	err := unstableOpenError("f")
	if strings.Contains(err.Error(), "dangling") || errors.Is(err, ErrRefused) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a race is reported as a refusal or an absence: %v", err)
	}
	if !errors.Is(err, ErrUnstable) {
		t.Fatalf("the race has no name: %v", err)
	}

	// And on a real tree: whatever a reader of a file that is only ever a
	// regular file is told, it is never that the name is a link.
	anchor, _ := tree(t)
	path := filepath.Join(anchor, "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, rerr := Open(anchor)
	if rerr != nil {
		t.Fatal(rerr)
	}
	defer func() { _ = root.Close() }()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			tmp := filepath.Join(anchor, "tmp")
			if os.WriteFile(tmp, []byte("y"), 0o600) == nil {
				_ = os.Rename(tmp, path)
			}
		}
	}()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := ReadFile(root, "f", ReadOptions{Limit: 10}); err != nil &&
			(errors.Is(err, ErrRefused) || strings.Contains(err.Error(), "dangling")) {
			close(stop)
			<-done
			t.Fatalf("a regular file that is only ever replaced is reported as a link: %v", err)
		}
	}
	close(stop)
	<-done
}

// A permission failure and an exhausted descriptor table are the host's, not the
// entry's, and are not refusals.
func TestOpenFailuresThatAreTheHostsAreNotRefusals(t *testing.T) {
	for name, cause := range map[string]error{
		"EACCES": &fs.PathError{Op: "openat", Path: "f", Err: syscall.EACCES},
		"EMFILE": &fs.PathError{Op: "openat", Path: "f", Err: syscall.EMFILE},
		"ENFILE": &fs.PathError{Op: "openat", Path: "f", Err: syscall.ENFILE},
	} {
		err := openFailure("f", cause)
		if errors.Is(err, ErrRefused) {
			t.Errorf("%s was classed as a refusal: %v", name, err)
		}
		if !errors.Is(err, cause) {
			t.Errorf("%s lost its cause: %v", name, err)
		}
	}
	if err := openFailure("f", &fs.PathError{Op: "openat", Path: "f", Err: syscall.ELOOP}); !errors.Is(err, ErrRefused) {
		t.Errorf("a link met on the way is a refusal, got %v", err)
	}
}

func TestAnUnreadableFileIsNotRefusedAsHostile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	anchor, _ := tree(t)
	path := filepath.Join(anchor, "secret")
	if err := os.WriteFile(path, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	_, err = ReadFile(root, "secret", ReadOptions{Limit: 10})
	if err == nil {
		t.Skip("this platform reads a mode 000 file")
	}
	if errors.Is(err, ErrRefused) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("a permission failure is reported as %v", err)
	}
}

// Where the OS has an atomic no-replace rename a published entry never has a
// second name, however slow the directory sync: there is no window to read it in.
func TestAPublishNeverLeavesTheEntryWithASecondLink(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := noReplaceRename(root, "absent", "alsoabsent"); errors.Is(err, errNoAtomicRename) {
		t.Skip("this platform has no atomic no-replace rename")
	}
	var seen error
	err = Publish(root, "entry", []byte("payload"), PublishOptions{SyncDir: func(*os.Root) error {
		time.Sleep(50 * time.Millisecond)
		_, seen = ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
		return nil
	}})
	if err != nil || seen != nil {
		t.Fatalf("publish %v; a read during the slow sync: %v", err, seen)
	}
	if err := Publish(root, "entry", []byte("again"), PublishOptions{}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("publishing over an existing name = %v, want fs.ErrExist", err)
	}
}

// The link fallback removes its stage before the directory sync, so a slow sync
// is no window in which the entry has two names, and a hard link to a file outside
// the tree is refused with or without a stage-shaped name beside it.
func TestTheLinkFallbackRemovesItsStageBeforeTheSlowSync(t *testing.T) {
	anchor, outside := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	saved := noReplaceRename
	defer func() { noReplaceRename = saved }()
	noReplaceRename = func(*os.Root, string, string) error { return errNoAtomicRename }

	var during error
	err = Publish(root, "entry", []byte("payload"), PublishOptions{SyncDir: func(*os.Root) error {
		time.Sleep(60 * time.Millisecond) // a slow fsync, far over any fixed window
		_, during = ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
		return nil
	}})
	if err != nil || during != nil {
		t.Fatalf("publish %v; a read through its own stage: %v", err, during)
	}

	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(anchor, "planted")
	if err := os.Link(secret, planted); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	if _, err := ReadFile(root, "planted", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("a hard link to a file outside the tree was read: %v", err)
	}
	// The same link with a stage-shaped name beside it is three links, not a publish.
	if err := os.Link(secret, filepath.Join(anchor, ".planted.0123456789abcdef.tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(root, "planted", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("a planted stage-shaped name excused a link to a file outside the tree: %v", err)
	}
	// And a two-link file whose second name is not a stage sibling is refused.
	if err := os.WriteFile(filepath.Join(anchor, "two"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(anchor, "two"), filepath.Join(anchor, "other-name")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(root, "two", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("a second link that is not a stage sibling was accepted: %v", err)
	}
}

// A link count of two is refused outright on every build, even with a sibling named like a stage
// that is the very same file: that pairing is what a hard link to a file outside
// the tree plus a planted stage-named link looks like.
func TestACountOfTwoIsRefusedEvenWithAStageNamedSibling(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := os.WriteFile(filepath.Join(anchor, "entry"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(anchor, "entry"), filepath.Join(anchor, ".entry.0123456789abcdef.tmp")); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	if _, err := ReadFile(root, "entry", ReadOptions{Limit: 10, SingleLink: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("a count of two with a stage-named sibling was accepted: %v", err)
	}
}

// The attack on a stage-sibling exemption: an entry that is a hard link to a file
// outside the tree, read while a stage-named sibling is linked and unlinked in a
// loop. Not one read may return the outside file, whatever the interleaving.
func TestAHardLinkToAnOutsideFileIsNeverReadWhileAStageNamedLinkFlickers(t *testing.T) {
	anchor, outside := tree(t)
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(anchor, "entry")
	if err := os.Link(secret, entry); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		stage := filepath.Join(anchor, ".entry.0123456789abcdef.tmp")
		for {
			select {
			case <-stop:
				return
			default:
			}
			if os.Link(secret, stage) == nil {
				_ = os.Remove(stage)
			}
		}
	}()
	leaks, reads := 0, 0
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		reads++
		if got, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); err == nil {
			leaks++
			_ = got
		}
	}
	close(stop)
	<-done
	if leaks != 0 {
		t.Fatalf("%d of %d reads returned a file that is hard-linked outside the tree", leaks, reads)
	}
}

// The attack on a recount: the reader has counted two links (the outside file and
// the in-tree name) and the attacker then unlinks the in-tree name, so that any
// later count would read one while the handle is still the outside file. The
// decision is made on the count the handle had when it was checked, so it is refused
// however the name is churned afterwards. (A name that is gone before the count is
// read leaves a file with one link, which no count can tell from any other; that is
// not something a reader of one handle can close.)
func TestAHandleCountedWithTwoLinksIsRefusedWhateverHappensToTheNameAfter(t *testing.T) {
	anchor, outside := tree(t)
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(anchor, "entry")
	if err := os.Link(secret, entry); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	saved := afterLinkCount
	defer func() { afterLinkCount = saved }()
	afterLinkCount = func() { _ = os.Remove(entry) }
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if err == nil || !errors.Is(err, ErrRefused) {
		t.Fatalf("a handle counted with two links was read (%q, %v) after its in-tree name was unlinked", data, err)
	}
}

// The name must still be the file that was opened. If the attacker unlinks the
// in-tree name of a file linked outside the tree, the handle has one link, so the
// count cannot refuse it; the name, now gone or someone else's, can.
func TestAnOutsideFileIsNeverReadWhileTheInTreeNameIsChurned(t *testing.T) {
	anchor, outside := tree(t)
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(anchor, "entry")
	if err := os.Link(secret, entry); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Remove(entry)
			_ = os.Link(secret, entry)
		}
	}()
	leaks, reads := 0, 0
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		reads++
		if data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); err == nil && string(data) == "outside data" {
			leaks++
		}
	}
	close(stop)
	<-done
	if leaks != 0 {
		t.Fatalf("%d of %d reads returned the outside file while its in-tree name was unlinked and relinked", leaks, reads)
	}
	t.Logf("0 of %d reads returned the outside file", reads)
}

// A name replaced by an unrelated regular file after the handle was opened and
// counted: the handle is not what the name says. A replacement that happens once is
// a publish and the read retries and returns the new file; one that happens on every
// attempt is refused as unstable, and the old file's bytes are never returned.
func TestANameReplacedAfterTheOpenIsNotReadAsTheOldFile(t *testing.T) {
	anchor, _ := tree(t)
	entry := filepath.Join(anchor, "entry")
	if err := os.WriteFile(entry, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	saved := afterLinkCount
	defer func() { afterLinkCount = saved }()
	replace := func() {
		_ = os.Remove(entry)
		_ = os.WriteFile(entry, []byte("new"), 0o600)
	}

	calls := 0
	afterLinkCount = func() {
		if calls++; calls == 1 {
			replace()
		}
	}
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if err != nil || string(data) != "new" {
		t.Fatalf("a read racing one replace = %q, %v; want the new file", data, err)
	}

	afterLinkCount = replace
	data, err = ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if !errors.Is(err, ErrUnstable) || string(data) == "old" {
		t.Fatalf("a name replaced on every attempt = %q, %v; want ErrUnstable", data, err)
	}

	afterLinkCount = func() { _ = os.Remove(entry) }
	if _, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a name unlinked after the open = %v; want it reported as gone", err)
	}
}

// The reviewer's shape: the attacker unlinks the in-tree name before the reader
// counts and relinks it before the reader looks the name up, holding it unlinked for
// a moment, over and over. The handle's count (one) and the name's identity (the
// same inode) then agree, so only the count the lookup itself reports (two) refuses
// it.
func TestAnOutsideFileIsNeverReadWhenTheNameIsUnlinkedBeforeTheCountAndRelinkedBeforeTheLookup(t *testing.T) {
	anchor, outside := tree(t)
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(anchor, "entry")
	if err := os.Link(secret, entry); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Remove(entry)
			time.Sleep(200 * time.Microsecond)
			_ = os.Link(secret, entry)
			time.Sleep(50 * time.Microsecond)
		}
	}()
	leaks, reads := 0, 0
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		reads++
		if data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); err == nil && string(data) == "outside data" {
			leaks++
		}
	}
	close(stop)
	<-done
	if leaks != 0 {
		t.Fatalf("%d of %d reads returned the outside file", leaks, reads)
	}
}

// With the name's own count reported in the lookup, a name that is the same file
// with a second link is refused even if the handle's count was read as one.
func TestTheLookupsOwnLinkCountRefusesWhatTheHandlesCountMissed(t *testing.T) {
	anchor, outside := tree(t)
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(anchor, "entry")
	if err := os.Link(secret, entry); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	// The in-tree name is unlinked just before the handle is counted, and put back
	// just after, which is the one moment the handle reads one.
	saved := beforeLinkCount
	defer func() { beforeLinkCount = saved }()
	beforeLinkCount = func() { _ = os.Remove(entry) }
	afterSaved := afterLinkCount
	defer func() { afterLinkCount = afterSaved }()
	afterLinkCount = func() { _ = os.Link(secret, entry) }
	if data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); err == nil {
		t.Fatalf("read %q although the name had two links at the lookup", data)
	}
}

// hook installs fn as the hook the variable at p names, restoring it when the
// test ends.
func hook(t *testing.T, p *func(), fn func()) {
	t.Helper()
	saved := *p
	t.Cleanup(func() { *p = saved })
	*p = fn
}

// once is a hook that runs step on its first call only and reports step's error,
// so an interleaving that did not happen fails the test instead of passing it.
func once(t *testing.T, what string, step func() error) func() {
	done := false
	return func() {
		if done {
			return
		}
		done = true
		if err := step(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// onceLogged is once that also appends what to ran when its step runs, so a test
// can tell which steps of an interleaving happened.
func onceLogged(t *testing.T, ran *[]string, what string, step func() error) func() {
	return once(t, what, func() error {
		*ran = append(*ran, what)
		return step()
	})
}

// outsideEntry is a tree whose name rel (one or two segments) is a hard link to a
// file outside it.
func outsideEntry(t *testing.T, rel string) (root *os.Root, entry, secret string) {
	t.Helper()
	anchor, outside := tree(t)
	secret = filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry = filepath.Join(anchor, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, entry); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, entry, secret
}

// The Windows CI leak, injected rather than raced. The in-tree name is unlinked
// before the handle is counted (one link), relinked before the name is looked up
// (the same file), and unlinked again after the lookup. A reader that takes the
// name's identity from the lookup and its count from anything later sees "one link,
// still this name" for a file whose other name is outside the tree.
//
// All three steps must run on every platform. On unix the lookup's own stat
// counts two links, so the read is refused; this test passed on unix before the
// fix too, because unix never took the recount, and it is here to hold that. On
// Windows it exercises the Windows confirmation: the handle's count reads one
// after the first unlink (so the third step is reached), and the file's own list
// of names, read after the third step, still shows two, so the read is refused
// with two links. NTFS on the windows-latest runner did exactly that (verify run
// 47188571251: all three steps ran, refused with 2 hard links), consistent with
// the unlinked name the handle was opened through staying in the list while that
// handle is open. A file system whose list drops it at once would show one name
// outside the tree instead (errNotThisName), and the retried read would find the
// name gone or unstable; both outcomes are accepted, and logged.
// errNotThisName itself is reached directly by
// TestAFileWhoseOneNameIsInAnotherDirectoryIsNotTheName.
func TestAnOutsideFileIsNeverReadWhenTheNameIsUnlinkedAgainAfterTheLookup(t *testing.T) {
	for _, rel := range []string{"entry", "sub/entry"} {
		t.Run(strings.ReplaceAll(rel, "/", "_"), func(t *testing.T) {
			root, entry, secret := outsideEntry(t, rel)
			var ran []string
			hook(t, &beforeLinkCount, onceLogged(t, &ran, "unlink before the count", func() error { return os.Remove(entry) }))
			hook(t, &afterLinkCount, onceLogged(t, &ran, "relink before the lookup", func() error { return os.Link(secret, entry) }))
			hook(t, &afterNameLookup, onceLogged(t, &ran, "unlink after the lookup", func() error { return os.Remove(entry) }))
			data, err := ReadFile(root, rel, ReadOptions{Limit: 1 << 10, SingleLink: true})
			if string(data) == "outside data" {
				t.Fatalf("read %q, %v: the outside file was read through a name unlinked after its lookup", data, err)
			}
			all := []string{"unlink before the count", "relink before the lookup", "unlink after the lookup"}
			if !slices.Equal(ran, all) {
				t.Fatalf("steps that ran: %q; want all three, in order", ran)
			}
			if runtime.GOOS == "windows" {
				t.Logf("steps that ran: %q; outcome on this file system: %v", ran, err)
				if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrUnstable) && !errors.Is(err, ErrRefused) {
					t.Fatalf("read %q, %v: want the name refused, reported gone or unstable", data, err)
				}
				return
			}
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("read %q, %v: want a refusal of the two links the lookup counted", data, err)
			}
		})
	}
}

// The same interleaving where the lookup reports no count, which is what every
// platform without one does: the handle must not be counted again in its place,
// because that count comes from a moment the name was not looked at. Before the
// fix the name was also relinked after the read, so that a check of identity
// alone passed there too; now the read fails closed before it.
func TestWithoutACountFromTheLookupTheReadFailsClosedRatherThanRecountingTheHandle(t *testing.T) {
	root, entry, secret := outsideEntry(t, "entry")
	saved := nameLinkCount
	t.Cleanup(func() { nameLinkCount = saved })
	nameLinkCount = func(*os.Root, *os.File, fs.FileInfo, string) (uint64, bool, error) { return 0, false, nil }
	var ran []string
	hook(t, &beforeLinkCount, onceLogged(t, &ran, "unlink before the count", func() error { return os.Remove(entry) }))
	hook(t, &afterLinkCount, onceLogged(t, &ran, "relink before the lookup", func() error { return os.Link(secret, entry) }))
	hook(t, &afterNameLookup, onceLogged(t, &ran, "unlink after the lookup", func() error { return os.Remove(entry) }))
	hook(t, &afterRead, onceLogged(t, &ran, "relink after the read", func() error { return os.Link(secret, entry) }))
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if !errors.Is(err, errors.ErrUnsupported) || data != nil {
		t.Fatalf("read %q, %v (steps that ran: %q): with no count from the lookup the read must fail closed as unsupported", data, err, ran)
	}
	// It failed closed at the count, after the lookup, so the read and the relink
	// after it never happened.
	if want := []string{"unlink before the count", "relink before the lookup", "unlink after the lookup"}; !slices.Equal(ran, want) {
		t.Fatalf("steps that ran: %q; want %q", ran, want)
	}
}

// After the read the name is looked at again, and its count is read through the name:
// the same file under the same name with a second link is not a single-link file,
// whenever the link appeared.
func TestAFileGivenASecondLinkDuringTheReadIsRefused(t *testing.T) {
	anchor, outside := tree(t)
	entry := filepath.Join(anchor, "entry")
	if err := os.WriteFile(entry, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(outside, "probe")
	if err := os.Link(entry, probe); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	hook(t, &afterRead, once(t, "linking outside during the read", func() error {
		return os.Link(entry, filepath.Join(outside, "copy"))
	}))
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if !errors.Is(err, ErrRefused) || data != nil {
		t.Fatalf("read %q, %v: a file with a second link when the read finished was not refused", data, err)
	}
}

// After the read the name must still be the file that was read. A name unlinked
// during the read is gone; one replaced once is read again and the new file
// returned; one replaced on every attempt is unstable. The old bytes are never
// returned as the name's.
func TestANameChangedDuringTheReadIsNotReturnedAsTheOldFile(t *testing.T) {
	anchor, _ := tree(t)
	entry := filepath.Join(anchor, "entry")
	if err := os.WriteFile(entry, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	opts := ReadOptions{Limit: 1 << 10, SingleLink: true}
	replace := func(with string) func() error {
		return func() error {
			return errors.Join(os.Remove(entry), os.WriteFile(entry, []byte(with), 0o600))
		}
	}

	hook(t, &afterRead, once(t, "replacing the name during the read", replace("new")))
	if data, err := ReadFile(root, "entry", opts); err != nil || string(data) != "new" {
		t.Fatalf("a read whose name was replaced once during it = %q, %v; want the new file", data, err)
	}

	afterRead = func() {
		if err := replace("again")(); err != nil {
			t.Errorf("replacing the name during the read: %v", err)
		}
	}
	if data, err := ReadFile(root, "entry", opts); !errors.Is(err, ErrUnstable) || data != nil {
		t.Fatalf("a name replaced during every read = %q, %v; want ErrUnstable", data, err)
	}

	afterRead = once(t, "unlinking the name during the read", func() error { return os.Remove(entry) })
	if data, err := ReadFile(root, "entry", opts); !errors.Is(err, fs.ErrNotExist) || data != nil {
		t.Fatalf("a name unlinked during the read = %q, %v; want it reported as gone", data, err)
	}
}

// A single-link file in a subdirectory is read: the directory its one name is in
// is the subdirectory the name was looked up in, not the root.
func TestASingleLinkFileInASubdirectoryIsRead(t *testing.T) {
	anchor, _ := tree(t)
	if err := os.Mkdir(filepath.Join(anchor, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(anchor, "sub", "entry"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if data, err := ReadFile(root, "sub/entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); err != nil || string(data) != "inside" {
		t.Fatalf("read %q, %v; want the in-tree file", data, err)
	}
}

// The name is unlinked and a new file written under it between the lookup and the
// count, so the count is asked about a file that has just lost its only name: the
// answer must be that the name has moved on (a retry that reads the new file),
// never an error about the volume. On Windows that file has no path left to ask
// about, which is why the volume is learned through the directory (artifacts'
// TestAGetRacingAnUpdateIsNeverRefused failed with ErrLinkListUnsupported when it
// was learned through the file, verify run 47195565753). On darwin the lookup's
// count is the one taken with it, so the read goes ahead and the check after the
// read sees the new file.
func TestANameReplacedBetweenTheLookupAndTheCountIsReadAgain(t *testing.T) {
	anchor, _ := tree(t)
	entry := filepath.Join(anchor, "entry")
	if err := os.WriteFile(entry, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	// events is every lookup that matched the handle and every completed read, in
	// order; the first lookup also replaces the name.
	var events []string
	replace := once(t, "replace after the lookup", func() error {
		return errors.Join(os.Remove(entry), os.WriteFile(entry, []byte("new"), 0o600))
	})
	hook(t, &afterNameLookup, func() { events = append(events, "lookup"); replace() })
	hook(t, &afterRead, func() { events = append(events, "read") })
	data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
	if err != nil || string(data) != "new" {
		t.Fatalf("read %q, %v (events: %q); want the new file", data, err, events)
	}
	if len(events) < 2 || events[0] != "lookup" {
		t.Fatalf("events: %q; want the replacing lookup first", events)
	}
	// A read of the old file right after the replacing lookup means the check
	// before the read let it through (the count came with the lookup, on darwin)
	// and the check after the read sent it round; a second lookup first means the
	// check before the read did (the name list on Windows, handleStillNamed on
	// linux).
	if events[1] == "read" {
		t.Logf("sent round by the check after the read (events: %q)", events)
	} else {
		t.Logf("sent round by the check before the read (events: %q)", events)
	}
}

// When safefile.OpenNoFollow returns fs.ErrNotExist and the fallback Lstat
// returns a non-absence error, openRegular must not join fs.ErrNotExist into
// the result: refusals (ENOTDIR, ELOOP) match ErrRefused alone, host errors
// (EACCES, EIO) match neither ErrRefused nor fs.ErrNotExist, and genuine
// absence still returns fs.ErrNotExist.
func TestOpenRegularLstatFallbackErrorsNeverMatchErrNotExist(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	saved := lookupName
	t.Cleanup(func() { lookupName = saved })

	refusalCases := []struct {
		name  string
		errno syscall.Errno
	}{
		{name: "ENOTDIR", errno: syscall.ENOTDIR},
		{name: "ELOOP", errno: syscall.ELOOP},
	}
	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			lookupName = func(_ *os.Root, name string) (fs.FileInfo, error) {
				return nil, &fs.PathError{Op: "lstat", Path: name, Err: tc.errno}
			}
			_, err := ReadFile(root, "absent", ReadOptions{Limit: 16})
			if runtime.GOOS == "windows" && errors.Is(tc.errno, fs.ErrNotExist) {
				// Windows has no ENOTDIR of its own: syscall defines it as
				// ERROR_PATH_NOT_FOUND, the code Windows gives for a path
				// whose parent is missing, so this errno there is an absence
				// and must be reported as one, not refused.
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s (ERROR_PATH_NOT_FOUND) fallback = %v; want fs.ErrNotExist", tc.name, err)
				}
				if errors.Is(err, ErrRefused) {
					t.Fatalf("%s (ERROR_PATH_NOT_FOUND) fallback = %v; must not match ErrRefused", tc.name, err)
				}
				return
			}
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("%s fallback = %v; want ErrRefused", tc.name, err)
			}
			if !errors.Is(err, tc.errno) {
				t.Fatalf("%s fallback = %v; want cause %v", tc.name, err, tc.errno)
			}
			if errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s fallback = %v; must not match fs.ErrNotExist", tc.name, err)
			}
		})
	}

	hostCases := []struct {
		name  string
		errno syscall.Errno
		want  error
	}{
		{name: "EACCES", errno: syscall.EACCES, want: fs.ErrPermission},
		{name: "EIO", errno: syscall.EIO, want: syscall.EIO},
	}
	for _, tc := range hostCases {
		t.Run(tc.name, func(t *testing.T) {
			lookupName = func(_ *os.Root, name string) (fs.FileInfo, error) {
				return nil, &fs.PathError{Op: "lstat", Path: name, Err: tc.errno}
			}
			_, err := ReadFile(root, "absent", ReadOptions{Limit: 16})
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s fallback = %v; want %v", tc.name, err, tc.want)
			}
			if errors.Is(err, ErrRefused) {
				t.Fatalf("%s fallback = %v; must not match ErrRefused", tc.name, err)
			}
			if errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s fallback = %v; must not match fs.ErrNotExist", tc.name, err)
			}
		})
	}

	t.Run("Absent", func(t *testing.T) {
		lookupName = saved
		_, err := ReadFile(root, "absent", ReadOptions{Limit: 16})
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("absent file = %v; want fs.ErrNotExist", err)
		}
		if errors.Is(err, ErrRefused) {
			t.Fatalf("absent file = %v; must not match ErrRefused", err)
		}
	})
}

func TestIsNotExistExcludesRefusalsAndFileSystemErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "plain ErrNotExist", err: fs.ErrNotExist, want: true},
		{name: "wrapped ErrNotExist", err: &fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}, want: true},
		{name: "ErrRefused only", err: ErrRefused, want: false},
		{name: "ErrRefused joined with ErrNotExist", err: errors.Join(ErrRefused, fs.ErrNotExist), want: false},
		{name: "ErrUnsupportedFileSystem joined with ErrNotExist", err: errors.Join(ErrUnsupportedFileSystem, fs.ErrNotExist), want: false},
		{name: "ErrFileSystemUnknown joined with ErrNotExist", err: errors.Join(ErrFileSystemUnknown, fs.ErrNotExist), want: false},
		{name: "other error", err: syscall.EACCES, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNotExist(tc.err); got != tc.want {
				t.Fatalf("IsNotExist(%v) = %v; want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestOpenRegularLinkCountUnsupportedNormalizesToCannotConfirm(t *testing.T) {
	anchor, _ := tree(t)
	if err := os.WriteFile(filepath.Join(anchor, "doc.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	saved := handleLinkCount
	t.Cleanup(func() { handleLinkCount = saved })
	handleLinkCount = func(*os.File) (uint64, error) {
		return 0, errors.Join(errors.New("platform cannot count file links"), errors.ErrUnsupported)
	}

	_, err = ReadFile(root, "doc.txt", ReadOptions{Limit: 64, SingleLink: true})
	if err == nil {
		t.Fatal("ReadFile succeeded when LinkCount returned ErrUnsupported")
	}
	if !errors.Is(err, ErrCannotConfirmSingleLink) {
		t.Fatalf("ReadFile error = %v; want ErrCannotConfirmSingleLink", err)
	}
	if errors.Is(err, ErrRefused) {
		t.Fatalf("ReadFile error = %v; must not match ErrRefused", err)
	}
}
