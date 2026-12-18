package mcp

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveDriveRelativePreservesUncleanedRemainderAndFailsClosed(t *testing.T) {
	orig := driveCwdFunc
	t.Cleanup(func() { driveCwdFunc = orig })

	absDir := t.TempDir()
	sep := string(filepath.Separator)

	t.Run("prepends drive cwd without cleaning dotdot", func(t *testing.T) {
		driveCwdFunc = func(vol string) (string, error) {
			if vol != "D:" {
				t.Fatalf("driveCwdFunc got volume %q, want %q", vol, "D:")
			}
			return absDir, nil
		}
		got, err := resolveDriveRelative("D:", "sub"+sep+".."+sep+"config")
		if err != nil {
			t.Fatalf("resolveDriveRelative: %v", err)
		}
		want := absDir + sep + "sub" + sep + ".." + sep + "config"
		if strings.HasSuffix(absDir, sep) {
			want = absDir + "sub" + sep + ".." + sep + "config"
		}
		if got != want {
			t.Fatalf("resolveDriveRelative = %q, want %q", got, want)
		}
	})

	t.Run("empty remainder returns drive cwd", func(t *testing.T) {
		driveCwdFunc = func(string) (string, error) { return absDir, nil }
		got, err := resolveDriveRelative("D:", "")
		if err != nil {
			t.Fatalf("resolveDriveRelative: %v", err)
		}
		if got != absDir {
			t.Fatalf("resolveDriveRelative = %q, want %q", got, absDir)
		}
	})

	t.Run("drive cwd lookup error fails closed", func(t *testing.T) {
		boom := errors.New("drive unavailable")
		driveCwdFunc = func(string) (string, error) { return "", boom }
		if _, err := resolveDriveRelative("D:", "config"); !errors.Is(err, boom) {
			t.Fatalf("resolveDriveRelative error = %v, want %v", err, boom)
		}
	})

	t.Run("non-absolute drive cwd fails closed", func(t *testing.T) {
		driveCwdFunc = func(string) (string, error) { return "relative/dir", nil }
		if _, err := resolveDriveRelative("D:", "config"); err == nil {
			t.Fatal("resolveDriveRelative accepted a non-absolute drive cwd")
		}
	})
}
