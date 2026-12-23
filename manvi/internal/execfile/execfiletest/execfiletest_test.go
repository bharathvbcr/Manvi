package execfiletest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile"
)

func TestWriteFileIsRunnableByItsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stub.bat")
	// Replacing a file that was not runnable must make it runnable too.
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !execfile.Runnable(path, info) {
		t.Errorf("%s has mode %v, which this platform would not run", path, info.Mode())
	}
	if extra := info.Mode().Perm() & 0o077; execfile.Extensions() == nil && extra != 0 {
		t.Errorf("mode %v gives group or others %v", info.Mode(), extra)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "new" {
		t.Errorf("content = %q, %v; want %q", got, err, "new")
	}
}
