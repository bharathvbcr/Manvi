package session

import (
	"testing"
)

// dropCreatedAt clears created_at in the SQLite sessions table for id.
func dropCreatedAt(t *testing.T, s *Store, id string) {
	t.Helper()
	db, err := s.openDB(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE sessions SET created_at = '' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// A header with no created_at still states how many turns the earlier
// generations trimmed. The report is the delta against it, so reading it only
// when a date was present reported the whole cumulative count as this save's.
func TestSaveReportsOnlyNewDropsWhenTheEarlierHeaderLacksCreatedAt(t *testing.T) {
	dir, id := t.TempDir(), newID(t)
	first := w17Cycle(t, dir, id, NewLog(), "a", "b", "c", "d", "e", "f", "g", "h")
	if first.TrimmedTurns == 0 {
		t.Fatal("fixture did not trim")
	}
	store := tightStore(t, dir)
	dropCreatedAt(t, store, id)
	base := headerTrimmed(t, store, id)
	if base == 0 {
		t.Fatal("header carries no trimmed_turns")
	}

	second := w17Cycle(t, dir, id, nil, "i", "j", "k")
	got := headerTrimmed(t, tightStore(t, dir), id)
	if got < base {
		t.Fatalf("cumulative trimmed_turns went down: %d -> %d", base, got)
	}
	if second.TrimmedTurns != got-base {
		t.Fatalf("report says %d turn(s) dropped, but the cumulative count moved %d -> %d (%d)",
			second.TrimmedTurns, base, got, got-base)
	}
	if second.TrimmedTurns >= base {
		t.Fatalf("report %d repeats the earlier generations' %d", second.TrimmedTurns, base)
	}
}

// The same save with the date present is the control: report is the delta and
// the cumulative count is what the earlier headers claimed plus it.
func TestSaveReportsOnlyNewDropsWithCreatedAt(t *testing.T) {
	dir, id := t.TempDir(), newID(t)
	w17Cycle(t, dir, id, NewLog(), "a", "b", "c", "d", "e", "f", "g", "h")
	base := headerTrimmed(t, tightStore(t, dir), id)
	second := w17Cycle(t, dir, id, nil, "i", "j", "k")
	if got := headerTrimmed(t, tightStore(t, dir), id); second.TrimmedTurns != got-base {
		t.Fatalf("report %d, cumulative %d -> %d", second.TrimmedTurns, base, got)
	}
}
