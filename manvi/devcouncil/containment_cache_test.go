package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestRegistryContainmentReusesSecretCacheAndProfile(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("directory stamp caching is only active on linux and darwin")
	}

	oldLookup := containmentLookup
	t.Cleanup(func() { containmentLookup = oldLookup })
	containmentLookup = func() (string, error) { return "/usr/bin/sandbox-exec", nil }

	var lastSpec sandbox.WorkspaceSpec
	oldWrap := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = oldWrap })
	workspaceWrapCommand = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		lastSpec = spec
		return &sandbox.WrappedCommand{Argv: append([]string{"/usr/bin/bwrap", "--"}, argv...)}, nil
	}

	f := newFixture(t)
	writeTree(t, f.root, map[string]string{
		".env":            "TOKEN=1\n",
		"pkgA/a.go":       "package a\n",
		"pkgB/b.go":       "package b\n",
		"secrets/key.txt": "secret\n",
	})
	base := time.Now().Add(-10 * time.Hour)
	for _, dir := range []string{
		f.root,
		filepath.Join(f.root, "pkgA"),
		filepath.Join(f.root, "pkgB"),
		filepath.Join(f.root, "secrets"),
	} {
		if err := os.Chtimes(dir, base, base); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().Add(time.Hour)
	f.reg.secretCache.Now = func() time.Time { return now }
	f.reg.deps.ExecContainment = ContainmentSecrets

	ctx := context.Background()
	wrapped1, err := f.reg.containedShellArgv(ctx, "echo one")
	if err != nil {
		t.Fatalf("first containedShellArgv (secrets): %v", err)
	}
	argv1 := wrapped1.Argv
	st1 := f.reg.secretCache.Stats()
	if st1.FullWalks != 1 {
		t.Fatalf("expected 1 full walk on first call, got %d", st1.FullWalks)
	}
	if builds := f.reg.seatbeltCache.builds.Load(); builds != 1 {
		t.Fatalf("expected 1 seatbelt profile build, got %d", builds)
	}

	// Verify exact parity with uncached containArgv.
	uncachedArgv, err := containArgv(ctx, f.root, f.reg.matcher(), nil, []string{"sh", "-c", "echo one"})
	if err != nil {
		t.Fatalf("uncached containArgv: %v", err)
	}
	if !slices.Equal(argv1, uncachedArgv) {
		t.Fatalf("cached containArgv differs from uncached:\ncached:   %q\nuncached: %q", argv1, uncachedArgv)
	}

	// Second call in secrets mode: zero full walks, zero dir rescans, zero match calls, cached profile reused.
	wrapped2, err := f.reg.containedShellArgv(ctx, "echo two")
	if err != nil {
		t.Fatalf("second containedShellArgv (secrets): %v", err)
	}
	argv2 := wrapped2.Argv
	st2 := f.reg.secretCache.Stats()
	if st2.FullWalks != 1 || st2.DirScans != st1.DirScans || st2.MatchCalls != st1.MatchCalls {
		t.Fatalf("expected zero rescans on unchanged tree: before=%+v after=%+v", st1, st2)
	}
	if builds := f.reg.seatbeltCache.builds.Load(); builds != 1 {
		t.Fatalf("expected cached seatbelt profile to be reused, got %d builds", builds)
	}
	if argv2[2] != argv1[2] {
		t.Fatalf("expected identical seatbelt profile across unchanged calls")
	}

	// Switch to workspace mode on the same Registry: shares the same SecretPathCache!
	f.reg.deps.ExecContainment = ContainmentWorkspace
	if _, err := f.reg.containedShellArgv(ctx, "echo three"); err != nil {
		t.Fatalf("containedShellArgv (workspace): %v", err)
	}
	st3 := f.reg.secretCache.Stats()
	if st3.FullWalks != 1 || st3.DirScans != st1.DirScans || st3.MatchCalls != st1.MatchCalls {
		t.Fatalf("expected workspace mode to reuse shared SecretPathCache: before=%+v after=%+v", st1, st3)
	}
	if len(lastSpec.RepoSecretFiles) == 0 || len(lastSpec.RepoSecretDirs) == 0 {
		t.Fatalf("expected workspace spec to carry discovered secrets, got files=%v dirs=%v",
			lastSpec.RepoSecretFiles, lastSpec.RepoSecretDirs)
	}

	// Add a non-secret file in pkgB: only pkgB rescanned, seatbelt profile revision unchanged.
	writeTree(t, f.root, map[string]string{"pkgB/extra.go": "package b\n"})
	now = time.Now().Add(2 * time.Hour)
	f.reg.deps.ExecContainment = ContainmentSecrets
	if _, err := f.reg.containedShellArgv(ctx, "echo four"); err != nil {
		t.Fatalf("containedShellArgv after non-secret edit: %v", err)
	}
	st4 := f.reg.secretCache.Stats()
	if st4.DirScans-st3.DirScans != 1 {
		t.Fatalf("expected exactly 1 dir rescan for pkgB, got %d", st4.DirScans-st3.DirScans)
	}
	if builds := f.reg.seatbeltCache.builds.Load(); builds != 1 {
		t.Fatalf("expected seatbelt profile not to rebuild when secret set is unchanged, got %d builds", builds)
	}

	// Add a new secret file in pkgA: only pkgA rescanned, seatbelt profile rebuilt with new secret.
	newSecret := filepath.Join(f.root, "pkgA", "server.key")
	if err := os.WriteFile(newSecret, []byte("SECRET-KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	realNewSecret, err := filepath.EvalSymlinks(newSecret)
	if err != nil {
		t.Fatal(err)
	}
	now = time.Now().Add(3 * time.Hour)
	wrapped5, err := f.reg.containedShellArgv(ctx, "echo five")
	if err != nil {
		t.Fatalf("containedShellArgv after adding secret: %v", err)
	}
	argv5 := wrapped5.Argv
	st5 := f.reg.secretCache.Stats()
	if st5.DirScans-st4.DirScans != 1 {
		t.Fatalf("expected exactly 1 dir rescan for pkgA, got %d", st5.DirScans-st4.DirScans)
	}
	if builds := f.reg.seatbeltCache.builds.Load(); builds != 2 {
		t.Fatalf("expected seatbelt profile to rebuild on secret change, got %d builds", builds)
	}
	if !strings.Contains(argv5[2], realNewSecret) {
		t.Fatalf("rebuilt seatbelt profile missing newly added secret %q:\n%s", realNewSecret, argv5[2])
	}
}
