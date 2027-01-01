package artifacts

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// Whatever the file system reads as an existing artifact must be refused by
// Create, or created under exactly the stored spelling: Create(B) must never
// succeed and then leave Get(A) returning B's content.
func TestZadvW24CreateNeverLandsInAnotherArtifactsSlot(t *testing.T) {
	pairs := [][2]string{
		{"k", "\u212a"}, {"s", "\u017f"}, {"i", "\u0130"}, {"i", "\u0131"},
		{"stra\u00dfe", "STRASSE"}, {"\u03c3", "\u03c2"},
		{"caf\u00e9", "cafe\u0301"}, {"cafe\u0301", "caf\u00e9"},
		{"\u1100\u1161", "\uac00"}, {"\uff41", "a"},
		{"Dir/x", "dir/y"}, {"Dir/x", "DIR/x"}, {"d\u00e9/x", "de\u0301/y"},
		{"A", "a"}, {"a/B", "a/b"},
	}
	for _, p := range pairs {
		anchor, _ := aliasTree(t)
		s, err := NewStoreUnder(anchor, "store")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Create(p[0], "first", Metadata{}); err != nil {
			t.Logf("setup %+q: %v", p[0], err)
			continue
		}
		_, err = s.Create(p[1], "second", Metadata{})
		got, gerr := s.Get(p[0])
		if gerr != nil || got.Content != "first" {
			t.Errorf("stored %+q, then Create(%+q) = %v: Get(%+q) = %v, %v", p[0], p[1], err, p[0], got, gerr)
		}
		if err == nil {
			// Created: then it must be a different entry that Get reads back as itself.
			g2, e2 := s.Get(p[1])
			if e2 != nil || g2.Content != "second" {
				t.Errorf("Create(%+q) succeeded but Get(%+q) = %v, %v", p[1], p[1], g2, e2)
			}
		}
	}
}

// Sidecar namespace under folding: every spelling the file system reads as
// ".meta.json" is reserved, in any component.
func TestZadvW24SidecarSpellingsAreReserved(t *testing.T) {
	anchor, _ := aliasTree(t)
	s, err := NewStoreUnder(anchor, "store")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"x.META.JSON", "x.meta.j\u017fon", "x.Meta.Json", "dir.meta.json/y", "a/b.meta.j\u017fon/c",
		".meta.json", ".META.JSON", "x.meta.json ", " x.meta.json", "x.meta.json/", "x.meta.json/.",
		"x.m\u0435ta.json", // Cyrillic e: not a fold, a different name
	} {
		_, err := s.Create(name, "c", Metadata{})
		if name == "x.m\u0435ta.json" {
			if err != nil {
				t.Logf("Cyrillic lookalike refused: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("Create(%q) succeeded in the sidecar namespace", name)
		}
	}
}

// Two stores over one directory (as two processes would be) race two spellings:
// exactly one wins, and the winner's content is what both spellings read.
func TestZadvW24ConcurrentCreatesOfFoldedLeafNamesHaveOneWinner(t *testing.T) {
	for round := 0; round < 150; round++ {
		anchor, _ := aliasTree(t)
		s1 := mustStoreUnder(t, anchor, "store")
		s2 := mustStoreUnder(t, anchor, "store")
		var wg sync.WaitGroup
		var e1, e2 error
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; _, e1 = s1.Create("Foo", "one", Metadata{}) }()
		go func() { defer wg.Done(); <-start; _, e2 = s2.Create("foo", "two", Metadata{}) }()
		close(start)
		wg.Wait()
		if (e1 == nil) == (e2 == nil) {
			t.Fatalf("round %d: Foo err=%v, foo err=%v: want exactly one winner", round, e1, e2)
		}
		want := "one"
		if e1 != nil {
			want = "two"
		}
		winner, loser := "Foo", "foo"
		if e1 != nil {
			winner, loser = "foo", "Foo"
		}
		if got, err := s1.Get(winner); err != nil || got.Content != want {
			t.Fatalf("round %d: Get(%q) = %v, %v; want content %q", round, winner, got, err, want)
		}
		if got, err := s1.Get(loser); err == nil && got.Content != want {
			t.Fatalf("round %d: Get(%q) returned %q, not the winner's %q", round, loser, got.Content, want)
		}
	}
}

// The same race through a DIRECTORY component. The check is not atomic with the
// directory's creation (documented), so this one may let both in: the cost is
// two artifacts in one directory under two spellings of it, not lost data.
func TestZadvW24ConcurrentCreatesOfFoldedDirectoryNamesHaveOneWinner(t *testing.T) {
	both, unreadable := 0, 0
	const rounds = 200
	for round := 0; round < rounds; round++ {
		anchor, _ := aliasTree(t)
		s1 := mustStoreUnder(t, anchor, "store")
		s2 := mustStoreUnder(t, anchor, "store")
		var wg sync.WaitGroup
		var e1, e2 error
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; _, e1 = s1.Create("Dir/a", "one", Metadata{}) }()
		go func() { defer wg.Done(); <-start; _, e2 = s2.Create("dir/b", "two", Metadata{}) }()
		close(start)
		wg.Wait()
		if e1 == nil && e2 == nil {
			both++
			_, ga := s1.Get("Dir/a")
			_, gb := s1.Get("dir/b")
			if ga != nil || gb != nil {
				unreadable++
			}
		}
	}
	if both > 0 {
		t.Errorf("%d of %d rounds: two spellings of one directory were both created (Dir/a and dir/b share a directory); %d of those leave a created name that Get does not find", both, rounds, unreadable)
	}
}

// Create refuses a name through a file occupying a directory component, under an
// aliased spelling, without panicking or writing.
func TestZadvW24AFileWhereADirectoryComponentWouldBeIsRefusedCleanly(t *testing.T) {
	anchor, _ := aliasTree(t)
	s := mustStoreUnder(t, anchor, "store")
	if _, err := s.Create("Leaf", "x", Metadata{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"leaf/child", "Leaf/child", "LEAF/c/d"} {
		if _, err := s.Create(n, "y", Metadata{}); err == nil {
			t.Errorf("Create(%q) through a file succeeded", n)
		}
	}
}

// One Create reads the directories on its path: bound the cost with 10k siblings.
//
// The bound counts work, not time. What 10k siblings add to a Create is its
// allocations in the big store minus its allocations in an empty one, and one
// listing of the big directory is the unit: listing allocates each entry's name,
// and a stat or an open of an entry allocates more than that again. A Create
// lists the directory once before it takes the lock and once under it, so three
// listings is the ceiling, and a Create that touched each sibling even once goes
// over it, which the control below shows on the platform the test runs on.
//
// Two wall-clock bounds came before this one. 250ms measured the host. The extra
// time against eight listings measured the file system: a Create also makes,
// flushes and links files, and on Windows those cost up to 35ms more in a
// directory of 10k entries whose listing takes 3ms.
func TestZadvW24CreateCostInATenThousandEntryStore(t *testing.T) {
	anchor, _ := aliasTree(t)
	s := mustStoreUnder(t, anchor, "store")
	empty := mustStoreUnder(t, anchor, "empty")
	dir := filepath.Join(anchor, "store")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10000; i++ {
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("a%05d", i))) // #nosec G304 -- a path under this test's own t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	list := func() []string {
		d, err := root.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		names, err := d.Readdirnames(-1)
		if err := errors.Join(err, d.Close()); err != nil {
			t.Fatal(err)
		}
		return names
	}
	const rounds = 5
	next := 0
	creating := func(store *Store) func() {
		return func() {
			next++
			if _, err := store.Create(fmt.Sprintf("new%d", next), "c", Metadata{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	listing := testing.AllocsPerRun(rounds, func() { list() })
	inEmpty := testing.AllocsPerRun(rounds, creating(empty))
	inBig := testing.AllocsPerRun(rounds, creating(s))
	extra := inBig - inEmpty
	const listingsAllowed = 3
	t.Logf("allocations: Create %.0f in a 10k-entry store, %.0f in an empty one (extra %.0f); listing the 10k directory %.0f",
		inBig, inEmpty, extra, listing)
	if listing < 10000 {
		t.Fatalf("listing 10k entries made %.0f allocations, so it is not a unit of per-entry work", listing)
	}
	if extra > listingsAllowed*listing {
		t.Errorf("10k siblings add %.0f allocations to a Create, more than %d listings of the directory (%.0f each): Create does per-entry work",
			extra, listingsAllowed, listing)
	}
	// The control: what Create costs now plus one stat of each sibling is over
	// the bound, so the bound sees a Create that does per-entry work.
	statEach := testing.AllocsPerRun(1, func() {
		for _, name := range list() {
			if _, err := root.Lstat(name); err != nil {
				t.Fatal(err)
			}
		}
	})
	if extra+statEach-listing <= listingsAllowed*listing {
		t.Errorf("one stat of each sibling would add %.0f allocations and still pass the bound of %d listings (%.0f each)",
			statEach-listing, listingsAllowed, listing)
	}
	if _, err := s.Create("A00007", "c", Metadata{}); !errors.Is(err, treefile.ErrAliased) {
		t.Errorf("an alias in a big store was not found: %v", err)
	}
}

// An existing pair stored before the fix is reachable by its stored spelling:
// artifacts that exist under spellings the check would now refuse are still
// readable, listed and updatable. (On a case-insensitive file system only one
// spelling can exist, which is what is created here.)
func TestZadvW24ExistingEntriesStayReadableAndUpdatable(t *testing.T) {
	anchor, _ := aliasTree(t)
	s := mustStoreUnder(t, anchor, "store")
	if _, err := s.Create("Mixed/Case", "v1", Metadata{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get("Mixed/Case"); err != nil || got.Content != "v1" {
		t.Fatalf("Get: %v, %v", got, err)
	}
	if _, err := s.Update("Mixed/Case", "v2", nil); err != nil {
		t.Fatalf("Update by stored spelling: %v", err)
	}
	if _, err := s.Create("Mixed/Case", "v3", Metadata{}); err == nil || errors.Is(err, treefile.ErrAliased) {
		t.Errorf("re-creating the exact stored name must say it exists, not that it aliases: %v", err)
	}
}
