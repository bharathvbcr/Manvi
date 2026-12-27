package bootstrap

import (
	"context"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestBootstrapGitSelection(t *testing.T) {
	hp.Taken(t, "git", func(root string) error {
		_, err := git(context.Background(), root, "rev-parse", "HEAD")
		return err
	})
}
