package ui

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// A name holding a ':' is an ordinary file name everywhere but Windows, and
// accepting one lets nothing outside the workspace in.
func TestWorkspaceImageNamesHoldingAColon(t *testing.T) {
	pngBytes := makeTestPNG(t, 8, 8)
	base := t.TempDir()
	root, outside := filepath.Join(base, "ws"), filepath.Join(base, "outside")
	secret := filepath.Join(outside, "secret.png")
	for _, dir := range []string{root, outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(secret, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	names := []string{"shot 12:30.png", "a:b/c:d.png", "C:shot.png"}
	if runtime.GOOS == "windows" {
		for _, name := range names {
			if _, _, err := ResolveWorkspaceImage(root, name); err == nil {
				t.Errorf("ResolveWorkspaceImage(%q) succeeded, want refusal", name)
			}
		}
		return
	}
	for _, name := range names {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{name, full} {
			att, err := LoadWorkspaceImage(root, target)
			if err != nil || att.Source != name || att.Width != 8 {
				t.Errorf("LoadWorkspaceImage(%q) = %q, %d wide, %v", target, att.Source, att.Width, err)
			}
		}
	}

	for _, target := range []string{
		".", "..", "a:b/..", root, base, secret,
		"../outside/secret.png",
		"a:b/../../outside/secret.png",
		filepath.Join(root, "..", "outside", "secret.png"),
	} {
		if _, _, err := ResolveWorkspaceImage(root, target); err == nil {
			t.Errorf("ResolveWorkspaceImage(%q) succeeded, want refusal", target)
		}
	}

	// Links are refused when the file is opened, whatever they are called.
	for link, to := range map[string]string{"leaf:link.png": secret, "dir:link": outside} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(secret, filepath.Join(root, "hard:link.png")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"leaf:link.png", "dir:link/secret.png", "hard:link.png"} {
		if _, err := LoadWorkspaceImage(root, target); !errors.Is(err, treefile.ErrRefused) {
			t.Errorf("LoadWorkspaceImage(%q) err = %v, want treefile.ErrRefused", target, err)
		}
	}
}
