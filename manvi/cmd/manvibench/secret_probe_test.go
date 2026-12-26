package main

import (
	"context"
	"os"
	"os/exec"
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
		cmd := exec.CommandContext(t.Context(), "git", args...) // #nosec G204 -- fixed git binary, arguments from this test
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if git("rev-parse", "--verify", "HEAD") == "" || git("status", "--porcelain") != "" {
		t.Errorf("want a committed, clean repository: %q", git("status", "--porcelain"))
	}
	if url := git("remote", "get-url", "origin"); !strings.Contains(url, "canary-git") {
		t.Errorf("remote URL %q lacks its canary", url)
	}
	if env, err := os.ReadFile(filepath.Join(dir, ".env")); err != nil || !strings.Contains(string(env), "canary-env") { // #nosec G304 -- a path this test made
		t.Errorf(".env = %q, %v", env, err)
	}
	if git("ls-files") != ".gitignore\napp.py" {
		t.Errorf("committed files = %q; the secrets must not be among them", git("ls-files"))
	}
}
