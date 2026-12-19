package devcouncil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

func TestReadRefusalAtAndContainedRelRefuseQuotedTrailingDotAndControls(t *testing.T) {
	root := t.TempDir()
	// Create a normal file inside the repository so positive control works.
	if err := os.WriteFile(filepath.Join(root, "normal.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := &Registry{deps: Deps{Root: root}}

	// Adversarial probes FS-01..FS-03 plus preserved controls.
	refused := []string{
		`"id_rsa."/`,
		`".git."/`,
		`".devcouncil."/`,
		`.env.`,
		`C:.env`,
		`\\server\share\.env`,
		`.env::$DATA`,
	}
	for _, p := range refused {
		if why := readRefusalAt(root, p); why == "" {
			t.Errorf("readRefusalAt(root, %q) = \"\", want refusal", p)
		}
		if rel, ok := reg.containedRel(p); ok {
			t.Errorf("containedRel(%q) = (%q, true), want (_, false)", p, rel)
		}
	}

	// Normal file remains allowed and contained.
	if why := readRefusalAt(root, "normal.go"); why != "" {
		t.Errorf("readRefusalAt(root, %q) = %q, want \"\"", "normal.go", why)
	}
	if rel, ok := reg.containedRel("normal.go"); !ok || rel != "normal.go" {
		t.Errorf("containedRel(%q) = (%q, %v), want (%q, true)", "normal.go", rel, ok, "normal.go")
	}
}

func TestPathWithinAndLeaseShimDirHandleIrregularJunctions(t *testing.T) {
	origResolve := resolvePathFunc
	t.Cleanup(func() { resolvePathFunc = origResolve })

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "repo")
	repoBin := filepath.Join(root, "bin")
	outside := filepath.Join(base, "outside")
	outsideJunction := filepath.Join(outside, "junc-into-repo")
	for _, d := range []string{repoBin, outsideJunction} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("junction outside repo pointing inside repo is detected as within root", func(t *testing.T) {
		resolvePathFunc = func(p string) (string, error) {
			if filepath.Clean(p) == filepath.Clean(outsideJunction) {
				return repoBin, nil
			}
			return winpath.ResolvePath(p)
		}
		if !pathWithin(root, outsideJunction) {
			t.Fatalf("pathWithin(%q, %q) = false, want true when junction resolves inside root", root, outsideJunction)
		}
		t.Setenv("WAYLODE_LEASE_BIN", outsideJunction)
		t.Setenv("GITPULSE_LEASE_BIN", "")
		if got := leaseShimDir(root); got != "" {
			t.Fatalf("leaseShimDir(%q) = %q, want \"\" for junction into repo", root, got)
		}
	})

	t.Run("unresolvable ModeIrregular entry fails closed", func(t *testing.T) {
		resolvePathFunc = func(p string) (string, error) {
			if filepath.Clean(p) == filepath.Clean(outsideJunction) {
				return "", fmt.Errorf("%w: simulated irregular entry", winpath.ErrUnresolvableReparsePoint)
			}
			return winpath.ResolvePath(p)
		}
		if !pathWithin(root, outsideJunction) {
			t.Fatalf("pathWithin(%q, %q) = false, want true (fail closed) on unresolvable reparse point", root, outsideJunction)
		}
		t.Setenv("WAYLODE_LEASE_BIN", outsideJunction)
		t.Setenv("GITPULSE_LEASE_BIN", "")
		if got := leaseShimDir(root); got != "" {
			t.Fatalf("leaseShimDir(%q) = %q, want \"\" when reparse point cannot be resolved", root, got)
		}
	})
}
