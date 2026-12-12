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
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s failed: %v\n%s", link, target, err, out)
	}
}

func containsFold(items []string, want string) bool {
	return slices.ContainsFunc(items, func(s string) bool {
		return strings.EqualFold(filepath.Clean(s), filepath.Clean(want))
	})
}

func TestFindSecretPathsResolvesWindowsJunctions(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	outsideSecrets := filepath.Join(base, "host-secrets")
	for _, d := range []string{realRepo, outsideSecrets} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(realRepo, ".env"), []byte("TOKEN=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideSecrets, "api.key"), []byte("KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Junction inside the repository matching a secret directory pattern.
	createSandboxJunction(t, filepath.Join(realRepo, "secrets"), outsideSecrets)

	// Junction pointing to the repository root itself.
	repoJunction := filepath.Join(base, "repo-junction")
	createSandboxJunction(t, repoJunction, realRepo)

	files, dirs, err := FindSecretPaths(context.Background(), repoJunction, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths(%q) error: %v", repoJunction, err)
	}

	wantRealRepo, err := safefile.EvalSymlinks(realRepo)
	if err != nil {
		t.Fatal(err)
	}
	wantEnv := filepath.Join(wantRealRepo, ".env")
	if !containsFold(files, wantEnv) {
		t.Errorf("files = %v, want %q (resolved through root junction)", files, wantEnv)
	}

	wantSecretsDir, err := safefile.EvalSymlinks(outsideSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !containsFold(dirs, wantSecretsDir) {
		t.Errorf("dirs = %v, want %q (resolved through secrets junction)", dirs, wantSecretsDir)
	}
}
