package relayworker

import (
	"context"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestRelayGitSelection(t *testing.T) {
	hp.Taken(t, "git", func(root string) error {
		_, err := runSafeGit(context.Background(), root, "rev-parse", "HEAD")
		return err
	})
}
