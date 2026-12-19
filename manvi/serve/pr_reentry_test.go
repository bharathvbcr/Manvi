package serve

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/waylodepr"
)

// serve's pr.* operations run waylode-worktree through waylodepr, so a serve
// started underneath a waylode-worktree pr call refuses to start another
// rather than looping through a Waylode that routes pr back to Manvi.
func TestPRCLIRefusesToRunUnderneathAnotherWaylodePRCall(t *testing.T) {
	t.Setenv(waylodepr.EnvBinary, filepath.Join(t.TempDir(), "does-not-exist"))
	t.Setenv(waylodepr.EnvActive, "pr sync")
	_, err := defaultRunWaylodeWorktree(t.Context(), t.TempDir(), []string{"sync"})
	if !errors.Is(err, waylodepr.ErrReentered) {
		t.Fatalf("err = %v, want waylodepr.ErrReentered", err)
	}
}
