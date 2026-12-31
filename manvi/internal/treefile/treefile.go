// Package treefile is the one owner of how Manvi touches files whose location a
// repository can influence: a directory under a project root, a bounded read of
// one regular file, an atomic publish into a directory, and the lock that
// orders writers of one entry.
//
// A repository is not trusted to be a plain tree. It can commit any path as a
// symbolic link, and a hard link or a FIFO looks like a file until it is read.
// So nothing here resolves a path string twice: a directory is opened as an
// *os.Root after its entry has been inspected, the root is compared with what
// was inspected, and every later read, stage, link, rename and sync goes through
// that handle. Containment is a property of the handle, not of a string checked
// earlier.
//
// The package starts from an anchor the caller trusts (the project root, or an
// absolute directory an operator named on purpose) and checks only what lies
// below it. Checking from the filesystem root would refuse every temporary
// directory on a host where /tmp is itself a link.
package treefile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"

	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
)

var (
	// ErrRefused marks every refusal made for what an entry is: a symbolic link,
	// a directory where a file was wanted, a hard-linked or non-regular file, an
	// entry that changed identity between inspection and open.
	ErrRefused = errors.New("refused")
	// ErrTooLarge marks a file over the caller's limit. It is also a refusal.
	ErrTooLarge = errors.New("over the size limit")
	// ErrPublishedUnsynced reports a write that is committed whose settling is
	// not confirmed: the name was published and either the sync of its directory
	// failed or the temporary file the link left behind could not be removed. It
	// is not a failure and must not be retried as one; the caller that reads it
	// as "not written" gets ErrExist on the retry or a second revision.
	ErrPublishedUnsynced = errors.New("published, durability unconfirmed")
)

// IsNotExist reports whether err represents a genuine absence rather than a
// containment refusal or an unsupported/unknown file system failure. It returns
// true only when err matches fs.ErrNotExist and does not match ErrRefused,
// ErrUnsupportedFileSystem, or ErrFileSystemUnknown.
func IsNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist) &&
		!errors.Is(err, ErrRefused) &&
		!errors.Is(err, ErrUnsupportedFileSystem) &&
		!errors.Is(err, ErrFileSystemUnknown)
}

// QuotePath quotes the operating-system path p for a message a person reads:
// as strconv.Quote does, so a control character or an invisible rune in it is
// shown escaped and the path cannot forge text around it, except that on a
// platform whose separator is a backslash the separators are left as they are
// (C:\Users\x reads as "C:\Users\x", not "C:\\Users\\x", which names no path
// a Windows user would recognise). That form is used only when nothing but the
// separators would need escaping, which Windows' own rules for names make the
// ordinary case; any other path falls back to "escaped:" + strconv.Quote(p),
// where the escaped: prefix separates fallback outputs from raw-backslash
// outputs (which always start with ") and prevents collisions between literal
// backslashes and strconv.Quote escape sequences. A name inside the tree is
// quoted with %q instead, as every message here does: it is slash-separated
// and chosen by whoever named the entry.
func QuotePath(p string) string { return quotePath(p, filepath.Separator) }

// quotePath is QuotePath for a platform whose separator is sep.
func quotePath(p string, sep rune) string {
	if sep != '\\' {
		return strconv.Quote(p)
	}
	slashed := strings.ReplaceAll(p, "\\", "/")
	if quoted := strconv.Quote(slashed); quoted[1:len(quoted)-1] == slashed {
		return `"` + p + `"`
	}
	return "escaped:" + strconv.Quote(p)
}

func refusal(name, why string) error {
	return fmt.Errorf("%w: %q %s", ErrRefused, name, why)
}

// pathRefusal is refusal of an operating-system path, not a name in the tree.
func pathRefusal(p, why string) error {
	return fmt.Errorf("%w: %s %s", ErrRefused, QuotePath(p), why)
}

// Open opens the directory anchor itself, which the caller trusts. It is
// os.OpenRoot, named here so that a caller has one import for the whole walk.
func Open(anchor string) (*os.Root, error) {
	return os.OpenRoot(anchor)
}

// Child opens the directory name directly below parent. name is one path
// segment. With create non-zero a missing directory is made with that mode,
// through parent, never by path. The entry must be a real directory, not a link
// and not a file, and the opened root must be the directory that was inspected:
// a swap between the two is refused rather than followed.
func Child(parent *os.Root, name string, create fs.FileMode) (*os.Root, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return nil, refusal(name, "is not a single path segment")
	}
	if create != 0 {
		if err := parent.Mkdir(name, create); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	named, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if named.Mode()&fs.ModeSymlink != 0 {
		return nil, refusal(name, "is a symbolic link")
	}
	if !named.IsDir() {
		return nil, refusal(name, "is not a directory")
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil {
		return nil, errors.Join(err, child.Close())
	}
	after, err := parent.Lstat(name)
	if err != nil {
		return nil, errors.Join(err, child.Close())
	}
	if after.Mode()&fs.ModeSymlink != 0 || !os.SameFile(named, opened) || !os.SameFile(after, opened) {
		return nil, errors.Join(refusal(name, "changed while it was being opened"), child.Close())
	}
	return child, nil
}

// descend opens the directory rel below root, one verified Child at a time. rel
// is relative and local ("." is root itself, as a handle of its own); create is
// the mode for directories that do not exist yet, or zero to require them. The
// returned root is the caller's to close; root is left open.
func descend(root *os.Root, rel string, create fs.FileMode) (*os.Root, error) {
	return descendWith(root, rel, func(parent *os.Root, part string) (*os.Root, error) {
		return Child(parent, part, create)
	})
}

// descendWith is descend with the step that opens each component supplied.
func descendWith(root *os.Root, rel string, child func(*os.Root, string) (*os.Root, error)) (*os.Root, error) {
	rel = filepath.Clean(rel)
	if rel == "." {
		return root.OpenRoot(".")
	}
	if !filepath.IsLocal(rel) {
		return nil, pathRefusal(rel, "leaves the directory it is resolved under")
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		next, err := child(current, part)
		if current != root {
			err = errors.Join(err, current.Close())
		}
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

// OpenDir opens the trusted anchor and descends rel below it (see descend).
func OpenDir(anchor, rel string, create fs.FileMode) (*os.Root, error) {
	root, err := Open(anchor)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return descend(root, rel, create)
}

// aliasLockWait bounds the wait for another creator of a directory in the same
// parent.
const aliasLockWait = 10 * time.Second

// ChildAliasSafe is Child with create for a store whose names must not alias: a
// directory that does not exist exactly is made only after CheckAlias has passed
// it, and the check and the make happen under the exclusive kernel lock on
// lockName in parent (Lock, the one cross-process lock this package has), so two
// creators of two spellings of one name, in this process or another, have one
// winner and one ErrAliased. lockName must not be a name the store lists or
// reads. A directory that is already there under exactly this spelling is opened
// without the lock.
func ChildAliasSafe(parent *os.Root, name, lockName string, create fs.FileMode) (*os.Root, error) {
	if create == 0 {
		return Child(parent, name, 0)
	}
	if _, exact, err := scanAlias(parent, name); err != nil {
		return nil, err
	} else if exact {
		return Child(parent, name, create)
	}
	ctx, cancel := context.WithTimeout(context.Background(), aliasLockWait)
	defer cancel()
	unlock, err := lockParent(ctx, parent, lockName)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := CheckAlias(parent, name); err != nil {
		return nil, err
	}
	return Child(parent, name, create)
}

// lockParent takes the exclusive kernel lock that orders the creators of
// subdirectories of parent: on the directory itself where the kernel allows that
// (flock on a directory leaves no file behind, and a store that owns nothing but
// its entries keeps owning nothing else), and otherwise on the file lockName
// through Lock. Both are internal/filelock, the one cross-process lock there is.
func lockParent(ctx context.Context, parent *os.Root, lockName string) (func(), error) {
	d, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	unlock, err := filelock.LockFile(ctx, d)
	if err == nil {
		return unlock, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	return Lock(ctx, parent, lockName)
}

// DescendAliasSafe is descend below root whose created components are made with
// ChildAliasSafe, locking on lockName in each parent that gains a directory.
// root itself is not locked or checked: it is the caller's anchor.
func DescendAliasSafe(root *os.Root, rel string, create fs.FileMode, lockName string) (*os.Root, error) {
	return descendWith(root, rel, func(parent *os.Root, part string) (*os.Root, error) {
		return ChildAliasSafe(parent, part, lockName, create)
	})
}

// ReadOptions bound one read. Limit must be positive: a read with no bound is
// not offered.
type ReadOptions struct {
	// Limit is the most bytes the file may hold.
	Limit int64
	// SingleLink refuses a file with more than one hard link. O_NOFOLLOW does not
	// see a hard link to a file outside the tree, so a store whose entries have
	// one name asks for it. A count of zero means the file was replaced or removed
	// after it was opened; that is not a refusal either, but the handle is then not
	// the name's file, so the name check retries within openRetries and then
	// reports ErrUnstable (or absence), never the old bytes. Any count above one is
	// refused, on every
	// build and with no wait or exemption: a reader cannot tell a publish in progress
	// from a hard link to a file outside the tree by looking at the handle, the
	// count or the neighbours, because the attacker controls all three. Publish
	// keeps the second name to a minimum instead (an atomic rename where the OS has
	// one, and otherwise a stage removed before the directory sync). ReadFile
	// confirms the name again once the body is read (see confirmNamed for what
	// decides on each platform, and the one case it accepts).
	//
	// Any change to the file's status while its name is being confirmed (a link,
	// an unlink, a write, a chmod) is not told apart from an attack, and the
	// read goes round again; a file whose status changes continuously, such as
	// one being appended to, can therefore be answered with ErrUnstable. A file
	// system on which the confirmation is not known to hold (on unix, anything
	// but APFS on macOS and ext2/3/4, xfs, btrfs, tmpfs or f2fs on Linux; see
	// singleLinkFileSystemAllowed; on Windows, a volume that does not list a
	// file's names) is answered with an *UnsupportedFileSystemError, which
	// matches ErrUnsupportedFileSystem and errors.ErrUnsupported and never
	// ErrRefused: the three answers are a verified read, a link detected
	// (ErrRefused) and a link that could not be verified there. A platform with
	// no way to confirm it at all, or a confirmation step the platform says it
	// cannot take, is answered ErrCannotConfirmSingleLink.
	SingleLink bool
}

// openRetries bounds the retries of an open that raced a rename-replace.
const openRetries = 3

// afterLinkCount runs between reading a handle's link count and acting on it. It
// is a variable so a test can change the name there; nothing else assigns it.
var afterLinkCount = func() {}

// beforeLinkCount runs just before the count; a variable for the same reason.
var beforeLinkCount = func() {}

// afterNameLookup runs between looking the name up again and counting its links,
// and afterRead between reading the body and confirming the name; variables for
// the same reason.
var (
	afterNameLookup = func() {}
	afterRead       = func() {}
)

// lookupName is openRegular's and confirmNamed's look at the name: root's lstat
// of it, not following a final link. A variable so a test can stand in for a
// lookup that failed or found the name before an unlink and read the file's
// attributes after it.
var lookupName = func(root *os.Root, name string) (fs.FileInfo, error) {
	return root.Lstat(filepath.FromSlash(name))
}

// handleLinkCount is openRegular's link-count check on the opened handle. A
// variable so a test can inject an unsupported-platform error through ReadFile.
var handleLinkCount = safefile.LinkCount

// ErrUnstable marks a name that kept being replaced while it was being opened,
// so no handle that was the name's current file could be taken. It is neither a
// refusal of what the entry is nor an absence: a caller may try again.
var ErrUnstable = errors.New("changed while it was being opened")

// unstableOpenError is the answer for a regular file that was replaced under
// every attempt to open it.
func unstableOpenError(name string) error {
	return fmt.Errorf("treefile: %q was replaced %d times while it was being opened, so it was not read: %w",
		name, openRetries+1, ErrUnstable)
}

// openFailure classifies a failure of the no-follow open that is not an absence.
// A permission failure and an exhausted descriptor table are facts about this
// process and this host, not about what the entry is, and calling them refusals
// told an operator the repository was hostile when it was the host that was
// short of descriptors. Everything else the open refuses (a link met on the way,
// an entry that changed identity, a parent that is not a directory) is the
// entry's own doing.
func openFailure(name string, err error) error {
	switch {
	case errors.Is(err, fs.ErrPermission),
		errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE),
		errors.Is(err, syscall.ENOMEM), errors.Is(err, syscall.EIO),
		heldByAnotherProcess(err):
		return fmt.Errorf("treefile: opening %q: %w", name, err)
	}
	return fmt.Errorf("%w: %q (a symbolic link, or not an ordinary path): %w", ErrRefused, name, err)
}

// heldByAnotherProcess reports a Windows open refused because another process
// holds the file or directory without sharing it (ERROR_SHARING_VIOLATION) or
// holds a byte-range lock over it (ERROR_LOCK_VIOLATION). An editor, an
// indexer or a virus scanner does that to ordinary files. Like EACCES it is a
// fact about the host at that moment, not about what the entry is, so it is
// not a refusal: the open still fails, and is reported as the host's error.
func heldByAnotherProcess(err error) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == windowsSharingViolation || errno == windowsLockViolation)
}

// Windows error numbers this package tells apart. They are plain numbers so
// the package builds on every platform from one file.
const (
	windowsAccessDenied     = 5
	windowsSharingViolation = 32
	windowsLockViolation    = 33
)

// openRegular opens name below root without following any link, FIFO-safe
// (O_NONBLOCK) and checks the handle, not a separate lstat: it must be a
// regular file, within the link and size policy.
func openRegular(root *os.Root, name string, o ReadOptions) (*os.File, error) {
	f, _, err := openRegularMode(root, name, o, false)
	return f, err
}

func openRegularMode(root *os.Root, name string, o ReadOptions, allowTruncate bool) (*os.File, int64, error) {
	if o.Limit <= 0 {
		return nil, 0, errors.New("treefile: a read needs a positive size limit")
	}
	for attempt := 0; ; {
		f, err := safefile.OpenNoFollow(root, filepath.FromSlash(name), os.O_RDONLY, 0)
		if err != nil {
			// os.Root answers "does not exist" for a dangling link it resolved
			// itself. A name present as a link is a refusal, not an absence, so
			// that case must not wrap fs.ErrNotExist. A name that is a regular
			// file when looked at again was replaced by rename between the open
			// and the look: that is a race, not a refusal, and the open is
			// retried, and reported as a race if it keeps losing.
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, 0, openFailure(name, err)
			}
			info, lerr := lookupName(root, name)
			switch {
			case errors.Is(lerr, fs.ErrNotExist):
				return nil, 0, err
			case lerr == nil && info.Mode().IsRegular():
				if attempt < openRetries {
					attempt++
					continue
				}
				return nil, 0, unstableOpenError(name)
			case lerr == nil && info.Mode()&fs.ModeSymlink != 0:
				return nil, 0, refusal(name, "(a dangling symbolic link): "+err.Error())
			case lerr == nil:
				return nil, 0, refusal(name, "is not a regular file or a link it can follow: "+err.Error())
			}
			return nil, 0, fmt.Errorf("%w (after open: %s)", openFailure(name, lerr), err.Error())
		}
		info, err := f.Stat()
		if err != nil {
			return nil, 0, errors.Join(fmt.Errorf("treefile: inspecting %q: %w", name, err), f.Close())
		}
		if !info.Mode().IsRegular() {
			return nil, 0, errors.Join(refusal(name, "is not a regular file"), f.Close())
		}
		if o.SingleLink {
			beforeLinkCount()
			n, err := handleLinkCount(f)
			if err != nil {
				return nil, 0, errors.Join(fmt.Errorf("treefile: counting the links of %q: %w", name, cannotConfirm(err)), f.Close())
			}
			afterLinkCount()
			if n > 1 {
				return nil, 0, errors.Join(refusal(name, fmt.Sprintf("has %d hard links, so it may be a file outside the tree", n)), f.Close())
			}
			// A count of one is a fact about the file, not about the name: an
			// attacker who unlinks the in-tree name of a file that is linked outside
			// the tree leaves the handle with one link. So the name must still be
			// this very file, with one link, in one observation (see confirmNamed).
			// A name replaced by rename since the open is a legitimate publish, and
			// the open is retried.
			verdict, err := confirmNamed(root, f, info, name)
			if err != nil {
				return nil, 0, errors.Join(err, f.Close())
			}
			switch verdict {
			case nameIsHandle:
			case nameGone:
				return nil, 0, errors.Join(fmt.Errorf("treefile: %q went away while it was being read: %w", name, fs.ErrNotExist), f.Close())
			case nameReplaced:
				if attempt < openRetries {
					if err := f.Close(); err != nil {
						return nil, 0, fmt.Errorf("treefile: closing %q: %w", name, err)
					}
					attempt++
					continue
				}
				return nil, 0, errors.Join(unstableOpenError(name), f.Close())
			default:
				return nil, 0, errors.Join(noVerdict(name, verdict), f.Close())
			}
		}
		if !allowTruncate && info.Size() > o.Limit {
			return nil, 0, errors.Join(fmt.Errorf("%w: %q is %d bytes, over the %d-byte limit: %w", ErrRefused, name, info.Size(), o.Limit, ErrTooLarge), f.Close())
		}
		return f, info.Size(), nil
	}
}

// nameVerdict is what confirmNamed found the name to be.
type nameVerdict int

const (
	// nameUnknown is the zero value and never a verdict confirmNamed gives with a
	// nil error, so a path that forgets to set one cannot read as success.
	nameUnknown nameVerdict = iota
	// nameIsHandle: the name is the opened file, and that file has one link.
	nameIsHandle
	// nameGone: the name is not there.
	nameGone
	// nameReplaced: the name is there but is not the opened file, or the file's
	// one link is not this name.
	nameReplaced
)

// noVerdict is the error for a verdict that is not one of the three; it fails
// closed.
func noVerdict(name string, v nameVerdict) error {
	return fmt.Errorf("treefile: confirming %q gave no verdict (%d), so it was not read", name, v)
}

// errNotThisName is a link count the platform could take with the name's lookup
// that shows the file's one link is not that name.
var errNotThisName = errors.New("the file's one link is not the name that was looked up")

// errNoNameLinkCount is a platform that cannot report the name's link count in the
// same observation as its identity. Counting the handle again in its place is not
// an answer: the name can be unlinked between the lookup and that count, which then
// reads one for a file whose other name is outside the tree. A single-link read
// there is refused.
var errNoNameLinkCount = fmt.Errorf("treefile: this platform cannot count a name's links together with its lookup: %w", ErrCannotConfirmSingleLink)

// ErrCannotConfirmSingleLink marks a single-link read this platform has no way
// to confirm at all (no link count tied to the lookup, no change time to
// bracket it with): could not verify, not a link detected and not a file system
// known to be unsupported. It wraps errors.ErrUnsupported; a caller that must
// tell it from an ordinary read's ENOTSUP or ENOSYS, which also match that,
// asks errors.Is with this sentinel.
var ErrCannotConfirmSingleLink = fmt.Errorf("a single-link read cannot be confirmed here: %w", errors.ErrUnsupported)

// cannotConfirm marks err, from a step that confirms a name's single link (its
// count with the lookup, the kernel's entry for the handle, the change-time
// bracket, and on Windows the volume, ID and name-list queries), as
// ErrCannotConfirmSingleLink where the platform answered that it does not
// support the step (an error matching errors.ErrUnsupported: ENOTSUP, ENOSYS,
// ERROR_NOT_SUPPORTED and the like). Such an answer says the single link could
// not be confirmed, not that the file could not be read. Any other error, and
// one already carrying a more precise sentinel, is returned as it is. A refusal
// (ErrRefused) is one: a link that was found must not also read as one that
// could not be looked for.
func cannotConfirm(err error) error {
	if err == nil || !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, ErrRefused) ||
		errors.Is(err, ErrCannotConfirmSingleLink) || errors.Is(err, ErrUnsupportedFileSystem) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrCannotConfirmSingleLink, err)
}

// confirmNamed reports whether name below root is still the file f (whose Stat is
// info) and has exactly one link. "One link" and "the in-tree name is this file"
// are never true at the same instant for a file linked outside the tree, only at
// different ones, so a decision built from a count taken at one moment and a
// lookup taken at another can be interleaved by an attacker who unlinks and
// relinks the in-tree name. What decides is therefore a single instant that shows
// both:
//
//   - on unix, the lookup's own stat, which gives the name's identity and its link
//     count, bracketed by two stats of the handle. One lstat is a lookup of the
//     name and then a read of the attributes of the file it found, and those are
//     two moments: an unlink of the in-tree name that lands between them gives a
//     lookup that found the name and a count, read after the unlink, of one
//     (macOS did this in CI, on Manvi#33). Every link and unlink of any of the
//     file's names sets its change time, so the handle's change time before the
//     lookup, the lookup's and the handle's after the count must all be equal
//     (unchangedAcross): then no link count moved between the moment before the
//     name was found and the moment after its count was read, and the lookup's
//     identity and count are one observation. A change in between, an attack or
//     an ordinary write, sends the read round again. On macOS the bracket is
//     the guarantee, and only APFS, whose change times are in nanoseconds, is
//     allowed. On Linux the guarantee is handleStillNamed, and the bracket is a
//     backstop, since a Linux change time can be as coarse as a scheduler
//     tick. A file system where neither is known to hold refuses the read as
//     unsupported (singleLinkFileSystemAllowed);
//   - on Windows, the file's own list of its names, read from the handle in one
//     query: at that instant it has one name, and that name's parent is the
//     in-tree directory the name was looked up in, so it has no name outside the
//     tree (see countNameLinks). The lookup that compares the name's identity
//     with the handle happens at another moment; it is what tells a publish (the
//     name replaced) from the file, not what makes the read safe.
//
// What neither closes, and is accepted: the owner of the outside name can remove
// it, after which the file's only name is in the tree and it is read as an
// in-tree file. That needs the outside name's owner, not the repository. A
// change time coarser than the race (HFS+ keeps whole seconds; FAT, exFAT and
// network mounts can be as coarse) does not move between a link and an unlink in
// the same tick, which would blind the bracket; that is why macOS allows APFS
// only, whose change times are in nanoseconds and moved on every link-count
// change a probe observed. What APFS still leaves open: a lookup answered from a
// name cache entry that the kernel has not yet purged after an unlink that has
// already set the change time would pass the bracket; whether XNU can answer one
// is not known.
//
// A count above one is a refusal; any error is the caller's to return, with the
// verdict nameUnknown.
func confirmNamed(root *os.Root, f *os.File, info fs.FileInfo, name string) (nameVerdict, error) {
	before, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("treefile: inspecting %q before looking at its name again: %w", name, err)
	}
	named, err := lookupName(root, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nameGone, nil
	case err != nil:
		return 0, fmt.Errorf("treefile: looking again at %q: %w", name, err)
	case !os.SameFile(named, info):
		return nameReplaced, nil
	}
	afterNameLookup()
	n, known, err := nameLinkCount(root, f, named, name)
	switch {
	case errors.Is(err, errNotThisName):
		return nameReplaced, nil
	case errors.Is(err, ErrUnsupportedFileSystem):
		// Its own message names the file, the file system and the remedy.
		return 0, err
	case err != nil:
		return 0, fmt.Errorf("treefile: counting the links of %q with its lookup: %w", name, cannotConfirm(err))
	case !known:
		return 0, errNoNameLinkCount
	case n > 1:
		return 0, refusal(name, fmt.Sprintf("has %d hard links, so it may be a file outside the tree", n))
	case n == 0:
		// A name that is there has a link; none means the file left between the
		// lookup and the count.
		return nameReplaced, nil
	}
	// The lookup's count can still read one for a file linked outside the tree
	// while its in-tree name is being unlinked and relinked, on a kernel whose
	// lookup finds a name after the unlink dropped the count (see
	// handleStillNamed). The entry the handle was opened through, once unlinked,
	// is never the name again, so asking about it settles what the count could
	// not.
	still, err := checkHandleStillNamed(root, f, name)
	if err != nil {
		return 0, fmt.Errorf("treefile: confirming %q is still the file that was opened: %w", name, cannotConfirm(err))
	}
	if !still {
		return nameReplaced, nil
	}
	after, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("treefile: inspecting %q after counting its links: %w", name, err)
	}
	same, err := checkUnchangedAcross(before, named, after)
	if err != nil {
		return 0, fmt.Errorf("treefile: confirming %q: %w", name, cannotConfirm(err))
	}
	if !same {
		return nameReplaced, nil
	}
	return nameIsHandle, nil
}

// nameLinkCount is the link count of the file the name was just looked up as,
// taken in one observation with that lookup; known is false where the platform
// cannot take one. A variable so a test can stand in for such a platform.
var nameLinkCount = countNameLinks

// checkHandleStillNamed and checkUnchangedAcross are the other confirmation
// steps in confirmNamed; variables so tests can inject errors through ReadFile.
var (
	checkHandleStillNamed = handleStillNamed
	checkUnchangedAcross  = unchangedAcross
)

// Check opens name as ReadFile would and applies every refusal, without reading
// the body.
func Check(root *os.Root, name string, o ReadOptions) error {
	f, err := openRegular(root, name, o)
	if err != nil {
		return err
	}
	return f.Close()
}

// ReadFile reads the regular file name below root, through no link, within
// o.Limit. A name that is absent altogether wraps fs.ErrNotExist; every other
// failure to read an ordinary file wraps ErrRefused or names its cause.
//
// With o.SingleLink the name is confirmed again after the body is read, as it was
// before: still the file that was read, with one link, in one observation. A name
// that went away during the read is reported gone, a second link is refused, and
// a name replaced during the read is read again (a publish), within openRetries,
// and then reported as ErrUnstable. The bytes of a file the name no longer is are
// never returned as the name's.
func ReadFile(root *os.Root, name string, o ReadOptions) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		data, verdict, err := readOnce(root, name, o)
		switch {
		case err != nil:
			return nil, err
		case verdict == nameIsHandle:
			return data, nil
		case verdict == nameGone:
			return nil, fmt.Errorf("treefile: %q went away while it was being read: %w", name, fs.ErrNotExist)
		case verdict == nameReplaced && attempt < openRetries:
			continue
		case verdict == nameReplaced:
			return nil, unstableOpenError(name)
		default:
			return nil, noVerdict(name, verdict)
		}
	}
}

// readOnce is one open, read and (with o.SingleLink) confirmation of name.
func readOnce(root *os.Root, name string, o ReadOptions) (data []byte, verdict nameVerdict, err error) {
	f, err := openRegular(root, name, o)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			data, err = nil, errors.Join(err, closeErr)
		}
	}()
	data, err = io.ReadAll(io.LimitReader(f, o.Limit+1))
	if err != nil {
		return nil, 0, fmt.Errorf("treefile: reading %q: %w", name, err)
	}
	if int64(len(data)) > o.Limit {
		return nil, 0, fmt.Errorf("%w: %q grew past the %d-byte limit: %w", ErrRefused, name, o.Limit, ErrTooLarge)
	}
	afterRead()
	if !o.SingleLink {
		return data, nameIsHandle, nil
	}
	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("treefile: inspecting %q after reading it: %w", name, err)
	}
	verdict, err = confirmNamed(root, f, info, name)
	if err != nil || verdict != nameIsHandle {
		return nil, verdict, err
	}
	return data, nameIsHandle, nil
}

// ReadPrefix reads up to o.Limit bytes of the regular file name below root,
// enforcing every containment, link, FIFO, and SingleLink check that ReadFile
// enforces, without failing on files larger than o.Limit. When the file exceeds
// o.Limit, truncated is true and totalSize reports the observed file size.
func ReadPrefix(root *os.Root, name string, o ReadOptions) (data []byte, totalSize int64, truncated bool, err error) {
	for attempt := 0; ; attempt++ {
		data, totalSize, truncated, verdict, err := readOncePrefix(root, name, o)
		switch {
		case err != nil:
			return nil, 0, false, err
		case verdict == nameIsHandle:
			return data, totalSize, truncated, nil
		case verdict == nameGone:
			return nil, 0, false, fmt.Errorf("treefile: %q went away while it was being read: %w", name, fs.ErrNotExist)
		case verdict == nameReplaced && attempt < openRetries:
			continue
		case verdict == nameReplaced:
			return nil, 0, false, unstableOpenError(name)
		default:
			return nil, 0, false, noVerdict(name, verdict)
		}
	}
}

func readOncePrefix(root *os.Root, name string, o ReadOptions) (data []byte, totalSize int64, truncated bool, verdict nameVerdict, err error) {
	f, size, err := openRegularMode(root, name, o, true)
	if err != nil {
		return nil, 0, false, 0, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			data, err = nil, errors.Join(err, closeErr)
		}
	}()
	data, err = io.ReadAll(io.LimitReader(f, o.Limit+1))
	if err != nil {
		return nil, 0, false, 0, fmt.Errorf("treefile: reading %q: %w", name, err)
	}
	if int64(len(data)) > o.Limit {
		data = data[:o.Limit]
		truncated = true
	}
	if size > o.Limit {
		truncated = true
	}
	if int64(len(data)) > size {
		size = int64(len(data))
	}
	afterRead()
	if !o.SingleLink {
		return data, size, truncated, nameIsHandle, nil
	}
	info, err := f.Stat()
	if err != nil {
		return nil, 0, false, 0, fmt.Errorf("treefile: inspecting %q after reading it: %w", name, err)
	}
	verdict, err = confirmNamed(root, f, info, name)
	if err != nil || verdict != nameIsHandle {
		return nil, 0, false, verdict, err
	}
	return data, size, truncated, nameIsHandle, nil
}
