package devcouncil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestListDirFlatUsesOsRootAndRejectsSwapRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink swap test; Windows junction race test is in junction_windows_test.go")
	}
	f := newFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret_outside.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(f.root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "inside.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Baseline: listing sub succeeds and returns inside.txt.
	got := f.payload("devcouncil_list_dir", map[string]any{"path": "sub"})
	if count, _ := got["count"].(float64); count != 1 {
		t.Fatalf("baseline listDir(sub) count = %v, want 1", count)
	}

	// Swap sub for an escaping symlink between policy evaluation and flat listDir's
	// os.Root open: must fail closed and never leak secret_outside.txt.
	prev := beforeFlatListDir
	t.Cleanup(func() { beforeFlatListDir = prev })
	beforeFlatListDir = func() {
		if err := os.RemoveAll(sub); err != nil {
			t.Errorf("removing sub in race hook: %v", err)
			return
		}
		if err := os.Symlink(outside, sub); err != nil {
			t.Errorf("planting symlink in race hook: %v", err)
		}
	}

	res := f.call("devcouncil_list_dir", map[string]any{"path": "sub"})
	if !res.IsError {
		t.Fatalf("listDir succeeded after directory was swapped for escaping symlink: %s", res.Text)
	}
	if strings.Contains(res.Text, "secret_outside.txt") {
		t.Fatalf("listDir leaked external directory contents: %s", res.Text)
	}
}
