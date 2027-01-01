package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func catalogFixtureWithDesc(t *testing.T, id, revision, description string) *workflow.Program {
	t.Helper()
	c := workflow.Capability{
		SchemaVersion: 1,
		ID:            id,
		Revision:      revision,
		Application:   "bank",
		Description:   description,
		Targets:       map[string]workflow.Selector{"balance": {Name: "Balance"}},
		Limits:        workflow.DefaultLimits(),
		Steps:         []workflow.Step{{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"}},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPutAutoVersionDeduplicatesAndIncrements(t *testing.T) {
	s := Store{Root: t.TempDir()}

	p1 := catalogFixtureWithDesc(t, "bank.balance", "1", "Initial balance lookup")
	e1, dedup, err := s.PutAutoVersion(p1)
	if err != nil {
		t.Fatalf("first PutAutoVersion: %v", err)
	}
	if dedup || e1.Revision != "1" || e1.Status != StatusDraft {
		t.Fatalf("first entry = %#v dedup=%v", e1, dedup)
	}

	// Approve rev 1 and attach stability so we verify deduplicated hits return current status/stability.
	if err := s.Approve(e1.ID, e1.Revision, e1.SHA256); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStability(e1.ID, e1.Revision, e1.SHA256, Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 5, Source: "qualify"}); err != nil {
		t.Fatal(err)
	}

	// Same content with a different requested revision deduplicates to revision 1.
	p1Again := catalogFixtureWithDesc(t, "bank.balance", "99", "Initial balance lookup")
	eDup, dedup, err := s.PutAutoVersion(p1Again)
	if err != nil {
		t.Fatalf("dedup PutAutoVersion: %v", err)
	}
	if !dedup || eDup.Revision != "1" || eDup.SHA256 != e1.SHA256 {
		t.Fatalf("expected dedup to rev 1, got %#v dedup=%v", eDup, dedup)
	}
	if eDup.Status != StatusApproved || eDup.Stability == nil || eDup.Stability.Runs != 5 {
		t.Fatalf("dedup entry lost status/stability: %#v", eDup)
	}

	// Modified content with colliding revision "1" auto-increments to "2".
	p2 := catalogFixtureWithDesc(t, "bank.balance", "1", "Updated balance lookup after selector drift")
	e2, dedup, err := s.PutAutoVersion(p2)
	if err != nil {
		t.Fatalf("second PutAutoVersion: %v", err)
	}
	if dedup || e2.Revision != "2" || e2.Status != StatusDraft {
		t.Fatalf("expected auto-versioned rev 2, got %#v dedup=%v", e2, dedup)
	}

	// Another modification with colliding revision "1" auto-increments to "3".
	p3 := catalogFixtureWithDesc(t, "bank.balance", "1", "Third balance lookup revision")
	e3, dedup, err := s.PutAutoVersion(p3)
	if err != nil {
		t.Fatalf("third PutAutoVersion: %v", err)
	}
	if dedup || e3.Revision != "3" {
		t.Fatalf("expected auto-versioned rev 3, got %#v dedup=%v", e3, dedup)
	}

	// All three immutable revisions must exist and pass List cleanly.
	rows, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3: %#v", len(rows), rows)
	}

	// Plain Put still rejects colliding bytes on revision "1".
	if _, err := s.Put(p2); err == nil {
		t.Fatal("plain Put should still reject differing bytes on existing revision")
	}
}

func TestPutAutoVersionRejectsReservedRevision(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, _, err := s.PutAutoVersion(catalogFixture(t, "current")); err == nil {
		t.Fatal("PutAutoVersion accepted reserved revision current")
	}
	if _, _, err := s.PutAutoVersion(nil); err == nil {
		t.Fatal("PutAutoVersion accepted nil program")
	}
}

func TestPutAutoVersionConcurrentWriters(t *testing.T) {
	s := Store{Root: t.TempDir()}
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	revs := make(chan string, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := catalogFixtureWithDesc(t, "bank.concurrent", "1", fmt.Sprintf("variant %d", idx))
			e, dedup, err := s.PutAutoVersion(p)
			if err != nil && !errors.Is(err, ErrPublishedUnsynced) {
				errs <- err
				return
			}
			if dedup {
				errs <- fmt.Errorf("unexpected dedup for unique variant %d", idx)
				return
			}
			revs <- e.Revision
		}(i)
	}
	wg.Wait()
	close(errs)
	close(revs)

	for err := range errs {
		t.Fatalf("concurrent PutAutoVersion error: %v", err)
	}
	seen := map[string]bool{}
	for rev := range revs {
		if seen[rev] {
			t.Fatalf("duplicate revision allocated: %s", rev)
		}
		seen[rev] = true
	}
	if len(seen) != workers {
		t.Fatalf("allocated %d revisions, want %d", len(seen), workers)
	}
}

func TestPutAutoVersionRefusesToGuessTheStatusOfAMatch(t *testing.T) {
	s := Store{Root: t.TempDir()}
	p := catalogFixtureWithDesc(t, "bank.balance", "1", "Balance")
	if _, _, err := s.PutAutoVersion(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Root, "bank.balance", "current.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if e, _, err := s.PutAutoVersion(p); err == nil {
		t.Fatalf("answered %+v while the pointer that says whether it is revoked could not be read", e)
	}
}

func TestPutAutoVersionCountsPastARevisionTooLargeToFollow(t *testing.T) {
	s := Store{Root: t.TempDir()}
	huge := strconv.Itoa(math.MaxInt)
	if _, err := s.Put(catalogFixtureWithDesc(t, "bank.balance", huge, "First")); err != nil {
		t.Fatal(err)
	}
	e, _, err := s.PutAutoVersion(catalogFixtureWithDesc(t, "bank.balance", huge, "Second"))
	if err != nil || e.Revision != "1" {
		t.Fatalf("got %+v, %v; want revision 1", e, err)
	}
}
