//go:build windows

package devcouncil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func createListDirJunction(t *testing.T, link, target string) {
	t.Helper()
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s failed: %v\n%s", link, target, err, out)
	}
}

func TestListDirFlatRefusesExternalWindowsJunction(t *testing.T) {
	f := newFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "host-secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	junc := filepath.Join(f.root, "ext-link")
	createListDirJunction(t, junc, outside)

	res := f.call("devcouncil_list_dir", map[string]any{
		"path":      "ext-link",
		"recursive": false,
	})
	if !res.IsError {
		t.Fatalf("devcouncil_list_dir(recursive=false) listed external directory behind Windows junction: %s", res.Text)
	}
	if strings.Contains(res.Text, "host-secret.txt") {
		t.Fatalf("error response leaked external filename: %s", res.Text)
	}
	if !strings.Contains(strings.ToLower(res.Text), "outside") && !strings.Contains(strings.ToLower(res.Text), "escapes") {
		t.Errorf("expected containment error for external junction, got: %s", res.Text)
	}
}

func TestListDirFlatAllowsInRepoWindowsJunction(t *testing.T) {
	f := newFixture(t)
	target := filepath.Join(f.root, "crates", "local-crate")
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "Cargo.toml"), []byte("[package]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	junc := filepath.Join(f.root, "linked-crate")
	createListDirJunction(t, junc, target)

	got := f.payload("devcouncil_list_dir", map[string]any{
		"path":      "linked-crate",
		"recursive": false,
	})
	count, _ := got["count"].(float64)
	if count != 1 {
		t.Fatalf("list_dir on in-repo junction returned count=%v, want 1 (%v)", count, got)
	}
}
