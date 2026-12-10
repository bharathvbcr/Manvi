//go:build windows

package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"
)

func createSandboxJunction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J unavailable: %v: %s", err, out)
	}
}

func TestWindowsFindSecretPathsHandlesExternalJunctions(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	outsideSecrets := filepath.Join(base, "outside_secrets")
	outsideMisc := filepath.Join(base, "outside_misc")
	for _, d := range []string{repo, outsideSecrets, outsideMisc} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outsideSecrets, "credentials"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideMisc, ".env"), []byte("TOP_SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. A secret-named junction ("secrets") must resolve to its real external target
	//    and be denied in dirs.
	createSandboxJunction(t, filepath.Join(repo, "secrets"), outsideSecrets)
	// 2. A non-secret-named external junction ("ext_link") must NOT be descended into.
	createSandboxJunction(t, filepath.Join(repo, "ext_link"), outsideMisc)

	files, dirs, err := FindSecretPaths(context.Background(), repo, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths: %v", err)
	}

	realSecrets, err := safefile.ResolvePath(outsideSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(dirs, func(p string) bool { return strings.EqualFold(p, realSecrets) }) {
		t.Errorf("FindSecretPaths dirs = %v, want resolved external junction target %q", dirs, realSecrets)
	}
	for _, f := range files {
		if strings.Contains(strings.ToLower(f), "ext_link") {
			t.Errorf("FindSecretPaths descended into external junction ext_link: %q", f)
		}
	}
}

func TestWindowsResolveGitBoundaryRejectsJunctionDotGit(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	fakeGit := filepath.Join(base, "fake_git")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fakeGit, 0o755); err != nil {
		t.Fatal(err)
	}
	createSandboxJunction(t, filepath.Join(repo, ".git"), fakeGit)

	if gb, err := ResolveGitBoundary(repo, ""); err == nil {
		t.Fatalf("ResolveGitBoundary accepted junction .git directory: %+v", gb)
	}
}
