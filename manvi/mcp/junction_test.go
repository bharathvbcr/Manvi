package mcp

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

type fakeJunctionInfo struct {
	name string
}

func (f fakeJunctionInfo) Name() string       { return f.name }
func (f fakeJunctionInfo) Size() int64        { return 0 }
func (f fakeJunctionInfo) Mode() fs.FileMode  { return os.ModeIrregular | 0o755 }
func (f fakeJunctionInfo) ModTime() time.Time { return time.Time{} }
func (f fakeJunctionInfo) IsDir() bool        { return false }
func (f fakeJunctionInfo) Sys() any           { return nil }

func TestResolveExistingAndPathIsInsideHandleModeIrregularJunctions(t *testing.T) {
	origLstat := lstatFunc
	origResolve := resolveReparsePointFunc
	t.Cleanup(func() {
		lstatFunc = origLstat
		resolveReparsePointFunc = origResolve
	})

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	juncOut := filepath.Join(repo, "junc-out")
	juncIn := filepath.Join(outside, "junc-in")
	for _, d := range []string{juncOut, juncIn} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	lstatFunc = func(p string) (os.FileInfo, error) {
		switch filepath.Clean(p) {
		case filepath.Clean(juncOut):
			return fakeJunctionInfo{name: "junc-out"}, nil
		case filepath.Clean(juncIn):
			return fakeJunctionInfo{name: "junc-in"}, nil
		default:
			return os.Lstat(p)
		}
	}

	t.Run("bidirectional junction resolution", func(t *testing.T) {
		resolveReparsePointFunc = func(p string) (string, error) {
			switch filepath.Clean(p) {
			case filepath.Clean(juncOut):
				return outside, nil
			case filepath.Clean(juncIn):
				return repo, nil
			default:
				return "", winpath.ErrUnresolvableReparsePoint
			}
		}

		// Junction inside repo pointing outside must resolve outside.
		gotOut, err := resolveExisting(filepath.Join(juncOut, "secret.txt"))
		if err != nil {
			t.Fatalf("resolveExisting(juncOut): %v", err)
		}
		wantOut := filepath.Join(outside, "secret.txt")
		if gotOut != wantOut {
			t.Fatalf("resolveExisting(juncOut) = %q, want %q", gotOut, wantOut)
		}
		if inside, err := PathIsInside(repo, filepath.Join(juncOut, "secret.txt")); err != nil || inside {
			t.Fatalf("PathIsInside(repo, juncOut/secret.txt) = (%v, %v), want (false, nil)", inside, err)
		}

		// Junction outside repo pointing inside must resolve inside.
		gotIn, err := resolveExisting(filepath.Join(juncIn, "mcp-trust.json"))
		if err != nil {
			t.Fatalf("resolveExisting(juncIn): %v", err)
		}
		wantIn := filepath.Join(repo, "mcp-trust.json")
		if gotIn != wantIn {
			t.Fatalf("resolveExisting(juncIn) = %q, want %q", gotIn, wantIn)
		}
		if inside, err := PathIsInside(repo, filepath.Join(juncIn, "mcp-trust.json")); err != nil || !inside {
			t.Fatalf("PathIsInside(repo, juncIn/mcp-trust.json) = (%v, %v), want (true, nil)", inside, err)
		}
	})

	t.Run("unresolvable ModeIrregular fails closed", func(t *testing.T) {
		resolveReparsePointFunc = func(string) (string, error) {
			return "", winpath.ErrUnresolvableReparsePoint
		}
		if _, err := resolveExisting(filepath.Join(juncOut, "file")); !errors.Is(err, winpath.ErrUnresolvableReparsePoint) {
			t.Fatalf("resolveExisting(unresolvable) err = %v, want ErrUnresolvableReparsePoint", err)
		}
		if inside, err := PathIsInside(repo, filepath.Join(juncOut, "file")); err == nil {
			t.Fatalf("PathIsInside(unresolvable) = (%v, nil), want non-nil error", inside)
		}
	})
}
