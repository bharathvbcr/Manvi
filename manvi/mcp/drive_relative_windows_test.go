//go:build windows

package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestPathIsInsideDriveRelativeMatchingAndDifferingVolumes(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(repo, "sub"), outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	vol := filepath.VolumeName(repo)
	if vol == "" {
		t.Fatalf("expected non-empty volume name for %q", repo)
	}
	otherVol := "D:"
	if strings.EqualFold(vol, "D:") {
		otherVol = "C:"
	}

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	// Matching volume: when the volume's cwd is inside repo, vol+"config" is
	// inside repo and matches OS resolution via filepath.Abs.
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	mustInside(t, repo, vol+"config", true)
	mustInside(t, repo, vol+`sub\..\config`, true)
	mustInside(t, repo, vol+`..\outside`, false)

	// Differing volume: even while process cwd is inside repo on vol,
	// otherVol+"outside" resolves on otherVol and must be outside repo.
	mustInside(t, repo, otherVol+"outside", false)

	// Matching volume when the volume's cwd moves outside repo: vol+"config"
	// must now report outside.
	if err := os.Chdir(outside); err != nil {
		t.Fatal(err)
	}
	mustInside(t, repo, vol+"config", false)
}

func TestPathIsInsideDriveRelativeExplicitDriveCwd(t *testing.T) {
	orig := driveCwdFunc
	t.Cleanup(func() { driveCwdFunc = orig })

	// Drive D cwd inside D:\repo -> PathIsInside("D:\\repo", "D:config") is true.
	driveCwdFunc = func(vol string) (string, error) {
		if strings.EqualFold(vol, "D:") {
			return `D:\repo`, nil
		}
		return filepath.Abs(vol + ".")
	}
	mustInside(t, `D:\repo`, "D:config", true)
	mustInside(t, `C:\repo`, "D:outside", false)

	// Drive D cwd outside D:\repo -> PathIsInside("D:\\repo", "D:config") is false.
	driveCwdFunc = func(vol string) (string, error) {
		if strings.EqualFold(vol, "D:") {
			return `D:\elsewhere`, nil
		}
		return filepath.Abs(vol + ".")
	}
	mustInside(t, `D:\repo`, "D:config", false)

	// Failing drive cwd lookup must fail closed with an error.
	driveCwdFunc = func(string) (string, error) {
		return "", errors.New("drive lookup failed")
	}
	if inside, err := PathIsInside(`D:\repo`, "D:config"); err == nil {
		t.Fatalf("PathIsInside returned (%v, nil) when drive cwd lookup failed, want error", inside)
	}

	// Non-absolute drive cwd must fail closed with an error.
	driveCwdFunc = func(string) (string, error) {
		return "D:still-relative", nil
	}
	if inside, err := PathIsInside(`D:\repo`, "D:config"); err == nil {
		t.Fatalf("PathIsInside returned (%v, nil) for non-absolute drive cwd, want error", inside)
	}
}

func TestPathIsInsideDriveRelativeSymlinkTarget(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{repo, outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	vol := filepath.VolumeName(repo)
	otherVol := "D:"
	if strings.EqualFold(vol, "D:") {
		otherVol = "C:"
	}

	link := filepath.Join(repo, "escape-drive-rel")
	if err := os.Symlink(otherVol+"outside", link); err != nil {
		t.Skipf("symlinks unavailable on Windows runner: %v", err)
	}

	orig := driveCwdFunc
	t.Cleanup(func() { driveCwdFunc = orig })
	driveCwdFunc = func(v string) (string, error) {
		if strings.EqualFold(v, otherVol) {
			return otherVol + `\elsewhere`, nil
		}
		return filepath.Abs(v + ".")
	}

	mustInside(t, repo, filepath.Join(link, "f"), false)

	// Fail closed when the symlink's drive cwd lookup fails. That needs the
	// link to hold a drive-relative target; a Windows that stored it
	// resolved (absolute) leaves no drive to look up, and (false, nil) is then
	// the right answer, not a failed lookup read as clean.
	stored, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("readlink %s: %v", link, err)
	}
	if filepath.IsAbs(stored) || !strings.EqualFold(filepath.VolumeName(stored), otherVol) {
		t.Skipf("this Windows stored the drive-relative target %q as %q, so no link with a drive-relative target exists to resolve", otherVol+"outside", stored)
	}
	driveCwdFunc = func(string) (string, error) {
		return "", errors.New("drive lookup failed")
	}
	if inside, err := PathIsInside(repo, filepath.Join(link, "f")); err == nil {
		t.Fatalf("PathIsInside returned (%v, nil) when symlink drive cwd lookup failed, want error", inside)
	}
}

func TestWindowsGatesRejectRootedNotAbsolutePaths(t *testing.T) {
	root := t.TempDir()
	cases := []string{"D:config", `\x`, "/etc/passwd"}

	for _, bad := range cases {
		t.Run("workspaceWritableRoots/"+bad, func(t *testing.T) {
			m := NewManager(root)
			cfg := ServerConfig{
				Name:    "ws",
				Command: "cmd.exe",
				Origin:  OriginWorkspace,
				Sandbox: &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
					Posture:       sandbox.PostureContained,
					WritableRoots: []string{bad},
				}},
			}
			if _, err := m.workspaceWritableRoots(cfg); err == nil {
				t.Errorf("workspaceWritableRoots accepted %q", bad)
			}
			if err := m.register(cfg, OriginWorkspace, "mcp.json"); err == nil {
				t.Errorf("register accepted workspace writable root %q", bad)
			}
		})

		t.Run("workspaceCwd/"+bad, func(t *testing.T) {
			m := NewManager(root)
			if got := m.workspaceCwd(bad); got != bad {
				t.Errorf("workspaceCwd(%q) = %q, want %q (must not join onto root)", bad, got, bad)
			}
			cfg := ServerConfig{
				Name:    "ws",
				Command: "cmd.exe",
				Cwd:     bad,
				Origin:  OriginWorkspace,
			}
			if err := m.validateDeclaration(cfg); err == nil {
				t.Errorf("validateDeclaration accepted workspace cwd %q", bad)
			}
			if _, err := m.spawnCwd(cfg); err == nil {
				t.Errorf("spawnCwd accepted workspace cwd %q", bad)
			}
		})

		t.Run("expandPluginRoot/"+bad, func(t *testing.T) {
			cfg := ServerConfig{
				Name:    "plug",
				Command: "cmd.exe",
				Cwd:     bad,
			}
			if err := expandPluginRoot(&cfg, root); err == nil {
				t.Errorf("expandPluginRoot accepted plugin cwd %q", bad)
			}
		})
	}
}
