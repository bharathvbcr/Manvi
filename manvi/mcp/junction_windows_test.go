//go:build windows

package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPathIsInsideResolvesWindowsNTFSJunction(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{repo, outside} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	juncOut := filepath.Join(repo, "junc-out")
	juncIn := filepath.Join(outside, "junc-in")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", juncOut, outside).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable on this host: %v (%s)", err, out)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", juncIn, repo).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s -> %s failed: %v (%s)", juncIn, repo, err, out)
	}

	mustInside(t, repo, filepath.Join(juncOut, "secret.txt"), false)
	mustInside(t, repo, filepath.Join(juncIn, "mcp-trust.json"), true)
}
