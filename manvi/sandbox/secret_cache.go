package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// WatchedSecretCacheStats reports operational counters for a WatchedSecretCache.
type WatchedSecretCacheStats struct {
	FullScans     uint64
	DirtyDirScans uint64
	CacheHits     uint64
	Degraded      bool
	WatchedDirs   int
}

// WatchedSecretCache caches FindSecretPaths results for a repository root and
// keeps them synchronized via a recursive OS filesystem watcher.
//
// Steady-state calls to SecretPaths perform no filesystem traversal and no
// pattern matching when no workspace events arrived since the last call.
// On watcher initialization failure, watch-limit exhaustion, queue overflow,
// root rename/deletion, or watcher read error, it degrades fail-closed to
// FindSecretPaths.
type WatchedSecretCache struct {
	root       string
	matcher    policy.Matcher
	newWatcher func(realRoot string) (dirWatcher, error)

	mu                sync.Mutex
	closed            bool
	initialized       bool
	degraded          bool
	invalidated       bool
	realRoot          string
	watcher           dirWatcher
	dirs              map[string]*watchedDirState
	secretSymlinkDirs map[string]struct{}
	dirtyDirs         map[string]struct{}
	cachedFiles       []string
	cachedDirs        []string
	version           uint64
	entryCount        int

	fullScans     uint64
	dirtyDirScans uint64
	cacheHits     uint64
}

type watchedDirState struct {
	files      map[string]struct{}
	dirs       map[string]struct{}
	subdirs    map[string]struct{}
	entryCount int
	hasSymlink bool
}

type watchEventKind uint8

type watchEvent struct {
	kind watchEventKind
	dir  string
	err  error
}

type dirWatcher interface {
	AddDir(dir string) error
	RemoveDir(dir string) error
	Drain() ([]watchEvent, error)
	Close() error
}

const (
	watchEventDirDirty watchEventKind = iota
	watchEventOverflow
	watchEventRootInvalidated
	watchEventError
)

var (
	// ErrWatchLimit indicates OS watch descriptor or file descriptor exhaustion
	// (such as Linux ENOSPC or EMFILE/ENFILE).
	ErrWatchLimit = errors.New("sandbox: filesystem watch limit reached")
	// ErrWatcherUnsupported indicates this OS does not provide a native
	// directory watcher backend for WatchedSecretCache.
	ErrWatcherUnsupported = errors.New("sandbox: filesystem watcher unsupported on this OS")
)

// NewWatchedSecretCache creates a lazy WatchedSecretCache for root and m.
// No OS watcher is started until the first SecretPaths call.
func NewWatchedSecretCache(root string, m policy.Matcher) *WatchedSecretCache {
	if m == nil {
		m = policy.GoMatcher
	}
	return &WatchedSecretCache{
		root:       root,
		matcher:    m,
		newWatcher: newOSWatcher,
	}
}

// SecretPaths returns the sorted secret files, secret directories, and a
// monotonic version number that increments only when the secret set changes.
//
// When degraded to full FindSecretPaths walks, version is still bumped whenever
// the returned set differs from the previously observed set (or on first call).
func (c *WatchedSecretCache) SecretPaths(ctx context.Context) (files, dirs []string, version uint64, err error) {
	if cErr := ctx.Err(); cErr != nil {
		return nil, nil, 0, cErr
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return c.fullWalkFallbackLocked(ctx)
	}

	if !c.initialized {
		if err := c.initLocked(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, nil, 0, ctx.Err()
			}
			// Fail-closed: fall back to synchronous FindSecretPaths.
			c.closeWatcherLocked()
			c.degraded = true
			c.initialized = true
			return c.fullWalkFallbackLocked(ctx)
		}
		return slices.Clone(c.cachedFiles), slices.Clone(c.cachedDirs), c.version, nil
	}

	if c.degraded {
		return c.fullWalkFallbackLocked(ctx)
	}

	if err := c.drainWatcherLocked(); err != nil {
		c.invalidated = true
	}

	if c.invalidated {
		if err := c.rebuildLocked(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, nil, 0, ctx.Err()
			}
			c.closeWatcherLocked()
			c.degraded = true
			return c.fullWalkFallbackLocked(ctx)
		}
		return slices.Clone(c.cachedFiles), slices.Clone(c.cachedDirs), c.version, nil
	}

	if len(c.dirtyDirs) == 0 {
		c.cacheHits++
		return slices.Clone(c.cachedFiles), slices.Clone(c.cachedDirs), c.version, nil
	}

	if err := c.refreshDirtyLocked(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, nil, 0, ctx.Err()
		}
		// Any failure during incremental refresh (watch limit, race, root change)
		// falls back cleanly to a full FindSecretPaths walk.
		c.invalidated = true
		if rebuildErr := c.rebuildLocked(ctx); rebuildErr != nil {
			if ctx.Err() != nil {
				return nil, nil, 0, ctx.Err()
			}
			c.closeWatcherLocked()
			c.degraded = true
			return c.fullWalkFallbackLocked(ctx)
		}
	}

	return slices.Clone(c.cachedFiles), slices.Clone(c.cachedDirs), c.version, nil
}

// Sync drains any pending OS filesystem events into the cache's dirty set.
// Calling Sync immediately after a contained shell command exits reduces queue
// pressure and records mutations before the next command starts.
func (c *WatchedSecretCache) Sync() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.initialized || c.degraded || c.watcher == nil {
		return
	}
	if err := c.drainWatcherLocked(); err != nil {
		c.invalidated = true
	}
}

// Stats returns a snapshot of cache counters for diagnostics and testing.
func (c *WatchedSecretCache) Stats() WatchedSecretCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return WatchedSecretCacheStats{
		FullScans:     c.fullScans,
		DirtyDirScans: c.dirtyDirScans,
		CacheHits:     c.cacheHits,
		Degraded:      c.degraded,
		WatchedDirs:   len(c.dirs),
	}
}

// Close stops the background OS watcher and releases all file descriptors.
// Close is safe to call multiple times or before the watcher was ever started.
func (c *WatchedSecretCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.closeWatcherLocked()
}

func (c *WatchedSecretCache) closeWatcherLocked() error {
	var err error
	if c.watcher != nil {
		err = c.watcher.Close()
		c.watcher = nil
	}
	c.dirs = nil
	c.secretSymlinkDirs = nil
	c.dirtyDirs = nil
	c.entryCount = 0
	return err
}

func (c *WatchedSecretCache) initLocked(ctx context.Context) error {
	if err := c.rebuildLocked(ctx); err != nil {
		return err
	}
	c.initialized = true
	return nil
}

func (c *WatchedSecretCache) rebuildLocked(ctx context.Context) error {
	c.closeWatcherLocked()
	c.invalidated = false

	realRoot, err := filepath.EvalSymlinks(c.root)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", c.root, err)
	}
	w, err := c.newWatcher(realRoot)
	if err != nil {
		return err
	}
	c.realRoot = realRoot
	c.watcher = w
	c.dirs = make(map[string]*watchedDirState)
	c.secretSymlinkDirs = make(map[string]struct{})
	c.dirtyDirs = make(map[string]struct{})
	c.entryCount = 1 // count realRoot itself, matching filepath.WalkDir

	c.fullScans++
	if err := c.scanSubtreeLocked(ctx, realRoot); err != nil {
		_ = c.closeWatcherLocked()
		return err
	}
	c.recomputeSnapshotLocked()
	return nil
}

func (c *WatchedSecretCache) fullWalkFallbackLocked(ctx context.Context) (files, dirs []string, version uint64, err error) {
	c.fullScans++
	files, dirs, err = FindSecretPaths(ctx, c.root, c.matcher)
	if err != nil {
		return nil, nil, 0, err
	}
	if c.version == 0 || !slices.Equal(c.cachedFiles, files) || !slices.Equal(c.cachedDirs, dirs) {
		c.cachedFiles = slices.Clone(files)
		c.cachedDirs = slices.Clone(dirs)
		c.version++
	}
	return files, dirs, c.version, nil
}

func (c *WatchedSecretCache) drainWatcherLocked() error {
	if c.watcher == nil {
		return errors.New("sandbox: watcher is nil")
	}
	events, err := c.watcher.Drain()
	if err != nil {
		return err
	}
	for _, ev := range events {
		switch ev.kind {
		case watchEventOverflow, watchEventRootInvalidated, watchEventError:
			c.invalidated = true
		case watchEventDirDirty:
			if ev.dir != "" {
				c.dirtyDirs[ev.dir] = struct{}{}
			}
		}
	}
	return nil
}

func (c *WatchedSecretCache) refreshDirtyLocked(ctx context.Context) error {
	if len(c.secretSymlinkDirs) > 0 {
		for dir := range c.secretSymlinkDirs {
			c.dirtyDirs[dir] = struct{}{}
		}
	}
	dirty := make([]string, 0, len(c.dirtyDirs))
	for dir := range c.dirtyDirs {
		dirty = append(dirty, dir)
	}
	clear(c.dirtyDirs)

	// Process parent directories before child directories so removed or
	// recreated subtrees are reconciled top-down.
	sort.Slice(dirty, func(i, j int) bool {
		if len(dirty[i]) != len(dirty[j]) {
			return len(dirty[i]) < len(dirty[j])
		}
		return dirty[i] < dirty[j]
	})

	for _, dir := range dirty {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		if dir != c.realRoot {
			if _, tracked := c.dirs[dir]; !tracked {
				continue
			}
		}
		if err := c.rescanDirLocked(ctx, dir); err != nil {
			return err
		}
	}

	c.recomputeSnapshotLocked()
	return nil
}

func (c *WatchedSecretCache) scanSubtreeLocked(ctx context.Context, startDir string) error {
	queue := []string{startDir}
	for len(queue) > 0 {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		dir := queue[0]
		queue = queue[1:]

		// Add watch BEFORE ReadDir so any mutation after ReadDir is captured.
		if err := c.watcher.AddDir(dir); err != nil {
			return err
		}
		state, err := c.scanSingleDirLocked(ctx, dir)
		if err != nil {
			return err
		}
		c.setDirStateLocked(dir, state)
		for sub := range state.subdirs {
			queue = append(queue, sub)
		}
	}
	return nil
}

func (c *WatchedSecretCache) rescanDirLocked(ctx context.Context, dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			if dir == c.realRoot {
				return fmt.Errorf("root %s disappeared: %w", dir, err)
			}
			c.pruneSubtreeLocked(dir)
			return nil
		}
		return err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("watched path %s is no longer a directory", dir)
	}

	// Ensure watch is active (handles directory delete-and-recreate on same path).
	if err := c.watcher.AddDir(dir); err != nil {
		return err
	}

	c.dirtyDirScans++
	newState, err := c.scanSingleDirLocked(ctx, dir)
	if err != nil {
		return err
	}

	oldState := c.dirs[dir]
	var removedSubs []string
	var addedSubs []string
	if oldState != nil {
		for sub := range oldState.subdirs {
			if _, stillPresent := newState.subdirs[sub]; !stillPresent {
				removedSubs = append(removedSubs, sub)
			}
		}
		for sub := range newState.subdirs {
			if _, existed := oldState.subdirs[sub]; !existed {
				addedSubs = append(addedSubs, sub)
			}
		}
	} else {
		for sub := range newState.subdirs {
			addedSubs = append(addedSubs, sub)
		}
	}

	c.setDirStateLocked(dir, newState)

	for _, sub := range removedSubs {
		c.pruneSubtreeLocked(sub)
	}
	for _, sub := range addedSubs {
		if err := c.scanSubtreeLocked(ctx, sub); err != nil {
			return err
		}
	}
	return nil
}

func (c *WatchedSecretCache) setDirStateLocked(dir string, state *watchedDirState) {
	if old, ok := c.dirs[dir]; ok {
		c.entryCount -= old.entryCount
	}
	c.dirs[dir] = state
	c.entryCount += state.entryCount
	if state.hasSymlink {
		c.secretSymlinkDirs[dir] = struct{}{}
	} else {
		delete(c.secretSymlinkDirs, dir)
	}
}

func (c *WatchedSecretCache) pruneSubtreeLocked(dir string) {
	prefix := dir + string(filepath.Separator)
	var toRemove []string
	for tracked := range c.dirs {
		if tracked == dir || strings.HasPrefix(tracked, prefix) {
			toRemove = append(toRemove, tracked)
		}
	}
	for _, tracked := range toRemove {
		if old, ok := c.dirs[tracked]; ok {
			c.entryCount -= old.entryCount
			delete(c.dirs, tracked)
		}
		delete(c.secretSymlinkDirs, tracked)
		delete(c.dirtyDirs, tracked)
		if c.watcher != nil {
			_ = c.watcher.RemoveDir(tracked)
		}
	}
}

func (c *WatchedSecretCache) scanSingleDirLocked(ctx context.Context, dir string) (*watchedDirState, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}

	state := &watchedDirState{
		files:      make(map[string]struct{}),
		dirs:       make(map[string]struct{}),
		subdirs:    make(map[string]struct{}),
		entryCount: len(entries),
	}

	// Enforce the same maxContainmentWalk ceiling as FindSecretPaths.
	oldCount := 0
	if prev, ok := c.dirs[dir]; ok {
		oldCount = prev.entryCount
	}
	if c.entryCount-oldCount+len(entries) > maxContainmentWalk {
		return nil, fmt.Errorf("more than %d entries under %s", maxContainmentWalk, c.realRoot)
	}

	for i, d := range entries {
		if i%1024 == 0 {
			if cErr := ctx.Err(); cErr != nil {
				return nil, cErr
			}
		}
		fullPath := filepath.Join(dir, d.Name())
		rel, rErr := filepath.Rel(c.realRoot, fullPath)
		if rErr != nil || rel == "." {
			if rErr != nil {
				return nil, rErr
			}
			continue
		}
		rel = filepath.ToSlash(rel)

		switch {
		case d.Type()&fs.ModeSymlink != 0:
			hit, mErr := c.matcher.MatchAnyFold(policy.SecretPathPatterns, rel)
			if mErr != nil {
				return nil, mErr
			}
			if !hit {
				continue
			}
			state.hasSymlink = true
			target, lErr := filepath.EvalSymlinks(fullPath)
			if lErr != nil {
				state.files[fullPath] = struct{}{}
				continue
			}
			info, sErr := os.Stat(target)
			if sErr != nil {
				return nil, sErr
			}
			if info.IsDir() {
				state.dirs[target] = struct{}{}
			} else {
				state.files[target] = struct{}{}
			}
		case d.IsDir():
			if rel == ".git/objects" {
				continue
			}
			hit, mErr := c.matcher.MatchAnyFold(policy.SecretPathPatterns, rel+"/"+subtreeProbe)
			if mErr != nil {
				return nil, mErr
			}
			if hit {
				state.dirs[fullPath] = struct{}{}
				continue
			}
			state.subdirs[fullPath] = struct{}{}
		default:
			hit, mErr := c.matcher.MatchAnyFold(policy.SecretPathPatterns, rel)
			if mErr != nil {
				return nil, mErr
			}
			if hit {
				state.files[fullPath] = struct{}{}
			}
		}
	}

	return state, nil
}

func (c *WatchedSecretCache) recomputeSnapshotLocked() {
	fileSet := make(map[string]bool)
	dirSet := make(map[string]bool)
	for _, st := range c.dirs {
		for f := range st.files {
			fileSet[f] = true
		}
		for d := range st.dirs {
			dirSet[d] = true
		}
	}
	files := sortedMapKeys(fileSet)
	dirs := sortedMapKeys(dirSet)
	if c.version == 0 || !slices.Equal(c.cachedFiles, files) || !slices.Equal(c.cachedDirs, dirs) {
		c.cachedFiles = files
		c.cachedDirs = dirs
		c.version++
	}
}
