//go:build windows

package devcouncil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func createDevCouncilJunction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J unavailable: %v: %s", err, out)
	}
}

func TestWindowsListDirAndPinForOpBlockExternalJunction(t *testing.T) {
	f := newFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside_secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	junction := filepath.Join(f.root, "ext_j")
	createDevCouncilJunction(t, junction, outside)

	// Flat listDir must refuse the external junction.
	res := f.call("devcouncil_list_dir", map[string]any{"path": "ext_j"})
	if !res.IsError {
		t.Fatalf("listDir(ext_j) succeeded on external Windows junction: %s", res.Text)
	}
	if strings.Contains(res.Text, "outside_secret.txt") {
		t.Fatalf("listDir leaked external junction contents: %s", res.Text)
	}

	// pinForOp must refuse pinning through the external junction.
	if _, err := pinForOp(f.root, "ext_j/outside_secret.txt", "read"); err == nil {
		t.Fatalf("pinForOp succeeded through an external Windows junction")
	}
	if _, err := pinForOp(f.root, "ext_j/new.txt", "write"); err == nil {
		t.Fatalf("pinForOp(write) succeeded through an external Windows junction")
	}
}

func TestWindowsFlatListDirJunctionSwapRaceFailsClosed(t *testing.T) {
	f := newFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside_secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(f.root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "inside.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Probe mklink /J availability before arming the swap hook.
	probe := filepath.Join(t.TempDir(), "probe")
	createDevCouncilJunction(t, probe, outside)
	_ = os.Remove(probe)

	prev := beforeFlatListDir
	t.Cleanup(func() { beforeFlatListDir = prev })
	beforeFlatListDir = func() {
		if err := os.RemoveAll(sub); err != nil {
			t.Errorf("removing sub in swap hook: %v", err)
			return
		}
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", sub, outside).CombinedOutput(); err != nil {
			t.Errorf("planting junction in swap hook: %v: %s", err, out)
		}
	}

	res := f.call("devcouncil_list_dir", map[string]any{"path": "sub"})
	if !res.IsError {
		t.Fatalf("listDir succeeded after sub was swapped for an external junction: %s", res.Text)
	}
	if strings.Contains(res.Text, "outside_secret.txt") {
		t.Fatalf("listDir leaked external junction contents after swap: %s", res.Text)
	}
}
