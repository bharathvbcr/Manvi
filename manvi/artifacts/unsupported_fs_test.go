package artifacts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// onUnsupportedFileSystem makes every single-link read of an entry whose name
// starts with one of prefixes answer as treefile does on a file system that
// cannot confirm it, and leaves the rest to treefile.
func onUnsupportedFileSystem(t *testing.T, prefixes ...string) {
	t.Helper()
	refused := func(root *os.Root, rel string) error {
		for _, p := range prefixes {
			if strings.HasPrefix(rel, p) {
				return &treefile.UnsupportedFileSystemError{Path: filepath.Join(root.Name(), rel), FileSystem: "nfs", Platform: "linux"}
			}
		}
		return nil
	}
	savedRead, savedCheck := readTree, checkTree
	t.Cleanup(func() { readTree, checkTree = savedRead, savedCheck })
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		if err := refused(root, rel); err != nil {
			return nil, err
		}
		return savedRead(root, rel, o)
	}
	checkTree = func(root *os.Root, rel string, o treefile.ReadOptions) error {
		if err := refused(root, rel); err != nil {
			return err
		}
		return savedCheck(root, rel, o)
	}
}

func storeWith(t *testing.T, names ...string) *Store {
	t.Helper()
	s, err := NewStore(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if _, err := s.Create(n, "content of "+n, Metadata{Summary: n}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// A store none of whose entries can be checked on its file system is one
// store-level refusal carrying the typed reason, not a list of damaged entries.
func TestListOnAStoreWhoseFileSystemIsUnsupportedIsOneStoreLevelRefusal(t *testing.T) {
	s := storeWith(t, "a.md", "b.md")
	onUnsupportedFileSystem(t, "a.md", "b.md")
	arts, err := s.List()
	if arts != nil {
		t.Fatalf("listed %d artifacts on a store none of which can be checked", len(arts))
	}
	var partial *PartialListError
	if errors.As(err, &partial) {
		t.Fatalf("%v: want one store-level refusal, not a *PartialListError", err)
	}
	var typed *UnsupportedFileSystemError
	if !errors.Is(err, ErrUnsupportedFileSystem) || !errors.Is(err, errors.ErrUnsupported) || !errors.As(err, &typed) || typed.FileSystem != "nfs" {
		t.Fatalf("%v (%+v): want the typed unsupported-file-system reason", err, typed)
	}
	if errors.Is(err, treefile.ErrRefused) || strings.Contains(err.Error(), "refusing to read") {
		t.Fatalf("%v: reads as a bad entry", err)
	}
	if !strings.Contains(err.Error(), s.dir) || !strings.Contains(err.Error(), "safety refusal") {
		t.Fatalf("%v: want the store and the nature of the refusal named", err)
	}
}

// A mixed result stays a *PartialListError, and the unsupported entry's reason
// carries the typed error.
func TestListWithSomeEntriesOnAnUnsupportedFileSystemIsPartialAndTyped(t *testing.T) {
	s := storeWith(t, "a.md", "b.md")
	onUnsupportedFileSystem(t, "a.md")
	arts, err := s.List()
	if len(arts) != 1 || arts[0].Name != "b.md" {
		t.Fatalf("listed %v; want b.md alone", arts)
	}
	var partial *PartialListError
	if !errors.As(err, &partial) || len(partial.Skipped) != 1 || partial.Skipped[0].Name != "a.md" {
		t.Fatalf("%v: want a *PartialListError skipping a.md", err)
	}
	var typed *UnsupportedFileSystemError
	if e := partial.Skipped[0].Err; !errors.Is(e, ErrUnsupportedFileSystem) || !errors.As(e, &typed) {
		t.Fatalf("skipped entry's error %v: want the typed reason", e)
	}
	if !errors.Is(err, ErrUnsupportedFileSystem) {
		t.Fatalf("%v: the partial list does not carry the reason through errors.Is", err)
	}
}

// With nothing unsupported, List is what it was: every entry, no error.
func TestListWithNoEntryOnAnUnsupportedFileSystemIsComplete(t *testing.T) {
	s := storeWith(t, "a.md", "b.md")
	onUnsupportedFileSystem(t, "nothing-matches")
	arts, err := s.List()
	if err != nil || len(arts) != 2 {
		t.Fatalf("List = %d artifacts, %v; want both and no error", len(arts), err)
	}
}

// Get and Update answer the typed reason, never "not found", never a refusal
// of a bad file, never corrupt metadata.
func TestGetAndUpdateOnAnUnsupportedFileSystemAnswerTheTypedReason(t *testing.T) {
	s := storeWith(t, "a.md")
	onUnsupportedFileSystem(t, "a.md")
	_, err := s.Get("a.md")
	if !errors.Is(err, ErrUnsupportedFileSystem) || errors.Is(err, ErrNotFound) || errors.Is(err, treefile.ErrRefused) ||
		strings.Contains(err.Error(), "refusing to read") {
		t.Fatalf("Get: %v; want the typed reason alone", err)
	}
	_, err = s.Update("a.md", "new", nil)
	if !errors.Is(err, ErrUnsupportedFileSystem) || strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("Update: %v; want the typed reason, not unreadable metadata", err)
	}
}

// A hard link is still a link detected, and not the unsupported answer.
func TestAHardLinkedEntryIsALinkDetectedNotUnsupported(t *testing.T) {
	s := storeWith(t, "a.md")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	content := filepath.Join(s.dir, "a.md")
	if err := os.Remove(content); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, content); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
	_, err := s.Get("a.md")
	if !errors.Is(err, treefile.ErrRefused) || errors.Is(err, ErrUnsupportedFileSystem) || errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Get of a hard-linked entry: %v; want a link detected (ErrRefused) only", err)
	}
}

// A store on a file system it could not read back refuses the write before
// anything lands: Create answers the typed reason, and neither the content nor
// its record is left behind, so the store does not hold an entry every later
// Get, List and Update would refuse.
func TestCreateOnAnUnsupportedFileSystemWritesNothing(t *testing.T) {
	s := storeWith(t)
	saved := publishTree
	t.Cleanup(func() { publishTree = saved })
	asked := 0
	publishTree = func(dir *os.Root, name string, data []byte, o treefile.PublishOptions) error {
		if !o.SingleLink {
			t.Errorf("%s was published without asking whether it can be read back single-link", name)
		}
		asked++
		return &treefile.UnsupportedFileSystemError{Path: filepath.Join(dir.Name(), name), FileSystem: "nfs", Platform: "linux", OnWrite: true}
	}
	_, err := s.Create("a.md", "content", Metadata{Summary: "a"})
	var typed *UnsupportedFileSystemError
	if !errors.Is(err, ErrUnsupportedFileSystem) || !errors.As(err, &typed) || !typed.OnWrite || errors.Is(err, ErrExists) {
		t.Fatalf("Create = %v; want the typed refusal of the write", err)
	}
	if asked != 1 {
		t.Fatalf("published %d times; the content's refusal must stop the record's write", asked)
	}
	// The stub never touched the disk; what a real refused write leaves is
	// TestARealRefusedCreateLeavesNoEntry's (unix).
	publishTree = saved
	if arts, err := s.List(); err != nil || len(arts) != 0 {
		t.Fatalf("List after a refused Create = %v, %v; want an empty store", arts, err)
	}
}

// What could not be checked is neither a refusal of the entry nor a bad file:
// a file system that could not be asked, a platform with no count tied to the
// lookup, a volume whose locality could not be told. Its identity survives the
// wording; a link detected is still a refusal.
func TestAnEntryThatCouldNotBeVerifiedIsNotCalledRefused(t *testing.T) {
	s := storeWith(t, "a.md", "b.md")
	savedRead, savedCheck := readTree, checkTree
	t.Cleanup(func() { readTree, checkTree = savedRead, savedCheck })
	cause := fmt.Errorf("treefile: counting the links of %q with its lookup: %w: %w", "a.md", treefile.ErrFileSystemUnknown, syscall.EIO)
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		if strings.HasPrefix(rel, "a.md") {
			return nil, cause
		}
		return savedRead(root, rel, o)
	}
	checkTree = func(root *os.Root, rel string, o treefile.ReadOptions) error {
		if strings.HasPrefix(rel, "a.md") {
			return cause
		}
		return savedCheck(root, rel, o)
	}
	_, err := s.Get("a.md")
	if !errors.Is(err, syscall.EIO) || errors.Is(err, treefile.ErrRefused) || errors.Is(err, ErrUnsupportedFileSystem) {
		t.Fatalf("Get = %v; want its cause, neither refused nor unsupported", err)
	}
	if m := err.Error(); !strings.Contains(m, "could not verify that") || strings.Contains(m, "refusing") {
		t.Fatalf("Get = %v; want it worded as could-not-verify", m)
	}
	// Per entry, it does not collapse List.
	arts, err := s.List()
	var partial *PartialListError
	if len(arts) != 1 || !errors.As(err, &partial) || len(partial.Skipped) != 1 || !errors.Is(partial.Skipped[0].Err, syscall.EIO) {
		t.Fatalf("List = %v, %v; want b.md and a.md skipped with its cause", arts, err)
	}
	// A refusal is still worded as one.
	refusedErr := fmt.Errorf("%w: %q has 2 hard links", treefile.ErrRefused, "a.md")
	readTree = func(*os.Root, string, treefile.ReadOptions) ([]byte, error) { return nil, refusedErr }
	checkTree = func(*os.Root, string, treefile.ReadOptions) error { return refusedErr }
	if _, err := s.Get("a.md"); !errors.Is(err, treefile.ErrRefused) || !strings.Contains(err.Error(), "refusing to read") {
		t.Fatalf("Get of a link detected = %v; want the refusal", err)
	}
}

// An ordinary failure to read an entry is worded as that, not as a single-link
// check that could not be made, and keeps its cause.
func TestAnEntryThatCouldNotBeReadIsNotCalledUnverified(t *testing.T) {
	s := storeWith(t, "a.md")
	savedRead := readTree
	t.Cleanup(func() { readTree = savedRead })
	readTree = func(*os.Root, string, treefile.ReadOptions) ([]byte, error) {
		return nil, fmt.Errorf("treefile: reading %q: %w", "a.md", syscall.EIO)
	}
	_, err := s.Get("a.md")
	if !errors.Is(err, syscall.EIO) || errors.Is(err, treefile.ErrRefused) || errors.Is(err, ErrUnsupportedFileSystem) {
		t.Fatalf("Get = %v; want its cause alone", err)
	}
	if m := err.Error(); !strings.Contains(m, "could not read") || strings.Contains(m, "could not verify") || strings.Contains(m, "refusing") {
		t.Fatalf("Get = %v; want it worded as could-not-read", m)
	}
	// An ordinary read's "operation not supported" also matches
	// errors.ErrUnsupported, and is still could-not-read.
	for _, errno := range []error{syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		readTree = func(*os.Root, string, treefile.ReadOptions) ([]byte, error) {
			return nil, fmt.Errorf("treefile: reading %q: %w", "a.md", errno)
		}
		_, err := s.Get("a.md")
		if !errors.Is(err, errno) || !strings.Contains(err.Error(), "could not read") || strings.Contains(err.Error(), "could not verify") {
			t.Errorf("Get with a read's %v = %v; want could-not-read", errno, err)
		}
	}
	// Each could-not-verify cause is worded as one.
	for _, cause := range []error{
		treefile.ErrUnstable,
		treefile.ErrVolumeLocalityUnknown,
		fmt.Errorf("no count with the lookup: %w", treefile.ErrCannotConfirmSingleLink),
		fmt.Errorf("%w: %w", treefile.ErrFileSystemUnknown, syscall.EIO),
	} {
		readTree = func(*os.Root, string, treefile.ReadOptions) ([]byte, error) { return nil, cause }
		_, err := s.Get("a.md")
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "could not verify that") || strings.Contains(err.Error(), "could not read") {
			t.Errorf("Get with %v = %v; want could-not-verify, keeping the cause", cause, err)
		}
	}
}

// An error matching both treefile.ErrRefused and fs.ErrNotExist must always
// fail closed in notFoundOr, readArtifact (sidecar), Store.Get, and Store.List,
// while ordinary missing files still return ErrNotFound / revision 0.
func TestJoinedRefusedAndErrNotExistFailsClosed(t *testing.T) {
	s := storeWith(t, "a.md", "b.md")
	joined := errors.Join(treefile.ErrRefused, fs.ErrNotExist)

	// notFoundOr must not convert a refusal into ErrNotFound.
	if err := notFoundOr("a.md", joined); errors.Is(err, ErrNotFound) || !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("notFoundOr(joined) = %v; want ErrRefused, not ErrNotFound", err)
	}

	savedRead, savedCheck := readTree, checkTree
	t.Cleanup(func() { readTree, checkTree = savedRead, savedCheck })

	// Get with refused content fails closed with ErrRefused, never ErrNotFound.
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		if rel == "a.md" {
			return nil, joined
		}
		return savedRead(root, rel, o)
	}
	if _, err := s.Get("a.md"); !errors.Is(err, treefile.ErrRefused) || errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(refused content) = %v; want ErrRefused, not ErrNotFound", err)
	}

	// Get with refused sidecar fails closed with unreadable metadata, never revision 0.
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		if rel == "a.md"+metaSuffix {
			return nil, joined
		}
		return savedRead(root, rel, o)
	}
	if art, err := s.Get("a.md"); err == nil || !errors.Is(err, treefile.ErrRefused) || !strings.Contains(err.Error(), "metadata") {
		t.Fatalf("Get(refused sidecar) = %+v, %v; want unreadable metadata with ErrRefused", art, err)
	}

	// List with refused content records the entry in *PartialListError instead of dropping it.
	readTree = savedRead
	checkTree = func(root *os.Root, rel string, o treefile.ReadOptions) error {
		if rel == "a.md" {
			return joined
		}
		return savedCheck(root, rel, o)
	}
	arts, err := s.List()
	var partial *PartialListError
	if len(arts) != 1 || arts[0].Name != "b.md" || !errors.As(err, &partial) ||
		len(partial.Skipped) != 1 || partial.Skipped[0].Name != "a.md" || !errors.Is(partial.Skipped[0].Err, treefile.ErrRefused) {
		t.Fatalf("List(refused content) = %v, %v; want b.md and a.md skipped with ErrRefused", arts, err)
	}

	// List with refused sidecar also records the entry in *PartialListError.
	checkTree = savedCheck
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		if rel == "a.md"+metaSuffix {
			return nil, joined
		}
		return savedRead(root, rel, o)
	}
	arts, err = s.List()
	partial = nil
	if len(arts) != 1 || arts[0].Name != "b.md" || !errors.As(err, &partial) ||
		len(partial.Skipped) != 1 || partial.Skipped[0].Name != "a.md" || !errors.Is(partial.Skipped[0].Err, treefile.ErrRefused) {
		t.Fatalf("List(refused sidecar) = %v, %v; want b.md and a.md skipped with ErrRefused", arts, err)
	}

	// Ordinary missing files still return ErrNotFound and missing sidecars still yield revision 0.
	readTree, checkTree = savedRead, savedCheck
	if _, err := s.Get("missing.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing.md) = %v; want ErrNotFound", err)
	}
	if err := os.Remove(filepath.Join(s.dir, "b.md"+metaSuffix)); err != nil {
		t.Fatal(err)
	}
	art, err := s.Get("b.md")
	if err != nil || art.Revision != 0 {
		t.Fatalf("Get(missing sidecar) = %+v, %v; want revision 0 and nil error", art, err)
	}
}

func TestStoreUpdateAndWriteContainedRefuseSymlinksAndNonRegularFiles(t *testing.T) {
	s := storeWith(t, "a.md", "b.md")
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Replace a.md with a symlink to an outside file.
	aPath := filepath.Join(s.dir, "a.md")
	if err := os.Remove(aPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, aPath); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	// Store.Update on symlink must return treefile.ErrRefused, not plain not-found.
	if _, err := s.Update("a.md", "new", nil); err == nil || !errors.Is(err, treefile.ErrRefused) || strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(symlink) = %v; want treefile.ErrRefused", err)
	}

	// writeContained on symlink must return treefile.ErrRefused (both replace and exclusive).
	if err := s.writeContained(aPath, []byte("new"), 0o644, false); err == nil || !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("writeContained(symlink, replace) = %v; want treefile.ErrRefused", err)
	}
	if err := s.writeContained(aPath, []byte("new"), 0o644, true); err == nil || !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("writeContained(symlink, exclusive) = %v; want treefile.ErrRefused", err)
	}

	// Replace b.md with a directory (non-regular file).
	bPath := filepath.Join(s.dir, "b.md")
	if err := os.Remove(bPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bPath, 0o750); err != nil {
		t.Fatal(err)
	}

	// Store.Update on non-regular file must return treefile.ErrRefused.
	if _, err := s.Update("b.md", "new", nil); err == nil || !errors.Is(err, treefile.ErrRefused) || strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(dir) = %v; want treefile.ErrRefused", err)
	}

	// writeContained on non-regular file must return treefile.ErrRefused.
	if err := s.writeContained(bPath, []byte("new"), 0o644, false); err == nil || !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("writeContained(dir, replace) = %v; want treefile.ErrRefused", err)
	}

	// Store.Update on dual-wrapped ErrRefused+ErrNotExist must return treefile.ErrRefused.
	savedCheck := checkTree
	t.Cleanup(func() { checkTree = savedCheck })
	checkTree = func(*os.Root, string, treefile.ReadOptions) error {
		return errors.Join(treefile.ErrRefused, fs.ErrNotExist)
	}
	if _, err := s.Update("missing.md", "new", nil); err == nil || !errors.Is(err, treefile.ErrRefused) || strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(dual-wrapped) = %v; want treefile.ErrRefused", err)
	}

	// Genuine missing artifact in Store.Update still returns plain not-found error.
	checkTree = savedCheck
	if _, err := s.Update("genuinely-missing.md", "new", nil); err == nil || errors.Is(err, treefile.ErrRefused) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(genuinely-missing) = %v; want not-found error without ErrRefused", err)
	}
}
