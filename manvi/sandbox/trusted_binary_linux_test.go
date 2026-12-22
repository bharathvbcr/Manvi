package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestResolveTrustedSandboxBinaryFindsNixOSAndOperatorPaths(t *testing.T) {
	root := t.TempDir()
	emptyDir := filepath.Join(root, "usr-bin")
	nixDir := filepath.Join(root, "run", "current-system", "sw", "bin")
	if err := os.MkdirAll(emptyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nixDir, 0o750); err != nil {
		t.Fatal(err)
	}
	nixBwrap := filepath.Join(nixDir, "bwrap")
	if err := execfiletest.WriteFile(nixBwrap, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	nixPasta := filepath.Join(nixDir, "pasta")
	if err := execfiletest.WriteFile(nixPasta, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}

	gotBwrap, err := ResolveTrustedSandboxBinary("bwrap", "", []string{emptyDir, nixDir})
	if err != nil {
		t.Fatalf("ResolveTrustedSandboxBinary(bwrap) error: %v", err)
	}
	if gotBwrap != nixBwrap {
		t.Fatalf("ResolveTrustedSandboxBinary(bwrap) = %q, want %q", gotBwrap, nixBwrap)
	}

	gotPasta, err := ResolveTrustedSandboxBinary("pasta", "", []string{emptyDir, nixDir})
	if err != nil {
		t.Fatalf("ResolveTrustedSandboxBinary(pasta) error: %v", err)
	}
	if gotPasta != nixPasta {
		t.Fatalf("ResolveTrustedSandboxBinary(pasta) = %q, want %q", gotPasta, nixPasta)
	}

	// Explicit operator-configured path takes precedence over searchDirs.
	customDir := filepath.Join(root, "opt", "sandbox", "bin")
	if err := os.MkdirAll(customDir, 0o750); err != nil {
		t.Fatal(err)
	}
	customBwrap := filepath.Join(customDir, "bwrap-custom")
	if err := execfiletest.WriteFile(customBwrap, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	gotCustom, err := ResolveTrustedSandboxBinary("bwrap", customBwrap, []string{nixDir})
	if err != nil {
		t.Fatalf("ResolveTrustedSandboxBinary(custom) error: %v", err)
	}
	if gotCustom != customBwrap {
		t.Fatalf("ResolveTrustedSandboxBinary(custom) = %q, want %q", gotCustom, customBwrap)
	}
}

func TestResolveTrustedSandboxBinaryRejectsUnsafeCandidatesAndIgnoresPATH(t *testing.T) {
	root := t.TempDir()

	// Directory candidate must be rejected.
	dirCandidate := filepath.Join(root, "dir-case")
	if err := os.MkdirAll(filepath.Join(dirCandidate, "bwrap"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveTrustedSandboxBinary("bwrap", "", []string{dirCandidate}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("expected directory rejection, got %v", err)
	}

	// Non-executable candidate must be rejected.
	noExecDir := filepath.Join(root, "noexec-case")
	if err := os.MkdirAll(noExecDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noExecDir, "bwrap"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveTrustedSandboxBinary("bwrap", "", []string{noExecDir}); err == nil || !strings.Contains(err.Error(), "not an executable") {
		t.Fatalf("expected non-executable rejection, got %v", err)
	}

	// Group-writable and world-writable candidates must be rejected.
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"group-writable", 0o775},
		{"world-writable", 0o777},
		{"other-writable", 0o757},
	} {
		d := filepath.Join(root, tc.name)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d, "bwrap")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), tc.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, tc.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveTrustedSandboxBinary("bwrap", "", []string{d}); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
			t.Fatalf("%s: expected writable rejection, got %v", tc.name, err)
		}
		// Explicitly configured writable path also fails closed without falling back.
		if _, err := ResolveTrustedSandboxBinary("bwrap", p, []string{}); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
			t.Fatalf("%s (explicit): expected writable rejection, got %v", tc.name, err)
		}
	}

	// Relative explicit path must be rejected.
	if _, err := ResolveTrustedSandboxBinary("bwrap", "relative/bwrap", nil); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("expected absolute path rejection, got %v", err)
	}

	// Ambient PATH must never be consulted.
	pathDir := filepath.Join(root, "ambient-path")
	if err := os.MkdirAll(pathDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := execfiletest.WriteFile(filepath.Join(pathDir, "bwrap"), []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathDir)
	emptyTrusted := filepath.Join(root, "empty-trusted")
	if err := os.MkdirAll(emptyTrusted, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveTrustedSandboxBinary("bwrap", "", []string{emptyTrusted}); err == nil {
		t.Fatal("ResolveTrustedSandboxBinary unexpectedly resolved binary from ambient PATH")
	}
}
