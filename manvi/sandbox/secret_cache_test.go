package sandbox

import (
	"context"
	"errors"
	"fmt"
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
}

type fakeDirWatcher struct {
	mu           sync.Mutex
	addErr       error
	addErrOn     map[string]error
	drainEvents  []watchEvent
	drainErr     error
	watchedDirs  map[string]bool
	closed       bool
	closeCount   int
}

func (m *countingMatcher) MatchAny(patterns []string, path string) (bool, error) {
	m.calls.Add(1)
	return m.inner.MatchAny(patterns, path)
}

func (m *countingMatcher) MatchAnyFold(patterns []string, path string) (bool, error) {
	m.calls.Add(1)
	return m.inner.MatchAnyFold(patterns, path)
}

func newFakeDirWatcher() *fakeDirWatcher {
	return &fakeDirWatcher{
		addErrOn:    make(map[string]error),
		watchedDirs: make(map[string]bool),
	}
}

func (f *fakeDirWatcher) AddDir(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.addErrOn[dir]; ok {
		return err
	}
	if f.addErr != nil {
		return f.addErr
	}
	f.watchedDirs[dir] = true
	return nil
}

func (f *fakeDirWatcher) RemoveDir(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.watchedDirs, dir)
	return nil
}

func (f *fakeDirWatcher) Drain() ([]watchEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.drainErr != nil {
		err := f.drainErr
		f.drainErr = nil
		return nil, err
	}
	out := f.drainEvents
	f.drainEvents = nil
	return out, nil
}

func (f *fakeDirWatcher) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	f.closeCount++
	return nil
}

func (f *fakeDirWatcher) push(ev watchEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drainEvents = append(f.drainEvents, ev)
}

func writeTestTree(t *testing.T, root string, files map[string]string) {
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

func assertParityWithFindSecretPaths(t *testing.T, root string, gotFiles, gotDirs []string) {
	t.Helper()
	wantFiles, wantDirs, err := FindSecretPaths(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths: %v", err)
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("secret files mismatch:\ngot:  %v\nwant: %v", gotFiles, wantFiles)
	}
	if !slices.Equal(gotDirs, wantDirs) {
		t.Fatalf("secret dirs mismatch:\ngot:  %v\nwant: %v", gotDirs, wantDirs)
	}
}

func countOpenFDs(t *testing.T) (int, bool) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return 0, false
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	return len(entries), true
}

func TestWatchedSecretCacheIdleZeroWalksAndZeroMatches(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("native OS directory watcher is only supported on linux/darwin, got %s", runtime.GOOS)
	}

	root := t.TempDir()
	writeTestTree(t, root, map[string]string{
		".env":             "SECRET=1\n",
		"secrets/key.txt":  "k\n",
		"src/app/main.go":  "package main\n",
		"pkg/util/util.go": "package util\n",
	})

	cm := &countingMatcher{inner: policy.GoMatcher}
	cache := NewWatchedSecretCache(root, cm)
	t.Cleanup(func() { _ = cache.Close() })

	ctx := context.Background()
	files1, dirs1, v1, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("initial SecretPaths: %v", err)
	}
	assertParityWithFindSecretPaths(t, root, files1, dirs1)
	if v1 == 0 {
		t.Fatal("expected non-zero version after warmup")
	}
	if cm.calls.Load() == 0 {
		t.Fatal("expected initial warmup to invoke matcher")
	}

	// Reset matcher count; steady-state idle calls must perform zero walks and zero MatchAnyFold calls.
	cm.calls.Store(0)
	const steadyCalls = 25
	for i := 0; i < steadyCalls; i++ {
		files, dirs, ver, err := cache.SecretPaths(ctx)
		if err != nil {
			t.Fatalf("steady SecretPaths #%d: %v", i, err)
		}
		if ver != v1 {
			t.Fatalf("steady call #%d version = %d, want %d", i, ver, v1)
		}
		if !slices.Equal(files, files1) || !slices.Equal(dirs, dirs1) {
			t.Fatalf("steady call #%d returned changed sets", i)
		}
	}
	if got := cm.calls.Load(); got != 0 {
		t.Fatalf("steady-state idle calls invoked MatchAnyFold %d times, want 0", got)
	}
	st := cache.Stats()
	if st.Degraded {
		t.Fatal("expected healthy watcher, got degraded")
	}
	if st.FullScans != 1 {
		t.Fatalf("FullScans = %d, want 1", st.FullScans)
	}
	if st.DirtyDirScans != 0 {
		t.Fatalf("DirtyDirScans = %d, want 0", st.DirtyDirScans)
	}
	if st.CacheHits != steadyCalls {
		t.Fatalf("CacheHits = %d, want %d", st.CacheHits, steadyCalls)
	}
}

func TestWatchedSecretCacheEventDrivenMutations(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("native OS directory watcher is only supported on linux/darwin, got %s", runtime.GOOS)
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTestTree(t, root, map[string]string{
		".env":            "A=1\n",
		"src/main.go":     "package main\n",
		"plain/notes.txt": "hello\n",
	})

	cache := NewWatchedSecretCache(root, nil)
	t.Cleanup(func() { _ = cache.Close() })

	ctx := context.Background()
	files, dirs, v1, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("warmup: %v", err)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)

	// 1. Mutate a non-secret file: dirty dir rescanned, no full scan, version unchanged.
	if err := os.WriteFile(filepath.Join(root, "src", "other.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache.Sync()
	files, dirs, v2, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after non-secret write: %v", err)
	}
	if v2 != v1 {
		t.Fatalf("version bumped on non-secret write: %d -> %d", v1, v2)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)
	if st := cache.Stats(); st.FullScans != 1 || st.DirtyDirScans == 0 {
		t.Fatalf("expected targeted dirty scan without full scan, stats=%+v", st)
	}

	// 2. Create a new secret file: detected immediately on next call.
	if err := os.WriteFile(filepath.Join(root, "src", "tls.key"), []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, dirs, v3, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after secret create: %v", err)
	}
	if v3 <= v2 {
		t.Fatalf("expected version increment on secret create: %d -> %d", v2, v3)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)
	if !slices.Contains(files, filepath.Join(root, "src", "tls.key")) {
		t.Fatalf("new secret file missing from %v", files)
	}

	// 3. Rename an ordinary file into a secret filename.
	if err := os.Rename(filepath.Join(root, "plain", "notes.txt"), filepath.Join(root, "plain", "server.pem")); err != nil {
		t.Fatal(err)
	}
	files, dirs, v4, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after rename to secret: %v", err)
	}
	if v4 <= v3 {
		t.Fatalf("expected version increment on secret rename: %d -> %d", v3, v4)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)

	// 4. Create nested directories with a secret file inside.
	nestedSecret := filepath.Join(root, "deep", "sub", "dir", ".env.prod")
	if err := os.MkdirAll(filepath.Dir(nestedSecret), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedSecret, []byte("TOKEN=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, dirs, v5, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after nested secret create: %v", err)
	}
	if v5 <= v4 {
		t.Fatalf("expected version increment on nested secret create: %d -> %d", v4, v5)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)

	// 5. Rename a directory containing a secret.
	if err := os.Rename(filepath.Join(root, "deep"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	files, dirs, v6, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after directory rename: %v", err)
	}
	if v6 <= v5 {
		t.Fatalf("expected version increment on directory rename: %d -> %d", v5, v6)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)

	// 6. Create a secret-named symlink (valid and dangling).
	if err := os.Symlink(filepath.Join(root, "src", "main.go"), filepath.Join(root, "link.key")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(root, "dangling.key")); err != nil {
		t.Fatal(err)
	}
	files, dirs, v7, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after symlink create: %v", err)
	}
	if v7 <= v6 {
		t.Fatalf("expected version increment on symlink create: %d -> %d", v6, v7)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)

	// 7. Delete a secret file.
	if err := os.Remove(filepath.Join(root, "src", "tls.key")); err != nil {
		t.Fatal(err)
	}
	files, dirs, v8, err := cache.SecretPaths(ctx)
	if err != nil {
		t.Fatalf("after secret remove: %v", err)
	}
	if v8 <= v7 {
		t.Fatalf("expected version increment on secret remove: %d -> %d", v7, v8)
	}
	assertParityWithFindSecretPaths(t, root, files, dirs)

	if st := cache.Stats(); st.FullScans != 1 || st.Degraded {
		t.Fatalf("expected zero full rescans during targeted mutations, stats=%+v", st)
	}
}

func TestWatchedSecretCacheFallbackOnOverflowAndWatchLimits(t *testing.T) {
	t.Run("overflow triggers full rescan", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeTestTree(t, root, map[string]string{".env": "A=1"})

		var watchers []*fakeDirWatcher
		cache := NewWatchedSecretCache(root, nil)
		cache.newWatcher = func(string) (dirWatcher, error) {
			fw := newFakeDirWatcher()
			watchers = append(watchers, fw)
			return fw, nil
		}
		t.Cleanup(func() { _ = cache.Close() })

		ctx := context.Background()
		files, dirs, v1, err := cache.SecretPaths(ctx)
		if err != nil {
			t.Fatalf("warmup: %v", err)
		}
		assertParityWithFindSecretPaths(t, root, files, dirs)

		// Create a secret without delivering a targeted dir event, then inject overflow.
		if err := os.WriteFile(filepath.Join(root, "new.key"), []byte("K"), 0o600); err != nil {
			t.Fatal(err)
		}
		watchers[0].push(watchEvent{kind: watchEventOverflow})

		files, dirs, v2, err := cache.SecretPaths(ctx)
		if err != nil {
			t.Fatalf("after overflow: %v", err)
		}
		if v2 <= v1 {
			t.Fatalf("expected version increment after overflow rescan: %d -> %d", v1, v2)
		}
		assertParityWithFindSecretPaths(t, root, files, dirs)
		if st := cache.Stats(); st.FullScans != 2 || st.Degraded {
			t.Fatalf("expected clean rebuild on overflow, stats=%+v", st)
		}
	})

	t.Run("watch limit on init degrades cleanly to FindSecretPaths", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeTestTree(t, root, map[string]string{".env": "A=1", "sub/a.go": "package a"})

		fw := newFakeDirWatcher()
		fw.addErrOn[filepath.Join(root, "sub")] = fmt.Errorf("%w: ENOSPC", ErrWatchLimit)

		cache := NewWatchedSecretCache(root, nil)
		cache.newWatcher = func(string) (dirWatcher, error) { return fw, nil }
		t.Cleanup(func() { _ = cache.Close() })

		ctx := context.Background()
		files, dirs, _, err := cache.SecretPaths(ctx)
		if err != nil {
			t.Fatalf("SecretPaths under watch limit: %v", err)
		}
		assertParityWithFindSecretPaths(t, root, files, dirs)
		if st := cache.Stats(); !st.Degraded {
			t.Fatalf("expected degraded mode after watch limit, stats=%+v", st)
		}
		if !fw.closed {
			t.Fatal("expected partial watcher to be closed on degradation")
		}

		// Subsequent secrets must still be found via FindSecretPaths fallback.
		if err := os.WriteFile(filepath.Join(root, "sub", "late.pem"), []byte("P"), 0o600); err != nil {
			t.Fatal(err)
		}
		files, dirs, _, err = cache.SecretPaths(ctx)
		if err != nil {
			t.Fatalf("degraded SecretPaths: %v", err)
		}
		assertParityWithFindSecretPaths(t, root, files, dirs)
	})

	t.Run("root invalidation and watcher errors fall back safely", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeTestTree(t, root, map[string]string{".env": "A=1"})

		var calls int
		var first *fakeDirWatcher
		cache := NewWatchedSecretCache(root, nil)
		cache.newWatcher = func(string) (dirWatcher, error) {
			calls++
			if calls == 1 {
				first = newFakeDirWatcher()
				return first, nil
			}
			return nil, errors.New("watcher unavailable")
		}
		t.Cleanup(func() { _ = cache.Close() })

		ctx := context.Background()
		if _, _, _, err := cache.SecretPaths(ctx); err != nil {
			t.Fatalf("warmup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, "after_err.key"), []byte("K"), 0o600); err != nil {
			t.Fatal(err)
		}
		first.push(watchEvent{kind: watchEventRootInvalidated})

		files, dirs, _, err := cache.SecretPaths(ctx)
		if err != nil {
			t.Fatalf("after root invalidation fallback: %v", err)
		}
		assertParityWithFindSecretPaths(t, root, files, dirs)
		if st := cache.Stats(); !st.Degraded {
			t.Fatalf("expected degraded mode when rebuild watcher fails, stats=%+v", st)
		}
	})
}

func TestWatchedSecretCacheCloseReleasesGoroutinesAndFDs(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("native OS directory watcher is only supported on linux/darwin, got %s", runtime.GOOS)
	}

	root := t.TempDir()
	writeTestTree(t, root, map[string]string{
		".env":      "A=1",
		"a/b/c.txt": "x",
		"d/e/f.txt": "y",
	})

	// Allow any background runtime goroutines to settle before taking baseline.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()
	baseFDs, hasFDs := countOpenFDs(t)

	for i := 0; i < 8; i++ {
		cache := NewWatchedSecretCache(root, nil)
		if _, _, _, err := cache.SecretPaths(context.Background()); err != nil {
			t.Fatalf("iteration %d SecretPaths: %v", i, err)
		}
		if err := cache.Close(); err != nil {
			t.Fatalf("iteration %d Close: %v", i, err)
		}
		// Idempotent second Close.
		if err := cache.Close(); err != nil {
			t.Fatalf("iteration %d second Close: %v", i, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines {
		t.Fatalf("goroutine leak detected: before=%d after=%d", baseGoroutines, after)
	}
	if hasFDs {
		afterFDs, ok := countOpenFDs(t)
		if ok && afterFDs > baseFDs {
			t.Fatalf("file descriptor leak detected: before=%d after=%d", baseFDs, afterFDs)
		}
	}
}
