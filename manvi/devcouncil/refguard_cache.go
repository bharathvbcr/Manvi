package devcouncil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxFingerprintEntries bounds how many filesystem entries captureFingerprint
// will stat before giving up and falling back to a full snapshotRefs scan.
const maxFingerprintEntries = 20000

// refMeta is the metadata tuple for one file or directory in a git directory.
// Two entries match only when device, inode, link count, mode, size, mtime, and
// ctime are all identical.
type refMeta struct {
	stamp fsStamp
	size  int64
}

// refMetaOfInfo extracts refMeta from an Lstat FileInfo. It fails closed
// (returns false) for symlinks, irregular files, platforms without inode/ctime
// stamps (Windows), coarse timestamps lacking sub-second precision, and future
// timestamps.
func refMetaOfInfo(fi fs.FileInfo, now time.Time) (refMeta, bool) {
	mode := fi.Mode()
	if mode&fs.ModeSymlink != 0 || (!mode.IsRegular() && !mode.IsDir()) {
		return refMeta{}, false
	}
	st, ok := stampOfInfo(fi)
	if !ok {
		return refMeta{}, false
	}
	if st.mtime%int64(time.Second) == 0 || st.mtime > now.UnixNano() {
		return refMeta{}, false
	}
	return refMeta{stamp: st, size: fi.Size()}, true
}

func lstatRefMeta(path string, now time.Time) (refMeta, bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return refMeta{}, false
	}
	return refMetaOfInfo(fi, now)
}

// repoHeader captures the stat metadata of the repository discovery path (.git
// and its ancestors), the own/common git directories, config, and worktrees/.
type repoHeader struct {
	// ancestors are directories from abs(root) up to (not including) the
	// directory containing gitEntryPath; none of them may have a .git entry.
	ancestors       []string
	gitEntryPath    string
	gitEntryMeta    refMeta
	ownMeta         refMeta
	commonMeta      refMeta
	configExists    bool
	configMeta      refMeta
	worktreesExists bool
	worktreesMeta   refMeta
}

func (h repoHeader) baseEqual(o repoHeader) bool {
	if h.gitEntryPath != o.gitEntryPath ||
		h.gitEntryMeta != o.gitEntryMeta ||
		h.ownMeta != o.ownMeta ||
		h.commonMeta != o.commonMeta ||
		h.configExists != o.configExists ||
		h.configMeta != o.configMeta ||
		len(h.ancestors) != len(o.ancestors) {
		return false
	}
	for i := range h.ancestors {
		if h.ancestors[i] != o.ancestors[i] {
			return false
		}
	}
	return true
}

func (h repoHeader) equal(o repoHeader) bool {
	return h.baseEqual(o) &&
		h.worktreesExists == o.worktreesExists &&
		h.worktreesMeta == o.worktreesMeta
}

// locateGitEntry finds the .git entry git discovers from root (or "" for a bare
// repository) and the ancestor directories between abs(root) and that entry.
func locateGitEntry(root string) (gitEntry string, ancestors []string, ok bool) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", nil, false
	}
	if isBareRepoShape(abs) {
		return "", nil, true
	}
	for d := abs; ; d = filepath.Dir(d) {
		candidate := filepath.Join(d, ".git")
		_, err := os.Lstat(candidate)
		if err == nil {
			return candidate, ancestors, true
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", nil, false
		}
		ancestors = append(ancestors, d)
		if filepath.Dir(d) == d {
			return "", nil, false
		}
	}
}

func captureRepoHeader(root string, dirs gitDirs, now time.Time) (repoHeader, bool) {
	gitEntry, ancestors, ok := locateGitEntry(root)
	if !ok {
		return repoHeader{}, false
	}
	h := repoHeader{
		ancestors:    ancestors,
		gitEntryPath: gitEntry,
	}
	if gitEntry != "" {
		meta, ok := lstatRefMeta(gitEntry, now)
		if !ok {
			return repoHeader{}, false
		}
		h.gitEntryMeta = meta
	}
	var metaOk bool
	if h.ownMeta, metaOk = lstatRefMeta(dirs.own, now); !metaOk {
		return repoHeader{}, false
	}
	if h.commonMeta, metaOk = lstatRefMeta(dirs.common, now); !metaOk {
		return repoHeader{}, false
	}
	cfgPath := filepath.Join(dirs.common, "config")
	if fi, err := os.Lstat(cfgPath); err == nil {
		meta, ok := refMetaOfInfo(fi, now)
		if !ok {
			return repoHeader{}, false
		}
		h.configExists = true
		h.configMeta = meta
	} else if !errors.Is(err, fs.ErrNotExist) {
		return repoHeader{}, false
	}
	wtPath := filepath.Join(dirs.common, "worktrees")
	if fi, err := os.Lstat(wtPath); err == nil {
		meta, ok := refMetaOfInfo(fi, now)
		if !ok {
			return repoHeader{}, false
		}
		h.worktreesExists = true
		h.worktreesMeta = meta
	} else if !errors.Is(err, fs.ErrNotExist) {
		return repoHeader{}, false
	}
	return h, true
}

// adminDirCache caches the rev-parse output of adminDirs along with the header
// metadata that validates it.
type adminDirCache struct {
	dirs   gitDirs
	header repoHeader
}

func cloneGitDirs(d gitDirs) gitDirs {
	if len(d.admins) > 0 {
		admins := make([]string, len(d.admins))
		copy(admins, d.admins)
		d.admins = admins
	}
	return d
}

type fpEntry struct {
	path string
	meta refMeta
}

// refFingerprint is a fail-closed metadata snapshot of every ref source in the
// repository: repository discovery, HEAD, packed-refs, refs/, reftable/, root
// ref-source files, and linked worktree admin directories.
type refFingerprint struct {
	dirs    gitDirs
	header  repoHeader
	entries []fpEntry
}

func (f *refFingerprint) equal(o *refFingerprint) bool {
	if f == nil || o == nil {
		return false
	}
	if !f.header.equal(o.header) || len(f.entries) != len(o.entries) {
		return false
	}
	for i := range f.entries {
		if f.entries[i] != o.entries[i] {
			return false
		}
	}
	return true
}

// fpSkipDirs are top-level subdirectories of a git directory that are neither
// ref namespaces nor walked by walkRootFiles.
var fpSkipDirs = map[string]bool{
	"objects": true,
	"modules": true,
	"logs":    true,
}

func (r *Registry) captureFingerprint(dirs gitDirs) *refFingerprint {
	now := time.Now()
	header, ok := captureRepoHeader(r.deps.Root, dirs, now)
	if !ok {
		return nil
	}
	walkDirs := make([]string, 0, 2+len(dirs.admins))
	walkDirs = append(walkDirs, dirs.own)
	if mainGit := dirs.mainGit(); mainGit != "" {
		walkDirs = append(walkDirs, mainGit)
	}
	walkDirs = append(walkDirs, dirs.admins...)

	commonReal := realPath(dirs.common)
	fp := &refFingerprint{
		dirs:   cloneGitDirs(dirs),
		header: header,
	}
	for _, admin := range dirs.admins {
		meta, ok := lstatRefMeta(admin, now)
		if !ok {
			return nil
		}
		fp.entries = append(fp.entries, fpEntry{path: admin, meta: meta})
	}
	for _, top := range walkDirs {
		skipWorktrees := realPath(top) == commonReal
		if !fp.walkDir(top, top, skipWorktrees, 0, now) {
			return nil
		}
	}
	return fp
}

func (f *refFingerprint) walkDir(top, dir string, skipWorktrees bool, depth int, now time.Time) bool {
	if depth > maxRootWalkDepth {
		return false
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	atTop := dir == top
	for _, e := range ents {
		if atTop && e.IsDir() {
			name := e.Name()
			if fpSkipDirs[name] || (skipWorktrees && name == "worktrees") {
				continue
			}
		}
		if len(f.entries) >= maxFingerprintEntries {
			return false
		}
		p := filepath.Join(dir, e.Name())
		meta, ok := lstatRefMeta(p, now)
		if !ok {
			return false
		}
		f.entries = append(f.entries, fpEntry{path: p, meta: meta})
		if e.IsDir() {
			if !f.walkDir(top, p, skipWorktrees, depth+1, now) {
				return false
			}
		}
	}
	return true
}

// snapshotCacheable reports whether a snapshot is eligible for the metadata
// fingerprint fast-path. Snapshots with skipped worktrees or absent root-file
// object IDs are never cached: an absent OID can become present via writes to
// objects/ without touching any watched ref metadata.
func snapshotCacheable(snap *refSnapshot) bool {
	if snap == nil || len(snap.skipped) > 0 {
		return false
	}
	for _, v := range snap.refs {
		if strings.HasSuffix(v, absentMark) {
			return false
		}
	}
	return true
}
