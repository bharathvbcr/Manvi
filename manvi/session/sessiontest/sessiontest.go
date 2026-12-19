// Package sessiontest gives other packages' tests a session store that is
// closed when the test ends.
package sessiontest

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/session"
)

// NewStore is session.NewStore with the database closed when the test ends.
// The Store keeps its SQLite handle open between calls, and Windows refuses to
// delete an open file, so a store left open failed its test's TempDir cleanup
// there. Cleanups run last-in first-out, so this one runs before the cleanup of
// a TempDir created earlier, including one created as the argument.
func NewStore(tb testing.TB, dir string) *session.Store {
	tb.Helper()
	s := session.NewStore(dir)
	tb.Cleanup(func() {
		if err := s.Close(); err != nil {
			tb.Errorf("closing the session store in %s: %v", dir, err)
		}
	})
	return s
}
