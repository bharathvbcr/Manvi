package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

type countingMatcher struct {
	inner policy.Matcher
	calls atomic.Int64
	err   error
}

func (m *countingMatcher) MatchAny(patterns []string, name string) (bool, error) {
	m.calls.Add(1)
	if m.err != nil {
		return false, m.err
	}
	return m.inner.MatchAny(patterns, name)
}

func (m *countingMatcher) MatchAnyFold(patterns []string, name string) (bool, error) {
	m.calls.Add(1)
	if m.err != nil {
		return false, m.err
	}
	return m.inner.MatchAnyFold(patterns, name)
}

// nonComparableMatcher is a value-type Matcher containing a func field so its
// dynamic type is not comparable as a Go map key.
type nonComparableMatcher struct {
	fn func([]string, string) (bool, error)
}

func (m nonComparableMatcher) MatchAny(patterns []string, name string) (bool, error) {
	return m.fn(patterns, name)
}

func (m nonComparableMatcher) MatchAnyFold(patterns []string, name string) (bool, error) {
	return m.fn(patterns, name)
}

func writeTestFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// settleDirs backdates each directory's mtime to ts so subsequent real
// filesystem mutations (which set mtime to wall-clock now) always produce a
// distinct dirStamp even when tests advance cache.Now past the 2-second
// coarse-clock slack window within a single kernel timer tick.
func settleDirs(t *testing.T, ts time.Time, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.Chtimes(d, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
}

func assertParityWithUncached(t *testing.T, cache *SecretPathCache, root string, m policy.Matcher) (files, dirs []string, rev uint64) {
	t.Helper()
	ctx := context.Background()
	wantFiles, wantDirs, err := FindSecretPaths(ctx, root, m)
	if err != nil {
		t.Fatalf("uncached FindSecretPaths: %v", err)
	}
	gotFiles, gotDirs, rev, err := cache.FindSecretPathsWithRevision(ctx, root, m)
	if err != nil {
		t.Fatalf("cached FindSecretPathsWithRevision: %v", err)
	}
	if !slices.Equal(gotFiles, wantFiles) || !slices.Equal(gotDirs, wantDirs) {
		t.Fatalf("cache parity mismatch:\ngot  files=%v dirs=%v\nwant files=%v dirs=%v",
			gotFiles, gotDirs, wantFiles, wantDirs)
	}
	return gotFiles, gotDirs, rev
}

func TestSecretPathCacheMatchesUncachedParity(t *testing.T) {
	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		".env":                        "SECRET=1\n",
		"README.md":                   "hello\n",
		"secrets/vault.txt":           "secret\n",
		"src/lib/util.go":             "package lib\n",
		"deploy/server.key":           "key\n",
		"node_modules/pkg/.env":       "nested-secret\n",
		".git/objects/ab/123456":      "obj\n",
		".git/config":                 "[core]\n",
		"targets/real_secret.txt":     "payload\n",
		"targets/real_dir/inside.txt": "inside\n",
	})
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(root, "targets/real_secret.txt"), filepath.Join(root, "link.pem")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "targets/real_dir"), filepath.Join(root, "dirlink.key")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "does/not/exist"), filepath.Join(root, "dangling.pem")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "README.md"), filepath.Join(root, "ordinary_link.txt")); err != nil {
			t.Fatal(err)
		}
	}

	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return time.Now().Add(time.Hour) }

	// First call populates cache; second call hits cache.
	_, _, rev1 := assertParityWithUncached(t, cache, root, nil)
	_, _, rev2 := assertParityWithUncached(t, cache, root, nil)
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if rev1 == 0 || rev1 != rev2 {
			t.Fatalf("expected stable non-zero revision on unchanged tree, got rev1=%d rev2=%d", rev1, rev2)
		}
	}
}

func TestSecretPathCacheSkipsUnchangedDirectories(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("directory stamp caching is only active on linux and darwin")
	}
	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		".env":            "A=1\n",
		"pkgA/a.go":       "package a\n",
		"pkgB/b.go":       "package b\n",
		"pkgB/sub/c.go":   "package sub\n",
		"pkgC/server.key": "key\n",
		"secrets/x.txt":   "secret\n",
	})

	cm := &countingMatcher{inner: policy.GoMatcher}
	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return time.Now().Add(time.Hour) }

	// First lookup performs one full walk and scans every non-secret directory.
	gotFiles1, gotDirs1, rev1, err := cache.FindSecretPathsWithRevision(context.Background(), root, cm)
	if err != nil {
		t.Fatalf("first cached lookup: %v", err)
	}
	st1 := cache.Stats()
	if st1.FullWalks != 1 {
		t.Fatalf("expected 1 full walk, got %d", st1.FullWalks)
	}
	if st1.DirScans == 0 || st1.MatchCalls == 0 {
		t.Fatalf("expected non-zero initial DirScans and MatchCalls, got %+v", st1)
	}
	matcherCallsAfterFirst := cm.calls.Load()

	// Second lookup on unchanged settled tree must not re-read or re-match any directory.
	gotFiles2, gotDirs2, rev2, err := cache.FindSecretPathsWithRevision(context.Background(), root, cm)
	if err != nil {
		t.Fatalf("second cached lookup: %v", err)
	}
	if !slices.Equal(gotFiles1, gotFiles2) || !slices.Equal(gotDirs1, gotDirs2) {
		t.Fatalf("second lookup differed: %v/%v vs %v/%v", gotFiles2, gotDirs2, gotFiles1, gotDirs1)
	}
	st2 := cache.Stats()
	if rev2 != rev1 {
		t.Fatalf("revision changed on unchanged tree: %d -> %d", rev1, rev2)
	}
	if st2.FullWalks != 1 {
		t.Fatalf("expected no additional full walks, got %d", st2.FullWalks)
	}
	if st2.DirScans != st1.DirScans {
		t.Fatalf("unchanged directory was re-read: DirScans %d -> %d", st1.DirScans, st2.DirScans)
	}
	if st2.MatchCalls != st1.MatchCalls {
		t.Fatalf("unchanged directory was re-matched: MatchCalls %d -> %d", st1.MatchCalls, st2.MatchCalls)
	}
	if cm.calls.Load() != matcherCallsAfterFirst {
		t.Fatalf("matcher was called again on unchanged tree: %d -> %d", matcherCallsAfterFirst, cm.calls.Load())
	}
	if st2.DirHits <= st1.DirHits {
		t.Fatalf("expected DirHits to increase on cache hit, got %+v -> %+v", st1, st2)
	}
}

func TestSecretPathCacheIncrementalInvalidation(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("directory stamp caching is only active on linux and darwin")
	}
	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		"pkgA/a.go": "package a\n",
		"pkgB/b.go": "package b\n",
		"pkgC/c.go": "package c\n",
		"pkgD/d.go": "package d\n",
	})

	base := time.Now().Add(-10 * time.Hour)
	settleDirs(t, base,
		root,
		filepath.Join(root, "pkgA"),
		filepath.Join(root, "pkgB"),
		filepath.Join(root, "pkgC"),
		filepath.Join(root, "pkgD"),
	)

	now := time.Now().Add(time.Hour)
	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return now }

	// Populate cache (5 dirs: root, pkgA, pkgB, pkgC, pkgD).
	files0, _, rev0 := assertParityWithUncached(t, cache, root, nil)
	if len(files0) != 0 {
		t.Fatalf("expected 0 initial secret files, got %v", files0)
	}
	st0 := cache.Stats()
	if st0.DirScans != 5 {
		t.Fatalf("expected 5 initial dir scans, got %d", st0.DirScans)
	}

	// 1. Add a secret file in pkgA: only pkgA should be rescanned.
	writeTestFiles(t, root, map[string]string{"pkgA/.env": "TOKEN=1\n"})
	settleDirs(t, base.Add(time.Hour), filepath.Join(root, "pkgA"))
	now = time.Now().Add(2 * time.Hour)
	files1, _, rev1 := assertParityWithUncached(t, cache, root, nil)
	st1 := cache.Stats()
	if st1.DirScans-st0.DirScans != 1 {
		t.Fatalf("expected exactly 1 dir rescan for pkgA, got %d", st1.DirScans-st0.DirScans)
	}
	if rev1 == rev0 {
		t.Fatalf("expected revision to advance after adding secret file")
	}
	if len(files1) != 1 {
		t.Fatalf("expected 1 secret file, got %v", files1)
	}

	// 2. Add a non-secret file in pkgB: only pkgB should be rescanned, revision unchanged.
	writeTestFiles(t, root, map[string]string{"pkgB/other.go": "package b\n"})
	now = time.Now().Add(3 * time.Hour)
	_, _, rev2 := assertParityWithUncached(t, cache, root, nil)
	st2 := cache.Stats()
	if st2.DirScans-st1.DirScans != 1 {
		t.Fatalf("expected exactly 1 dir rescan for pkgB, got %d", st2.DirScans-st1.DirScans)
	}
	if rev2 != rev1 {
		t.Fatalf("expected revision to remain %d when secret set is unchanged, got %d", rev1, rev2)
	}

	// 3. Rename secret file from pkgA/.env to pkgC/server.key.
	if err := os.Rename(filepath.Join(root, "pkgA/.env"), filepath.Join(root, "pkgC/server.key")); err != nil {
		t.Fatal(err)
	}
	settleDirs(t, base.Add(2*time.Hour), filepath.Join(root, "pkgC"))
	now = time.Now().Add(4 * time.Hour)
	files3, _, rev3 := assertParityWithUncached(t, cache, root, nil)
	st3 := cache.Stats()
	if st3.DirScans-st2.DirScans != 2 {
		t.Fatalf("expected exactly 2 dir rescans (pkgA and pkgC), got %d", st3.DirScans-st2.DirScans)
	}
	if len(files3) != 1 || rev3 == rev2 {
		t.Fatalf("expected 1 secret file and new revision after renaming secret file, got files=%v rev=%d (prev %d)", files3, rev3, rev2)
	}

	// 4. Remove the secret file from pkgC.
	if err := os.Remove(filepath.Join(root, "pkgC/server.key")); err != nil {
		t.Fatal(err)
	}
	now = time.Now().Add(5 * time.Hour)
	files4, _, rev4 := assertParityWithUncached(t, cache, root, nil)
	st4 := cache.Stats()
	if st4.DirScans-st3.DirScans != 1 {
		t.Fatalf("expected exactly 1 dir rescan for pkgC, got %d", st4.DirScans-st3.DirScans)
	}
	if len(files4) != 0 || rev4 == rev3 {
		t.Fatalf("expected empty secret set and new revision, got files=%v rev=%d (prev %d)", files4, rev4, rev3)
	}
}

func TestSecretPathCacheSymlinkTargetMutation(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("directory stamp caching is only active on linux and darwin")
	}
	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		"dirA/ok.txt":     "ok\n",
		"dirB/target.txt": "secret-payload\n",
	})
	linkPath := filepath.Join(root, "dirA", ".env")
	targetPath := filepath.Join(root, "dirB", "target.txt")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Fatal(err)
	}

	base := time.Now().Add(-10 * time.Hour)
	settleDirs(t, base, root, filepath.Join(root, "dirA"), filepath.Join(root, "dirB"))

	now := time.Now().Add(time.Hour)
	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return now }

	// Initial scan resolves dirA/.env -> dirB/target.txt.
	_, _, rev1 := assertParityWithUncached(t, cache, root, nil)
	st1 := cache.Stats()

	// Remove target.txt without modifying dirA: dirA/.env becomes dangling.
	if err := os.Remove(targetPath); err != nil {
		t.Fatal(err)
	}
	settleDirs(t, base.Add(time.Hour), filepath.Join(root, "dirB"))
	now = time.Now().Add(2 * time.Hour)
	_, _, rev2 := assertParityWithUncached(t, cache, root, nil)
	if rev2 == rev1 {
		t.Fatalf("expected revision to advance when symlink became dangling")
	}

	// Replace target.txt with a directory without modifying dirA: dirA/.env now points to a dir.
	if err := os.Mkdir(targetPath, 0o750); err != nil {
		t.Fatal(err)
	}
	now = time.Now().Add(3 * time.Hour)
	_, dirs3, rev3 := assertParityWithUncached(t, cache, root, nil)
	if rev3 == rev2 || len(dirs3) != 1 {
		t.Fatalf("expected symlink target dir to be denied and revision updated, got dirs=%v rev=%d", dirs3, rev3)
	}

	// dirA itself was never rescanned across the external target mutations.
	st3 := cache.Stats()
	if st3.DirScans-st1.DirScans > 3 {
		t.Fatalf("expected only dirB rescans, got %d extra scans", st3.DirScans-st1.DirScans)
	}
}

func TestSecretPathCacheCoarseClockSlack(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("directory stamp caching is only active on linux and darwin")
	}
	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		"pkg/a.go": "package pkg\n",
	})

	// Clock is at real time.Now(), so freshly created dirs fall inside the 2s slack.
	now := time.Now()
	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return now }

	assertParityWithUncached(t, cache, root, nil)
	st1 := cache.Stats()

	// Second lookup while still within the 2-second slack must rescan fresh dirs.
	assertParityWithUncached(t, cache, root, nil)
	st2 := cache.Stats()
	if st2.DirScans <= st1.DirScans {
		t.Fatalf("expected fresh directories within 2s slack to be rescanned: %+v -> %+v", st1, st2)
	}

	// Advance clock past 2s slack: one rescan clears fresh=false, then next lookup hits cache.
	now = time.Now().Add(time.Hour)
	assertParityWithUncached(t, cache, root, nil)
	st3 := cache.Stats()

	assertParityWithUncached(t, cache, root, nil)
	st4 := cache.Stats()
	if st4.DirScans != st3.DirScans {
		t.Fatalf("expected settled directories past 2s slack to hit cache: %+v -> %+v", st3, st4)
	}
}

func TestSecretPathCacheFailClosed(t *testing.T) {
	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return time.Now().Add(time.Hour) }

	// 1. Missing root fails closed.
	if _, _, err := cache.FindSecretPaths(context.Background(), filepath.Join(t.TempDir(), "missing"), nil); err == nil {
		t.Fatal("expected error for missing root")
	}

	// 2. Cancelled context fails closed.
	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{"a.txt": "x"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := cache.FindSecretPaths(ctx, root, nil); err == nil {
		t.Fatal("expected error for cancelled context")
	}

	// 3. Matcher error fails closed. The stateless walk (every platform without
	// directory stamps, Windows among them) consults the matcher only for names
	// its pattern prefilter lets through, so the tree needs one: with a.txt
	// alone the matcher is never asked and there is no error to fail closed on.
	writeTestFiles(t, root, map[string]string{".env": "x"})
	errMatcher := &countingMatcher{inner: policy.GoMatcher, err: errors.New("boom")}
	if _, _, err := cache.FindSecretPaths(context.Background(), root, errMatcher); err == nil {
		t.Fatal("expected error when matcher fails")
	}

	// 4. Entry count limit (maxContainmentWalk) fails closed on cached platforms.
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		bounded := NewSecretPathCache()
		bounded.maxEntries = 3
		bounded.Now = func() time.Time { return time.Now().Add(time.Hour) }
		limitRoot := t.TempDir()
		writeTestFiles(t, limitRoot, map[string]string{
			"f1.txt": "1",
			"f2.txt": "2",
			"f3.txt": "3",
		})
		if _, _, err := bounded.FindSecretPaths(context.Background(), limitRoot, nil); err == nil {
			t.Fatal("expected error when entry count exceeds maxEntries")
		}
	}

	// 5. Unreadable directory fails closed on incremental rescan.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		permRoot := t.TempDir()
		sub := filepath.Join(permRoot, "sub")
		writeTestFiles(t, permRoot, map[string]string{"sub/a.txt": "1"})
		permCache := NewSecretPathCache()
		now := time.Now().Add(time.Hour)
		permCache.Now = func() time.Time { return now }
		if _, _, err := permCache.FindSecretPaths(context.Background(), permRoot, nil); err != nil {
			t.Fatalf("initial scan: %v", err)
		}
		if err := os.Chmod(sub, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o750) }) //nolint:gosec // G302: a directory must be searchable again so TempDir can remove it
		now = time.Now().Add(2 * time.Hour)
		if _, _, err := permCache.FindSecretPaths(context.Background(), permRoot, nil); err == nil {
			t.Fatal("expected fail-closed error when cached directory becomes unreadable")
		}
	}
}

func TestSecretPathCacheConcurrentAndMatchers(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	writeTestFiles(t, root1, map[string]string{".env": "1", "src/a.go": "package src"})
	writeTestFiles(t, root2, map[string]string{"deploy/k.pem": "2", "src/b.go": "package src"})

	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return time.Now().Add(time.Hour) }

	// Concurrent lookups on both roots should be race-free and return exact results.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := root1
			if idx%2 == 1 {
				r = root2
			}
			for j := 0; j < 10; j++ {
				if _, _, err := cache.FindSecretPaths(context.Background(), r, nil); err != nil {
					t.Errorf("concurrent FindSecretPaths(%s): %v", r, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	// Non-comparable custom matcher must not panic and must still return exact results.
	ncm := nonComparableMatcher{fn: policy.GoMatcher.MatchAnyFold}
	wantFiles, wantDirs, err := FindSecretPaths(context.Background(), root1, ncm)
	if err != nil {
		t.Fatal(err)
	}
	gotFiles, gotDirs, rev, err := cache.FindSecretPathsWithRevision(context.Background(), root1, ncm)
	if err != nil {
		t.Fatalf("non-comparable matcher failed: %v", err)
	}
	if rev != 0 {
		t.Fatalf("expected rev=0 for uncacheable non-comparable matcher, got %d", rev)
	}
	if !slices.Equal(gotFiles, wantFiles) || !slices.Equal(gotDirs, wantDirs) {
		t.Fatalf("non-comparable matcher mismatch: got %v/%v want %v/%v", gotFiles, gotDirs, wantFiles, wantDirs)
	}
}

func TestSecretPathCache_ParityWithStatelessOnSymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}

	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		"vault/token.txt":       "TOP-SECRET\n",
		"ordinary.txt":          "hello\n",
		"nested/vault2/key.txt": "ANOTHER-SECRET\n",
	})

	// Symlinked secret directory: secrets -> ./vault (SC-04).
	if err := os.Symlink("./vault", filepath.Join(root, "secrets")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink matching subtreeProbe pattern.
	if err := os.Symlink("./does-not-exist", filepath.Join(root, "nested", "secrets")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink matching file pattern.
	if err := os.Symlink("./missing.pem", filepath.Join(root, "dangling.pem")); err != nil {
		t.Fatal(err)
	}
	// Symlink matching only subtreeProbe (not file pattern) pointing to a regular file:
	// must NOT be denied as a file or dir.
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "ordinary.txt"), filepath.Join(root, "sub", "secrets")); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	wantFiles, wantDirs, err := FindSecretPathsWithOptions(ctx, root, nil, SecretWalkOptions{})
	if err != nil {
		t.Fatalf("FindSecretPathsWithOptions: %v", err)
	}

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	wantVaultDir := filepath.Join(realRoot, "vault")
	if !slices.Contains(wantDirs, wantVaultDir) {
		t.Fatalf("stateless FindSecretPathsWithOptions missed symlinked secret dir %q: dirs=%v", wantVaultDir, wantDirs)
	}

	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return time.Now().Add(time.Hour) }

	// Cold walk parity.
	gotFiles1, gotDirs1, err := cache.FindSecretPaths(ctx, root, nil)
	if err != nil {
		t.Fatalf("cache.FindSecretPaths (cold): %v", err)
	}
	if !slices.Equal(gotFiles1, wantFiles) || !slices.Equal(gotDirs1, wantDirs) {
		t.Fatalf("cold cache parity mismatch:\ngot  files=%v dirs=%v\nwant files=%v dirs=%v",
			gotFiles1, gotDirs1, wantFiles, wantDirs)
	}

	// Warm walk parity (exercises reResolveEntrySymlinks).
	gotFiles2, gotDirs2, err := cache.FindSecretPaths(ctx, root, nil)
	if err != nil {
		t.Fatalf("cache.FindSecretPaths (warm): %v", err)
	}
	if !slices.Equal(gotFiles2, wantFiles) || !slices.Equal(gotDirs2, wantDirs) {
		t.Fatalf("warm cache parity mismatch:\ngot  files=%v dirs=%v\nwant files=%v dirs=%v",
			gotFiles2, gotDirs2, wantFiles, wantDirs)
	}
}
