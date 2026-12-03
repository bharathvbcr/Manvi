package treefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCheckAliasRefusesADifferentlySpelledEntryAndLeavesTheExistingOneAlone(t *testing.T) {
	anchor, _ := tree(t)
	if err := os.Mkdir(filepath.Join(anchor, "Foo"), 0o750); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	for _, alias := range []string{"foo", "FOO", "fOo"} {
		err := CheckAlias(root, alias)
		if err == nil || !errors.Is(err, ErrAliased) || !errors.Is(err, ErrRefused) {
			t.Errorf("CheckAlias(%q) = %v, want ErrAliased and ErrRefused", alias, err)
			continue
		}
		if !strings.Contains(err.Error(), "Foo") {
			t.Errorf("the refusal does not name the existing entry: %v", err)
		}
	}
	if err := CheckAlias(root, "Foo"); err != nil {
		t.Errorf("the spelling that is stored was refused: %v", err)
	}
	if err := CheckAlias(root, "Bar"); err != nil {
		t.Errorf("a name no entry resembles was refused: %v", err)
	}
	names, _ := os.ReadDir(anchor)
	if len(names) != 1 || names[0].Name() != "Foo" {
		t.Errorf("an entry was renamed or created: %v", names)
	}
}

// Both spellings stored on a case-sensitive file system stay readable by their
// own spelling: a stored entry is never an alias of itself.
func TestCheckAliasLeavesBothSpellingsOfAnExistingPairReachable(t *testing.T) {
	anchor, _ := tree(t)
	if err := os.Mkdir(filepath.Join(anchor, "Foo"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(anchor, "foo"), 0o750); err != nil {
		t.Skip("a case-insensitive file system cannot hold both")
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, n := range []string{"Foo", "foo"} {
		if err := CheckAlias(root, n); err != nil {
			t.Errorf("CheckAlias(%q) = %v", n, err)
		}
	}
}

// NFC and NFD spellings of one name are one entry on APFS. The package has no
// decomposition tables, so it asks the file system: where the two are the same
// file the second is refused, and where they are different files (Linux) both
// are allowed, because they are different names there.
func TestCheckAliasAsksTheFileSystemAboutNormalisationForms(t *testing.T) {
	const nfc, nfd = "café", "café"
	anchor, _ := tree(t)
	if err := os.Mkdir(filepath.Join(anchor, nfc), 0o750); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(anchor, nfd))
	sameFile := statErr == nil
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	err = CheckAlias(root, nfd)
	if sameFile && !errors.Is(err, ErrAliased) {
		t.Fatalf("the file system reads %q as the existing %q, and the check let it through: %v", nfd, nfc, err)
	}
	if !sameFile && err != nil {
		t.Fatalf("the file system keeps %q and %q apart, and the check refused it: %v", nfd, nfc, err)
	}
	t.Logf("this file system treats NFC and NFD as one name: %v", sameFile)
}

func TestCheckAliasRefusesAnythingButOneSegment(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{"", ".", "..", "a/b", "a\\b"} {
		if err := CheckAlias(root, name); !errors.Is(err, ErrRefused) {
			t.Errorf("CheckAlias(%q) = %v, want a refusal", name, err)
		}
	}
}

// Two writers creating the very same name at once are not aliases of each other:
// an entry spelled exactly so that appears between the listing and the look is
// the name itself.
func TestCheckAliasDoesNotRefuseTheExactNameAnotherWriterJustMade(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	// Every writer is joined before the test returns: one still inside Mkdir
	// when t.TempDir's RemoveAll runs leaves "directory not empty" behind (CI
	// run 47013907116 attempt 3).
	var writers sync.WaitGroup
	defer writers.Wait()
	for i := 0; i < 200; i++ {
		name := "gitpulse" + string(rune('a'+i%26)) + string(rune('a'+i/26%26))
		writers.Add(1)
		go func() {
			defer writers.Done()
			_ = root.Mkdir(name, 0o750)
		}()
		if err := CheckAlias(root, name); err != nil {
			t.Errorf("CheckAlias(%q) = %v while another writer created that name", name, err)
			return
		}
	}
}

// The folding is Unicode simple case folding, which is what APFS applies: the long
// s is an s and the Kelvin sign a k, and the Turkish dotless i is kept apart.
func TestCheckAliasFoldsWhatAPFSFolds(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{"status", "kilo", "cafÉ", "σ", "istanbul", "I"} {
		if err := os.Mkdir(filepath.Join(anchor, name), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, alias := range []string{"ſtatus", "Kilo", "café", "Σ", "ς"} {
		if err := CheckAlias(root, alias); !errors.Is(err, ErrAliased) {
			t.Errorf("CheckAlias(%q) = %v, want ErrAliased", alias, err)
		}
	}
	// No simple folding joins these, and APFS keeps them apart too.
	for _, apart := range []string{"ıstanbul", "İ"} {
		if err := CheckAlias(root, apart); err != nil {
			t.Errorf("CheckAlias(%q) = %v, want it allowed", apart, err)
		}
	}
}

// An alias-safe publish refuses a spelling of an existing name on every file
// system, not only where the file system folds the two into one entry: on ext4
// or case-sensitive APFS the link that arbitrates an exact name sees two names
// and would let both land.
func TestAnAliasSafePublishRefusesAnotherSpellingOfAnExistingName(t *testing.T) {
	anchor, _ := tree(t)
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const lock = ".alias.lock"
	if err := Publish(root, "Foo", []byte("first"), PublishOptions{AliasLock: lock}); err != nil {
		t.Fatal(err)
	}
	err = Publish(root, "foo", []byte("second"), PublishOptions{AliasLock: lock})
	if !errors.Is(err, ErrAliased) || !errors.Is(err, ErrRefused) {
		t.Fatalf("publishing foo beside Foo = %v, want ErrAliased", err)
	}
	if err := Publish(root, "Foo", []byte("again"), PublishOptions{AliasLock: lock}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("publishing Foo again = %v, want fs.ErrExist", err)
	}
	if data, err := ReadFile(root, "Foo", ReadOptions{Limit: 64}); err != nil || string(data) != "first" {
		t.Fatalf("Foo = %q, %v; want the first write", data, err)
	}
	if err := Publish(root, "Bar", []byte("x"), PublishOptions{AliasLock: lock, Replace: true}); err == nil {
		t.Fatal("an alias-safe publish that replaces was accepted")
	}
	for _, e := range mustNames(t, anchor) {
		if e != "Foo" && e != lock {
			t.Errorf("unexpected entry %q left in the directory", e)
		}
	}
}

// Two writers of two spellings racing: exactly one wins, whatever the file
// system does with case.
func TestConcurrentAliasSafePublishesOfTwoSpellingsHaveOneWinner(t *testing.T) {
	for round := 0; round < 100; round++ {
		anchor, _ := tree(t)
		r1, err := Open(anchor)
		if err != nil {
			t.Fatal(err)
		}
		r2, err := Open(anchor)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var e1, e2 error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			e1 = Publish(r1, "Foo", []byte("one"), PublishOptions{AliasLock: ".alias.lock"})
		}()
		go func() {
			defer wg.Done()
			<-start
			e2 = Publish(r2, "foo", []byte("two"), PublishOptions{AliasLock: ".alias.lock"})
		}()
		close(start)
		wg.Wait()
		_ = r1.Close()
		_ = r2.Close()
		if (e1 == nil) == (e2 == nil) {
			t.Fatalf("round %d: Foo err=%v, foo err=%v: want exactly one winner", round, e1, e2)
		}
	}
}

func mustNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
