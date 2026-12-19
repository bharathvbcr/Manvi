package mcp

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

type fakeIrregularInfo struct {
	name string
}

func (f fakeIrregularInfo) Name() string       { return f.name }
func (f fakeIrregularInfo) Size() int64        { return 0 }
func (f fakeIrregularInfo) Mode() fs.FileMode  { return os.ModeIrregular | os.ModeDir | 0o755 }
func (f fakeIrregularInfo) ModTime() time.Time { return time.Time{} }
func (f fakeIrregularInfo) IsDir() bool        { return true }
func (f fakeIrregularInfo) Sys() any           { return nil }

func TestResolveExistingFailsClosedOnUnresolvedModeIrregular(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	junction := filepath.Join(repo, "junction")
	for _, d := range []string{repo, outside, junction} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	origLstat := lstatFunc
	origResolve := resolveReparsePointFunc
	t.Cleanup(func() {
		lstatFunc = origLstat
		resolveReparsePointFunc = origResolve
	})

	lstatFunc = func(p string) (os.FileInfo, error) {
		if filepath.Clean(p) == filepath.Clean(junction) {
			return fakeIrregularInfo{name: "junction"}, nil
		}
		return origLstat(p)
	}
	// Simulate an unresolvable ModeIrregular reparse point: fail closed.
	resolveReparsePointFunc = func(p string) (string, error) {
		if filepath.Clean(p) == filepath.Clean(junction) {
			return "", winpath.ErrUnresolvableReparsePoint
		}
		return origResolve(p)
	}

	if got, err := resolveExisting(filepath.Join(junction, "secret.txt")); err == nil {
		t.Fatalf("resolveExisting on unresolved ModeIrregular = %q, nil; want error", got)
	}
	if inside, err := PathIsInside(repo, filepath.Join(junction, "secret.txt")); err == nil {
		t.Fatalf("PathIsInside on unresolved ModeIrregular = %v, nil; want error", inside)
	}

	// When ResolveReparsePoint resolves the irregular entry to a target,
	// resolution succeeds and reflects the resolved target.
	resolveReparsePointFunc = func(p string) (string, error) {
		if filepath.Clean(p) == filepath.Clean(junction) {
			return outside, nil
		}
		return origResolve(p)
	}
	got, err := resolveExisting(filepath.Join(junction, "secret.txt"))
	if err != nil {
		t.Fatalf("resolveExisting on resolved ModeIrregular returned error: %v", err)
	}
	want := filepath.Join(outside, "secret.txt")
	if got != want {
		t.Fatalf("resolveExisting = %q, want %q", got, want)
	}
}
