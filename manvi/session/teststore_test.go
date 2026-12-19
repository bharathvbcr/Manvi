package session

import "testing"

// newTestStore is NewStore with the database closed when the test ends. The
// Store keeps its SQLite handle open between calls, and Windows refuses to
// delete an open file, so a store left open failed every test's TempDir
// cleanup there. Cleanups run last-in first-out, so this one runs before the
// cleanup of a TempDir created earlier, including one created as the argument.
func newTestStore(tb testing.TB, dir string) *Store {
	tb.Helper()
	s := NewStore(dir)
	tb.Cleanup(func() {
		if err := s.Close(); err != nil {
			tb.Errorf("closing the session store in %s: %v", dir, err)
		}
	})
	return s
}
