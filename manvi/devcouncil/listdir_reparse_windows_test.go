//go:build windows

package devcouncil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func createWindowsJunction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("creating a Windows directory junction failed: %v: %s", err, out)
	}
}

func TestListDirFlatRefusesWindowsDirectoryJunction(t *testing.T) {
	f := newFixture(t)

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "external.txt"), []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outside, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "nested", "secret.txt"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	internal := filepath.Join(f.root, "internal")
	if err := os.MkdirAll(internal, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(internal, "ok.txt"), []byte("inside\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extJunction := filepath.Join(f.root, "ext_junction")
	intJunction := filepath.Join(f.root, "int_junction")
	createWindowsJunction(t, extJunction, outside)
	createWindowsJunction(t, intJunction, internal)

	for _, target := range []string{"ext_junction", "ext_junction/nested", "int_junction"} {
		res := f.call("devcouncil_list_dir", map[string]any{"path": target})
		if !res.IsError {
			t.Errorf("devcouncil_list_dir(%q) succeeded with %q, want containment error", target, res.Text)
			continue
		}
		if !strings.Contains(strings.ToLower(res.Text), "reparse") {
			t.Errorf("devcouncil_list_dir(%q) error = %q, want explanation mentioning Windows reparse points/junctions", target, res.Text)
		}
	}

	// Ordinary directory listing still succeeds.
	okRes := f.payload("devcouncil_list_dir", map[string]any{"path": "internal"})
	count, _ := okRes["count"].(float64)
	if count != 1 {
		t.Fatalf("devcouncil_list_dir(internal) count = %v, want 1", count)
	}
}
