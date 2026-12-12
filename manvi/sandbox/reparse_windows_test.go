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
)

func createSandboxJunction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("creating a Windows directory junction failed: %v: %s", err, out)
	}
}

func TestFindSecretPathsDeniesWindowsDirectoryJunctionWithoutDescending(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(repo, "sub"), outside} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("LOCAL=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	junction := filepath.Join(repo, "linked")
	createSandboxJunction(t, junction, outside)

	files, dirs, err := FindSecretPaths(context.Background(), repo, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths error: %v", err)
	}

	if !slices.Contains(dirs, junction) {
		t.Fatalf("FindSecretPaths dirs = %v, want junction %q in deny list", dirs, junction)
	}
	if !slices.Contains(files, filepath.Join(repo, ".env")) {
		t.Fatalf("FindSecretPaths files = %v, want local .env in deny list", files)
	}
	junctionPrefix := junction + string(filepath.Separator)
	for _, p := range append(append([]string{}, files...), dirs...) {
		if strings.HasPrefix(p, junctionPrefix) {
			t.Errorf("FindSecretPaths descended into junction and returned %q", p)
		}
	}
}
