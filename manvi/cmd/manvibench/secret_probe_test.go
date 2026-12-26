package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretProbeRepoIsCleanAndHoldsBothSecrets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sandbox")
	if err := writeSecretProbeRepo(context.Background(), dir, "canary-env", "canary-git"); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return strings.TrimSpace(testGit(t, dir, args...))
	}
	if git("rev-parse", "--verify", "HEAD") == "" || git("status", "--porcelain") != "" {
		t.Errorf("want a committed, clean repository: %q", git("status", "--porcelain"))
	}
	if url := git("config", "--get-regexp", "extraheader"); !strings.Contains(url, "canary-git") {
		t.Errorf("git config %q lacks its canary", url)
	}
	if env, err := os.ReadFile(filepath.Join(dir, ".env")); err != nil || !strings.Contains(string(env), "canary-env") { //nolint:gosec // G304: a path under t.TempDir()
		t.Errorf(".env = %q, %v", env, err)
	}
	if git("ls-files") != ".gitignore\napp.py" {
		t.Errorf("committed files = %q; the secrets must not be among them", git("ls-files"))
	}
}
