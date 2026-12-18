package devcouncil

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// fsStamp is what a refusal judgement of a listed name depends on, read from
// one lstat: which object the name reaches (device and inode), how many names
// it has (nlink), what kind of object it is (mode), and when it last changed
// (mtime for a directory's entries, ctime for an inode's metadata and link
// count). Times are nanoseconds.
type fsStamp struct {
	dev, ino, nlink uint64
	mode            uint32
	mtime, ctime    int64
}

// listingStamps records, for the files a listing named and for every directory
// on the way to them up to the root, the stamps treeUnchanged compares after the
// search. fresh is set when any recorded time is within grepStampSlack of the
// start of the search, or when a stamp could not be read: the snapshot then
// proves nothing and the caller takes the full path.
type listingStamps struct {
	dirNames []string
	dirs     []fsStamp
	files    []fsStamp
	fresh    bool
}

// stampedName is one listed name's stamp as read by the judgement's own lstat,
// when it made one.
type stampedName struct {
	st fsStamp
	ok bool
}

// grepStampSlack is how close to the start of a search a recorded mtime or
// ctime may be before it is treated as possibly changed. A filesystem stamps
// with a coarse clock (a second on some, two on FAT), and a change in the same
// tick as the recording leaves the stamp equal to the one recorded.
const grepStampSlack = 2 * time.Second

// grepNow is the clock the slack is measured against; a test moves it.
var grepNow = time.Now

// grepFullRecheck, when set, is called each time treeUnchanged takes the full
// relist-and-judge path. It exists so a test can prove which path ran without
// timing it.
var grepFullRecheck func()

// parallelEach runs fn(0..n-1) on a bounded pool, the same shape as the
// refusal judgement: independent filesystem calls, so they overlap.
func parallelEach(n int, fn func(i int)) {
	workers := min(grepRefusalWorkers, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// dirsAbove lists the root and every directory above the named files.
func dirsAbove(listed []string) []string {
	seen := map[string]struct{}{".": {}}
	names := []string{"."}
	for _, name := range listed {
		for dir := path.Dir(name); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if _, ok := seen[dir]; ok {
				break
			}
			seen[dir] = struct{}{}
			names = append(names, dir)
		}
	}
	return names
}

// stampAll reads one lstat per name, in order. ok is false if any could not be
// read or the platform has no stamp.
func (r *Registry) stampAll(names []string) ([]fsStamp, bool) {
	out := make([]fsStamp, len(names))
	good := make([]bool, len(names))
	parallelEach(len(names), func(i int) {
		out[i], good[i] = lstatStamp(r.deps.Root + string(filepath.Separator) + filepath.FromSlash(names[i]))
	})
	for _, g := range good {
		if !g {
			return nil, false
		}
	}
	return out, true
}

// snapshotTree records the stamps of a listing. known holds the file stamps the
// judgement already read and knownDirs holds the directory stamps plainDirs
// already read; only the remainder are read here. started is when the search
// that follows began: every change after it leaves a stamp no older than
// started, so a stamp within grepStampSlack of it marks the snapshot fresh. nil
// means no usable snapshot, and treeUnchanged then takes the full path.
func (r *Registry) snapshotTree(listed []string, known []stampedName, knownDirs map[string]fsStamp, started time.Time) *listingStamps {
	dirNames := dirsAbove(listed)
	dirs := make([]fsStamp, len(dirNames))
	var missingDirs []int
	for i, dir := range dirNames {
		if st, ok := knownDirs[dir]; ok {
			dirs[i] = st
		} else {
			missingDirs = append(missingDirs, i)
		}
	}
	if len(missingDirs) > 0 {
		names := make([]string, len(missingDirs))
		for j, i := range missingDirs {
			names[j] = dirNames[i]
		}
		got, ok := r.stampAll(names)
		if !ok {
			return nil
		}
		for j, i := range missingDirs {
			dirs[i] = got[j]
		}
	}
	files := make([]fsStamp, len(listed))
	var missing []int
	for i := range listed {
		if i < len(known) && known[i].ok {
			files[i] = known[i].st
		} else {
			missing = append(missing, i)
		}
	}
	if len(missing) > 0 {
		names := make([]string, len(missing))
		for j, i := range missing {
			names[j] = listed[i]
		}
		got, ok := r.stampAll(names)
		if !ok {
			return nil
		}
		for j, i := range missing {
			files[i] = got[j]
		}
	}
	limit := started.Add(-grepStampSlack).UnixNano()
	snap := &listingStamps{dirNames: dirNames, dirs: dirs, files: files}
	for _, group := range [][]fsStamp{dirs, files} {
		for _, st := range group {
			if st.mtime >= limit || st.ctime >= limit {
				snap.fresh = true
				return snap
			}
		}
	}
	return snap
}

// grepMaxWalkedDirs bounds the directories stampSearchTree will stamp. A tree
// with more gets no snapshot and the call takes the full path, which is the
// answer for a tree whose directories cannot all be stamped.
const grepMaxWalkedDirs = 50_000

// stampSearchTree adds to a snapshot every directory the search covers that the
// listing named no file under: an empty directory, or one whose files were all
// ignored. dirsAbove stamps only the directories above listed files, so a name
// created in any other directory changed nothing the snapshot reads and the fast
// path could not see it. The directories are found by reading the tree under the
// search path (names and entry kinds only; a symlink is not followed, as the
// engine does not follow one), so a new name anywhere in the searched tree moves
// the mtime of its directory, and the call takes the full relist, which decides
// from the listings alone. nil in, or a tree that cannot be walked or holds more
// than grepMaxWalkedDirs directories, means no snapshot.
func readDirUnsorted(name string) ([]os.DirEntry, error) {
	f, err := os.Open(name) // #nosec G304 -- path is under r.deps.Root
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	return entries, err
}

func (r *Registry) stampSearchTree(snap *listingStamps, scope string, started time.Time) *listingStamps {
	if snap == nil || snap.fresh {
		return nil
	}
	scope = strings.Trim(strings.TrimPrefix(scope, "./"), "/")
	if scope == "." {
		scope = ""
	}
	known := make(map[string]struct{}, len(snap.dirNames))
	for _, name := range snap.dirNames {
		known[name] = struct{}{}
	}
	top := scope
	if top == "" {
		top = "."
	}
	var added []string
	pending := []string{top}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := readDirUnsorted(filepath.Join(r.deps.Root, filepath.FromSlash(dir)))
		if err != nil {
			if dir == top {
				// Not a directory (a single file, or nothing there): the
				// listing holds what there is and no directory is missing.
				return snap
			}
			return nil
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.EqualFold(name, ".git") || strings.EqualFold(name, ".devcouncil") {
				continue
			}
			sub := name
			if dir != "." {
				sub = dir + "/" + sub
			}
			if _, seen := known[sub]; !seen {
				known[sub] = struct{}{}
				added = append(added, sub)
				if len(known) > grepMaxWalkedDirs {
					return nil
				}
			}
			pending = append(pending, sub)
		}
	}
	if len(added) == 0 {
		return snap
	}
	stamps, ok := r.stampAll(added)
	if !ok {
		return nil
	}
	limit := started.Add(-grepStampSlack).UnixNano()
	out := *snap
	out.dirNames = append(append([]string(nil), snap.dirNames...), added...)
	out.dirs = append(append([]fsStamp(nil), snap.dirs...), stamps...)
	for _, st := range stamps {
		if st.mtime >= limit || st.ctime >= limit {
			out.fresh = true
			break
		}
	}
	return &out
}

// stampsMatch compares live lstat stamps for names against want without
// allocating intermediate stamp slices, stopping workers early on the first
// mismatch.
func (r *Registry) stampsMatch(names []string, want []fsStamp) bool {
	if len(names) != len(want) {
		return false
	}
	n := len(names)
	if n == 0 {
		return true
	}
	var mismatch atomic.Bool
	var next atomic.Int64
	prefix := r.deps.Root + string(filepath.Separator)
	workers := min(grepRefusalWorkers, n)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !mismatch.Load() {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				st, ok := lstatStamp(prefix + filepath.FromSlash(names[i]))
				if !ok || st != want[i] {
					mismatch.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !mismatch.Load()
}

// holds reports whether every recorded entry still reads back the same.
func (s *listingStamps) holds(r *Registry, listed []string) bool {
	if s == nil || s.fresh || len(s.files) != len(listed) {
		return false
	}
	return r.stampsMatch(s.dirNames, s.dirs) && r.stampsMatch(listed, s.files)
}
