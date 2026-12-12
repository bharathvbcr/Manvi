package treefile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"

	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
)

// PublishOptions say how Publish names and settles a file.
type PublishOptions struct {
	// Perm is the mode of the new file. The process umask still applies unless
	// ExactPerm is set.
	Perm fs.FileMode
	// ExactPerm chmods the staged file to Perm, for a file that replaces one
	// whose mode must survive.
	ExactPerm bool
	// Replace publishes by rename, replacing a regular file at the name. Without
	// it the name is published by link and an existing name is fs.ErrExist.
	Replace bool
	// SyncFile flushes the staged file. Nil is (*os.File).Sync. It is an option
	// so a test can make the flush fail.
	SyncFile func(*os.File) error
	// SyncDir flushes dir after the name lands. Nil is syncdir.Root.
	SyncDir func(dir *os.Root) error
	// AliasLock, for a store whose names must not alias, is the lock name (see
	// ChildAliasSafe) under which the new name is checked with CheckAlias and
	// published: the check and the link are one step under the exclusive kernel
	// lock on dir, so two creators of two spellings of one name, in this process
	// or another, have one winner and one ErrAliased. Without it a file system
	// that does not fold case (ext4, case-sensitive APFS) lets both spellings
	// land, because the link that arbitrates an exact name sees two names. It
	// needs Replace to be false: a replace keeps the spelling that is already
	// there.
	AliasLock string
	// SingleLink is a file that will be read with ReadOptions.SingleLink. Before
	// its name lands, the staged file's file system is asked whether such a read
	// can be confirmed there, the same decision a read takes; where it cannot,
	// the stage is removed, nothing is published, and the error is an
	// *UnsupportedFileSystemError with OnWrite set. A store must not take a write
	// it will refuse to read back. What the refused publish leaves is what it
	// made before the question could be asked: with AliasLock, the directory's
	// lock file (never removed, as no lock file is: another writer may hold it).
	// Where the file system cannot be asked, or its answer is not one name in
	// dir, nothing is published either, and the error says it could not tell.
	SingleLink bool
}

// stageName is the temporary sibling a publish builds: ".<name>.<16 hex>.tmp".
// A crash between create and publish leaves one, and it is never a name a
// caller published.
func stageName(name string) (string, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("treefile: naming a temporary file for %s: %w", name, err)
	}
	return "." + name + "." + hex.EncodeToString(nonce[:]) + ".tmp", nil
}

// Publish writes data so that name never holds half of it: the bytes go to a
// synced temporary sibling in dir, which is then renamed (Replace) or linked
// onto name, and the directory is synced so the name survives a crash. name is
// one segment of dir. The stage is created O_EXCL and no-follow, and the final
// name is never opened for writing, so a link planted there is replaced, not
// written through.
//
// A failure of the last step returns an error that wraps ErrPublishedUnsynced:
// by then the name is published and the write is neither undone nor a failure.
func Publish(dir *os.Root, name string, data []byte, o PublishOptions) (result error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return refusal(name, "is not a single path segment")
	}
	if o.Perm == 0 {
		o.Perm = 0o644
	}
	if o.AliasLock != "" {
		if o.Replace {
			return fmt.Errorf("treefile: publishing %s: an alias-safe publish creates a name and cannot replace one", name)
		}
		ctx, cancel := context.WithTimeout(context.Background(), aliasLockWait)
		defer cancel()
		unlock, err := lockParent(ctx, dir, o.AliasLock)
		if err != nil {
			return fmt.Errorf("treefile: locking %s to publish %s: %w", o.AliasLock, name, err)
		}
		defer unlock()
		if err := CheckAlias(dir, name); err != nil {
			return err
		}
	}
	syncFile := o.SyncFile
	if syncFile == nil {
		syncFile = func(f *os.File) error { return f.Sync() }
	}
	syncDir := o.SyncDir
	if syncDir == nil {
		syncDir = syncdir.Root
	}
	if o.Replace {
		if info, err := dir.Lstat(name); err == nil && !info.Mode().IsRegular() {
			return refusal(name, "is not a regular file, so it will not be replaced")
		}
	}

	var (
		stage string
		f     *os.File
		open  error
	)
	for attempt := 0; attempt < 16; attempt++ {
		var err error
		if stage, err = stageName(name); err != nil {
			return err
		}
		f, open = safefile.OpenNoFollow(dir, stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, o.Perm)
		if !errors.Is(open, fs.ErrExist) {
			break
		}
	}
	if open != nil {
		return fmt.Errorf("treefile: creating a temporary file for %s: %w", name, open)
	}
	landed := false
	defer func() {
		// A rename consumed the stage; after a link it is still there.
		if err := dir.Remove(stage); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if landed {
				// The name is already published: failing to tidy the stage up
				// does not undo that, and reporting it as a plain failure would
				// have a caller retry a write that took effect.
				err = fmt.Errorf("treefile: %s is published but its temporary file %s could not be removed: %w: %w",
					name, stage, ErrPublishedUnsynced, err)
			}
			result = errors.Join(result, err)
		}
	}()

	if o.SingleLink {
		if err := singleLinkFileSystem(dir, f, stage); err != nil {
			var unsupported *UnsupportedFileSystemError
			if errors.As(err, &unsupported) {
				published := *unsupported
				published.Path = filepath.Join(dir.Name(), name)
				published.OnWrite = true
				err = &published
			} else {
				err = fmt.Errorf("treefile: could not tell whether %s could be read back as a single-link file: %w", name, cannotConfirm(err))
			}
			return errors.Join(err, f.Close())
		}
	}
	if o.ExactPerm {
		if err := f.Chmod(o.Perm); err != nil {
			return errors.Join(fmt.Errorf("treefile: setting the mode of %s: %w", name, err), f.Close())
		}
	}
	if n, err := f.Write(data); err != nil || n != len(data) {
		if err == nil {
			err = errors.New("short write")
		}
		return errors.Join(fmt.Errorf("treefile: writing %s: %w", name, err), f.Close())
	}
	if err := syncFile(f); err != nil {
		return errors.Join(fmt.Errorf("treefile: syncing %s: %w", name, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("treefile: closing %s: %w", name, err)
	}

	if o.Replace {
		if err := renameOverReaders(dir, stage, name); err != nil {
			return fmt.Errorf("treefile: publishing %s: %w", name, err)
		}
	} else if err := publishNew(dir, stage, name); err != nil {
		return fmt.Errorf("treefile: publishing %s: %w", name, err)
	}
	landed = true

	if err := syncDir(dir); err != nil {
		return fmt.Errorf("treefile: %s is published but syncing its directory failed, so it may not survive a crash: %w: %w",
			name, ErrPublishedUnsynced, err)
	}
	return nil
}

// renameOverReaders is dir.Rename, retried on Windows while a reader has the
// destination open. There a rename over an open file fails with an access
// denied or sharing violation instead of unlinking it. A reader holds the file
// for microseconds, so the failure is a collision with a reader and not a
// refusal. The wait is bounded; past it the error is the rename's.
func renameOverReaders(dir *os.Root, from, to string) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := dir.Rename(from, to)
		if err == nil || runtime.GOOS != "windows" || time.Now().After(deadline) {
			return err
		}
		var errno syscall.Errno
		if !errors.As(err, &errno) || (errno != windowsAccessDenied && errno != windowsSharingViolation) {
			return err
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// errNoAtomicRename says renameNoReplace is not available here.
var errNoAtomicRename = errors.New("no atomic no-replace rename")

// noReplaceRename is renameNoReplace, a variable so a test can take the
// fallback on a platform that has the rename.
var noReplaceRename = renameNoReplace

// publishNew puts stage at name, failing with fs.ErrExist if name is taken. Where
// the OS has an atomic no-replace rename that is the whole step, and the entry is
// never reachable under two names, so a reader cannot see it with a second hard
// link. Where it does not, the stage is linked onto the name and removed later,
// and the entry has two links until the stage is removed, which happens before the
// directory sync. A SingleLink reader refuses any second link, so a fallback publish
// can be refused in the gap between the link and the removal, which fails closed.
func publishNew(dir *os.Root, stage, name string) error {
	err := noReplaceRename(dir, stage, name)
	if errors.Is(err, errNoAtomicRename) {
		if err := dir.Link(stage, name); err != nil {
			return err
		}
		// The second name goes now, before the directory sync, so the window in
		// which a reader can see two links is the gap between two calls. A failure
		// is left to Publish's own removal of the stage, which reports it.
		_ = dir.Remove(stage)
		return nil
	}
	return err
}

// Lock takes the exclusive cross-process lock held on the file name in dir,
// waiting until ctx ends. The lock file is opened through dir with no link
// followed, created if need be, and never removed: a removed lock file lets two
// processes lock two inodes of one name. The kernel drops the lock when its
// holder exits, so a lock file's age says nothing about whether it is held and
// is never consulted. A platform with no cross-process lock returns
// filelock.ErrUnsupported; the caller refuses rather than write unlocked.
func Lock(ctx context.Context, dir *os.Root, name string) (unlock func(), err error) {
	for attempt := 0; attempt < lockAttempts; attempt++ {
		f, err := openLockFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("treefile: opening lock %s: %w", name, err)
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			if err == nil {
				err = refusal(name, "is not a regular file, so it cannot be a lock")
			}
			return nil, errors.Join(err, f.Close())
		}
		unlock, err := filelock.LockFile(ctx, f)
		if err != nil {
			return nil, err
		}
		// A lock is held on an inode, and the name may have been deleted or
		// renamed over while this waited: then it excludes nobody who opens the
		// name now. Held, the handle is compared with the name; if they are not
		// the same file the lock is released and taken again on the current one.
		named, lerr := dir.Lstat(name)
		held, herr := f.Stat()
		if lerr == nil && herr == nil && os.SameFile(named, held) {
			return unlock, nil
		}
		unlock()
	}
	return nil, fmt.Errorf("treefile: lock %s kept being replaced while it was taken", name)
}

// lockAttempts bounds how often Lock retakes a lock file that was replaced
// under it.
const lockAttempts = 16

// openLockFile opens the lock file, creating it when it is not there. Creation
// is exclusive and separate from the open: several writers meet at a lock
// file's first use, and an O_CREATE open that races another creator of the same
// name can fail with a spurious ENOENT, which is not an answer about the name.
// Each of those races ends with the file existing, so the pair is retried a
// bounded number of times.
func openLockFile(dir *os.Root, name string) (*os.File, error) {
	var last error
	for attempt := 0; attempt < 16; attempt++ {
		f, err := safefile.OpenNoFollow(dir, name, os.O_RDWR, 0)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		f, err = safefile.OpenNoFollow(dir, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		last = err
	}
	return nil, last
}
