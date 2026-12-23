package devcouncil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

func TestWindowsPathAliasRefusals(t *testing.T) {
	root := t.TempDir()
	r := &Registry{deps: Deps{Root: root}}

	// Quoted trailing-dot / trailing-space paths must be refused after
	// quote and slash stripping, alongside the existing malformed/Windows
	// spellings.
	refused := []string{
		`"id_rsa."/`,
		`".git."/`,
		`".devcouncil."/`,
		`"id_rsa "/`,
		`sub/"id_rsa."/`,
		`.env.`,
		`C:.env`,
		`\\server\share\.env`,
		`.env::$DATA`,
	}
	for _, p := range refused {
		if rule := readRefusalAt(root, p); rule == "" {
			t.Errorf("readRefusalAt(%q) = \"\", want refusal", p)
		}
		if rel, ok := r.containedRel(p); ok {
			t.Errorf("containedRel(%q) = (%q, true), want (_, false)", p, rel)
		}
	}

	// Ordinary repository-relative paths remain allowed.
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rule := readRefusalAt(root, "main.go"); rule != "" {
		t.Errorf("readRefusalAt(\"main.go\") = %q, want \"\"", rule)
	}
	if rel, ok := r.containedRel("main.go"); !ok || rel != "main.go" {
		t.Errorf("containedRel(\"main.go\") = (%q, %v), want (\"main.go\", true)", rel, ok)
	}
}

func TestPathWithinRejectsUnresolvedModeIrregular(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(outside, "junction")
	if err := os.Mkdir(junction, 0o750); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(junction, "bin")
	if err := os.Mkdir(child, 0o750); err != nil {
		t.Fatal(err)
	}

	origResolve := resolvePathFunc
	t.Cleanup(func() {
		resolvePathFunc = origResolve
	})

	// Simulate an unresolvable NTFS junction (os.ModeIrregular) at junction
	// or any path beneath it: winpath.ResolvePath returns ErrUnresolvableReparsePoint.
	cleanJunction := filepath.Clean(junction)
	resolvePathFunc = func(p string) (string, error) {
		cleanP := filepath.Clean(p)
		if cleanP == cleanJunction || strings.HasPrefix(cleanP, cleanJunction+string(filepath.Separator)) {
			return "", fmt.Errorf("test junction: %w", winpath.ErrUnresolvableReparsePoint)
		}
		return origResolve(p)
	}

	if !pathWithin(root, junction) {
		t.Fatalf("pathWithin(%q, %q) = false, want true (fail closed on unresolved ModeIrregular)", root, junction)
	}
	if !pathWithin(root, child) {
		t.Fatalf("pathWithin(%q, %q) = false, want true (fail closed on unresolved ModeIrregular ancestor)", root, child)
	}

	t.Setenv("WAYLODE_LEASE_BIN", junction)
	t.Setenv("GITPULSE_LEASE_BIN", "")
	if got := leaseShimDir(root); got != "" {
		t.Fatalf("leaseShimDir(%q) = %q, want \"\" when shim dir is an unresolved ModeIrregular entry", root, got)
	}
}
