//go:build windows

package devcouncil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestContainedRelRejectsRootedNotAbsolutePaths(t *testing.T) {
	root := t.TempDir()
	// Create a file under root/x so a mistaken filepath.Join(root, `\x`) or
	// filepath.Join(cwd, `\x`) would find a real file if unguarded.
	if err := os.WriteFile(filepath.Join(root, "x"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Registry{deps: Deps{Root: root}}

	for _, bad := range []string{"D:config", `\x`, "/etc/passwd"} {
		if rel, ok := r.containedRel(bad); ok {
			t.Errorf("containedRel(%q) = (%q, true), want (_, false)", bad, rel)
		}
	}
}
