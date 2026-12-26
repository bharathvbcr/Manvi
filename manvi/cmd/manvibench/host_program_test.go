package main

import (
	"context"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestBenchGitSelection(t *testing.T) {
	t.Run("run", func(t *testing.T) {
		hp.Taken(t, "git", func(root string) error { return runGit(context.Background(), root, "status") })
	})
	t.Run("output", func(t *testing.T) {
		hp.Taken(t, "git", func(root string) error {
			_, err := gitOutput(context.Background(), root, "rev-parse", "HEAD")
			return err
		})
	})
}
