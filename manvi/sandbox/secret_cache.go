package sandbox

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// dirStamp holds the metadata fields read from a single Lstat of a directory.
// Any change to the directory's entries, permissions, or replacement by a
// different object changes at least one of these fields.
type dirStamp struct {
	dev, ino     uint64
	mode         uint32
	mtime, ctime int64
}

// SecretPathCacheStats reports cumulative cache activity.
type SecretPathCacheStats struct {
	FullWalks  uint64
	DirScans   uint64
	DirHits    uint64
	MatchCalls uint64
}

type secretCacheKey struct {
	realRoot string
	matcher  policy.Matcher
}

type secretSymlink struct {
	path    string
	fileHit bool
}

type cachedDir struct {
	relPath              string // "" for root, slash-separated relative path otherwise
	absPath              string
	stamp                dirStamp
	fresh                bool
	entryCount           int
	secretFiles          []string
	secretDirs           []string
	secretSymlinks       []secretSymlink
	resolvedSymlinkFiles []string
	resolvedSymlinkDirs  []string
	childDirs            []string
}

type secretCacheEntry struct {
	mu                sync.Mutex
	initialized       bool
	dirs              map[string]*cachedDir
	files             []string
	secretDirs        []string
	hasSecretSymlinks bool
	rev               uint64
}

// SecretPathCache caches per-directory secret path discovery results keyed by
// resolved repository root and matcher identity. Subsequent lookups validate
// cached directory metadata stamps in parallel and rescan only directories
// whose stamp changed, disappeared, failed Lstat, or fell within the 2-second
// coarse-clock slack window.
//
// The zero value is ready to use and safe for concurrent use by multiple
// goroutines.
type SecretPathCache struct {
	// Now returns the clock used for evaluating the 2-second coarse-clock
	// slack window. When nil, time.Now is used.
	Now func() time.Time

	// maxEntries overrides maxContainmentWalk when > 0 (used by tests).
	maxEntries int

	mu      sync.Mutex
	nextRev uint64
	entries map[secretCacheKey]*secretCacheEntry

	fullWalks  atomic.Uint64
	dirScans   atomic.Uint64
	dirHits    atomic.Uint64
	matchCalls atomic.Uint64
}

const (
	// secretStampSlack matches the 2-second coarse-clock safety window in
	// devcouncil/treesnap.go: any directory whose mtime or ctime is within
	// this window of the scan or lookup start is treated as fresh and
	// rescanned rather than trusted from cache.
	secretStampSlack = 2 * time.Second

	// secretCacheWorkers bounds the parallel Lstat worker pool used to
	// validate cached directory stamps, matching grepRefusalWorkers.
	secretCacheWorkers = 8
)

// NewSecretPathCache returns an initialized SecretPathCache.
func NewSecretPathCache() *SecretPathCache {
	return &SecretPathCache{}
}

// Stats returns a point-in-time snapshot of cumulative cache counters.
func (c *SecretPathCache) Stats() SecretPathCacheStats {
	return SecretPathCacheStats{
		FullWalks:  c.fullWalks.Load(),
		DirScans:   c.dirScans.Load(),
		DirHits:    c.dirHits.Load(),
		MatchCalls: c.matchCalls.Load(),
	}
}

func (c *SecretPathCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *SecretPathCache) entryLimit() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return maxContainmentWalk
}

func (c *SecretPathCache) allocRev() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextRev++
	return c.nextRev
}

func (c *SecretPathCache) getEntry(key secretCacheKey) *secretCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[secretCacheKey]*secretCacheEntry)
	}
	e, ok := c.entries[key]
	if !ok {
		e = &secretCacheEntry{}
		c.entries[key] = e
	}
	return e
}

func matcherComparable(m policy.Matcher) bool {
	t := reflect.TypeOf(m)
	return t != nil && t.Comparable()
}

// FindSecretPaths returns repository paths matching policy.SecretPathPatterns,
// reusing cached per-directory discovery state for unchanged directories.
func (c *SecretPathCache) FindSecretPaths(ctx context.Context, root string, m policy.Matcher) (files, dirs []string, err error) {
	files, dirs, _, err = c.FindSecretPathsWithRevision(ctx, root, m)
	return files, dirs, err
}

// FindSecretPathsWithRevision behaves like FindSecretPaths and additionally
// returns a cache revision number that changes whenever the discovered secret
// file or directory set changes. A revision of 0 indicates that caching was
// bypassed (e.g., on platforms without reliable directory stamps or with a
// non-comparable matcher) and callers must not cache derived artifacts by it.
func (c *SecretPathCache) FindSecretPathsWithRevision(ctx context.Context, root string, m policy.Matcher) (files, dirs []string, rev uint64, err error) {
	if m == nil {
		m = policy.GoMatcher
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("resolving %s: %w", root, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, fmt.Errorf("enumerating secret files under %s: %w", root, err)
	}

	// Fall back to the stateless walk when the platform lacks reliable stamps,
	// when root is not a directory, or when the matcher type cannot be keyed.
	if _, isDir, ok := lstatDirStamp(realRoot); !ok || !isDir || !matcherComparable(m) {
		c.fullWalks.Add(1)
		files, dirs, err = FindSecretPaths(ctx, root, m)
		return files, dirs, 0, err
	}

	entry := c.getEntry(secretCacheKey{realRoot: realRoot, matcher: m})
	entry.mu.Lock()
	defer entry.mu.Unlock()

	lookupStart := c.now()
	lookupLimit := lookupStart.Add(-secretStampSlack).UnixNano()

	if !entry.initialized {
		c.fullWalks.Add(1)
		newDirs, newFiles, newSecretDirs, hasLinks, wErr := c.buildTree(ctx, realRoot, m, lookupStart, nil)
		if wErr != nil {
			return nil, nil, 0, fmt.Errorf("enumerating secret files under %s: %w", root, wErr)
		}
		entry.initialized = true
		entry.dirs = newDirs
		entry.files = newFiles
		entry.secretDirs = newSecretDirs
		entry.hasSecretSymlinks = hasLinks
		entry.rev = c.allocRev()
		return slices.Clone(entry.files), slices.Clone(entry.secretDirs), entry.rev, nil
	}

	// Validate all cached directory stamps in parallel.
	allDirs := make([]*cachedDir, 0, len(entry.dirs))
	for _, d := range entry.dirs {
		allDirs = append(allDirs, d)
	}
	validFlags := make([]bool, len(allDirs))
	parallelEachDir(len(allDirs), func(i int) {
		d := allDirs[i]
		if d.fresh {
			return
		}
		st, isDir, ok := lstatDirStamp(d.absPath)
		if !ok || !isDir {
			return
		}
		if st != d.stamp {
			return
		}
		if st.mtime >= lookupLimit || st.ctime >= lookupLimit {
			return
		}
		validFlags[i] = true
	})
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, fmt.Errorf("enumerating secret files under %s: %w", root, err)
	}

	validSet := make(map[string]*cachedDir, len(allDirs))
	allValid := true
	for i, d := range allDirs {
		if validFlags[i] {
			validSet[d.relPath] = d
		} else {
			allValid = false
		}
	}

	if allValid {
		for range allDirs {
			c.dirHits.Add(1)
		}
		if !entry.hasSecretSymlinks {
			return slices.Clone(entry.files), slices.Clone(entry.secretDirs), entry.rev, nil
		}
		// Re-resolve matched symlinks in case an external target changed
		// without modifying the symlink's parent directory.
		newFiles, newSecretDirs, rErr := reResolveEntrySymlinks(allDirs)
		if rErr != nil {
			return nil, nil, 0, fmt.Errorf("enumerating secret files under %s: %w", root, rErr)
		}
		if !slices.Equal(entry.files, newFiles) || !slices.Equal(entry.secretDirs, newSecretDirs) {
			entry.files = newFiles
			entry.secretDirs = newSecretDirs
			entry.rev = c.allocRev()
		}
		return slices.Clone(entry.files), slices.Clone(entry.secretDirs), entry.rev, nil
	}

	// Incremental rescan: reuse valid cached directories and rescan only
	// directories whose stamp changed, disappeared, failed Lstat, fell within
	// the slack window, or were newly created.
	newDirs, newFiles, newSecretDirs, hasLinks, wErr := c.buildTree(ctx, realRoot, m, lookupStart, validSet)
	if wErr != nil {
		return nil, nil, 0, fmt.Errorf("enumerating secret files under %s: %w", root, wErr)
	}
	entry.dirs = newDirs
	entry.hasSecretSymlinks = hasLinks
	if !slices.Equal(entry.files, newFiles) || !slices.Equal(entry.secretDirs, newSecretDirs) {
		entry.files = newFiles
		entry.secretDirs = newSecretDirs
		entry.rev = c.allocRev()
	}
	return slices.Clone(entry.files), slices.Clone(entry.secretDirs), entry.rev, nil
}

func (c *SecretPathCache) buildTree(
	ctx context.Context,
	realRoot string,
	m policy.Matcher,
	scanStart time.Time,
	validSet map[string]*cachedDir,
) (newDirs map[string]*cachedDir, files, dirs []string, hasLinks bool, err error) {
	limit := c.entryLimit()
	seen := 1 // root itself, matching filepath.WalkDir's root visit
	if seen > limit {
		return nil, nil, nil, false, fmt.Errorf("more than %d entries under %s", limit, realRoot)
	}

	newDirs = make(map[string]*cachedDir, max(len(validSet), 16))
	fileSet := map[string]bool{}
	dirSet := map[string]bool{}

	var visit func(relDir string) error
	visit = func(relDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var cd *cachedDir
		if cached, ok := validSet[relDir]; ok {
			c.dirHits.Add(1)
			seen += cached.entryCount
			if seen > limit {
				return fmt.Errorf("more than %d entries under %s", limit, realRoot)
			}
			if len(cached.secretSymlinks) > 0 {
				sFiles, sDirs, sErr := resolveSecretSymlinks(cached.secretSymlinks)
				if sErr != nil {
					return sErr
				}
				copied := *cached
				copied.resolvedSymlinkFiles = sFiles
				copied.resolvedSymlinkDirs = sDirs
				cd = &copied
			} else {
				cd = cached
			}
		} else {
			var sErr error
			cd, sErr = c.scanDir(ctx, realRoot, relDir, m, scanStart, &seen, limit)
			if sErr != nil {
				return sErr
			}
		}
		newDirs[relDir] = cd
		for _, f := range cd.secretFiles {
			fileSet[f] = true
		}
		for _, d := range cd.secretDirs {
			dirSet[d] = true
		}
		if len(cd.secretSymlinks) > 0 {
			hasLinks = true
			for _, f := range cd.resolvedSymlinkFiles {
				fileSet[f] = true
			}
			for _, d := range cd.resolvedSymlinkDirs {
				dirSet[d] = true
			}
		}
		for _, childRel := range cd.childDirs {
			if err := visit(childRel); err != nil {
				return err
			}
		}
		return nil
	}

	if err := visit(""); err != nil {
		return nil, nil, nil, false, err
	}
	return newDirs, sortedMapKeys(fileSet), sortedMapKeys(dirSet), hasLinks, nil
}

func (c *SecretPathCache) scanDir(
	ctx context.Context,
	realRoot, relDir string,
	m policy.Matcher,
	scanStart time.Time,
	seen *int,
	limit int,
) (*cachedDir, error) {
	absDir := realRoot
	if relDir != "" {
		absDir = filepath.Join(realRoot, filepath.FromSlash(relDir))
	}
	// Lstat before ReadDir so any concurrent mutation during ReadDir produces
	// a newer stamp (or falls inside the 2s slack window) on the next lookup.
	stamp, isDir, ok := lstatDirStamp(absDir)
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, fmt.Errorf("walking %s: %w", absDir, err)
	}
	c.dirScans.Add(1)

	slackLimit := scanStart.Add(-secretStampSlack).UnixNano()
	fresh := !ok || !isDir || stamp.mtime >= slackLimit || stamp.ctime >= slackLimit

	cd := &cachedDir{
		relPath:    relDir,
		absPath:    absDir,
		stamp:      stamp,
		fresh:      fresh,
		entryCount: len(entries),
	}
	for _, d := range entries {
		*seen++
		if *seen > limit {
			return nil, fmt.Errorf("more than %d entries under %s", limit, realRoot)
		}
		if *seen%1024 == 0 {
			if cErr := ctx.Err(); cErr != nil {
				return nil, cErr
			}
		}
		name := d.Name()
		childAbs := filepath.Join(absDir, name)
		childRel := name
		if relDir != "" {
			childRel = relDir + "/" + name
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			c.matchCalls.Add(1)
			fileHit, mErr := m.MatchAnyFold(policy.SecretPathPatterns, childRel)
			if mErr != nil {
				return nil, mErr
			}
			dirHit := false
			if !fileHit {
				c.matchCalls.Add(1)
				dirHit, mErr = m.MatchAnyFold(policy.SecretPathPatterns, childRel+"/"+subtreeProbe)
				if mErr != nil {
					return nil, mErr
				}
			}
			if !fileHit && !dirHit {
				continue
			}
			cd.secretSymlinks = append(cd.secretSymlinks, secretSymlink{
				path:    childAbs,
				fileHit: fileHit,
			})
		case d.IsDir():
			if childRel == ".git/objects" {
				continue
			}
			c.matchCalls.Add(1)
			hit, mErr := m.MatchAnyFold(policy.SecretPathPatterns, childRel+"/"+subtreeProbe)
			if mErr != nil {
				return nil, mErr
			}
			if hit {
				cd.secretDirs = append(cd.secretDirs, childAbs)
				continue
			}
			cd.childDirs = append(cd.childDirs, childRel)
		default:
			c.matchCalls.Add(1)
			hit, mErr := m.MatchAnyFold(policy.SecretPathPatterns, childRel)
			if mErr != nil {
				return nil, mErr
			}
			if hit {
				cd.secretFiles = append(cd.secretFiles, childAbs)
			}
		}
	}
	if len(cd.secretSymlinks) > 0 {
		sFiles, sDirs, sErr := resolveSecretSymlinks(cd.secretSymlinks)
		if sErr != nil {
			return nil, sErr
		}
		cd.resolvedSymlinkFiles = sFiles
		cd.resolvedSymlinkDirs = sDirs
	}
	return cd, nil
}

func resolveSecretSymlinks(links []secretSymlink) (files, dirs []string, err error) {
	for _, link := range links {
		target, lErr := filepath.EvalSymlinks(link.path)
		if lErr != nil {
			files = append(files, link.path)
			continue // dangling link is denied by name, matching FindSecretPaths
		}
		info, sErr := os.Stat(target)
		if sErr != nil {
			return nil, nil, sErr
		}
		if !link.fileHit && !info.IsDir() {
			continue
		}
		if info.IsDir() {
			dirs = append(dirs, target)
		} else {
			files = append(files, target)
		}
	}
	return files, dirs, nil
}

func reResolveEntrySymlinks(allDirs []*cachedDir) (files, dirs []string, err error) {
	fileSet := map[string]bool{}
	dirSet := map[string]bool{}
	for _, d := range allDirs {
		for _, f := range d.secretFiles {
			fileSet[f] = true
		}
		for _, sd := range d.secretDirs {
			dirSet[sd] = true
		}
		if len(d.secretSymlinks) > 0 {
			sFiles, sDirs, sErr := resolveSecretSymlinks(d.secretSymlinks)
			if sErr != nil {
				return nil, nil, sErr
			}
			d.resolvedSymlinkFiles = sFiles
			d.resolvedSymlinkDirs = sDirs
			for _, f := range sFiles {
				fileSet[f] = true
			}
			for _, sd := range sDirs {
				dirSet[sd] = true
			}
		}
	}
	return sortedMapKeys(fileSet), sortedMapKeys(dirSet), nil
}

// parallelEachDir runs fn(0..n-1) across a bounded worker pool so independent
// Lstat syscalls overlap without unbounded goroutine fan-out.
func parallelEachDir(n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	workers := min(secretCacheWorkers, n)
	if workers <= 1 {
		for i := range n {
			fn(i)
		}
		return
	}
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(start int) {
			defer wg.Done()
			for i := start; i < n; i += workers {
				fn(i)
			}
		}(w)
	}
	wg.Wait()
}
