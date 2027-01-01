package devcouncil

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"
	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
)

// This file closes the check-then-act gap between policy evaluation and
// filesystem mutation. The ladder judges a path string at T0; a concurrent
// actor — a subagent fan-out, an allowed background command, anything faster
// than a human approval prompt — could otherwise swap a directory component
// for a symbolic link during the window, and the kernel would happily resolve
// the swapped chain at open time, writing the payload wherever the link
// points.
//
// The defence has two halves, and both are needed.
//
//  1. Identity pinning. At T0 every existing component's device/inode pair is
//     captured. At syscall time each of those components must still be the
//     very same object, or the operation refuses.
//
//  2. Descriptor traversal. At syscall time the path is walked one component
//     at a time through directory file descriptors (os.Root, which is openat2
//     RESOLVE_BENEATH on Linux and an openat/O_NOFOLLOW walk elsewhere) rather
//     than handed to the kernel as a string. Nothing is ever re-resolved from
//     the root by name after it has been verified, so there is no interval in
//     which a verified name can be pointed somewhere else before it is used.
//
// Half 1 alone was not enough, and its failure was not theoretical: identities
// can only be pinned for components that exist at T0, and writeFile
// legitimately creates missing directories. A request for "newdir/payload"
// pinned nothing but the repository root, created "newdir" at write time with
// no verification at all, and then opened the leaf by full path — so replacing
// "newdir" with a symbolic link during the approval dialog redirected the write
// out of the repository and the harness reported success. Components this
// operation creates are now verified exactly like pinned ones: created through
// the parent's descriptor, re-opened through that same descriptor, required to
// be a real directory (a link found where we expected our own new directory is
// a refusal, not something to follow), and used only as a descriptor
// thereafter.
//
// After the leaf is open, a final pass walks the held descriptors back up and
// requires each child to still be the entry its parent names — that catches a
// component renamed out from under the walk, which identity comparison alone
// cannot see because a rename preserves the inode.
//
// Residual, documented limits:
//
//   - Once a descriptor is held, a rename of that directory follows the
//     descriptor. The post-open pass detects any such move that completes
//     before the leaf is open; a move that races the pass itself is not
//     detectable this way. The window is microseconds of syscalls, never the
//     length of an approval dialog.
//   - os.Root refuses absolute symbolic links outright, even ones that resolve
//     back inside the repository. Such a link mid-path is now a refusal where
//     it used to be followed. That is a deliberate fail-closed narrowing.
//   - Symbolic links between two locations inside the repository are still
//     followed for components that existed at pin time, because that is the
//     tree policy evaluated; they cannot escape, since the walk is confined
//     beneath the root.

// componentIdentity holds the identity captured at policy time. The platform
// helper eagerly resolves Windows file IDs before the approval window begins.
type componentIdentity = safefile.Identity

func identityOf(fi fs.FileInfo) (componentIdentity, bool) {
	return safefile.PinIdentity(fi)
}

// singleNameFile checks git's preflight through the same non-destructive
// handle boundary as pinned reads and writes. A raced path or unavailable
// identity/link count must not be interpreted as an unaliased file.
func singleNameFile(name string, expected fs.FileInfo) bool {
	id, ok := identityOf(expected)
	if !ok {
		return false
	}
	f, err := safefile.OpenNoFollow(nil, name, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	opened, statErr := f.Stat()
	links, linkErr := safefile.LinkCount(f)
	closeErr := f.Close()
	if statErr != nil || linkErr != nil || closeErr != nil || links != 1 {
		return false
	}
	actual, ok := identityOf(opened)
	return ok && id.Equal(actual)
}

// aliasRefusal reports that the file at the pinned location carries more than
// one name, so the operation would reach a file the gate did not judge.
type aliasRefusal struct {
	rel    string
	links  uint64
	during string
}

func (e *aliasRefusal) Error() string {
	return fmt.Sprintf(
		"refusing to %s %q: %d names reach this file, so the %s would also reach it under a name "+
			"policy never judged (a hard link to a credential is how one gets laundered past the "+
			"secret-path rung). Break the link first — copy the file and replace the original with "+
			"the copy — if this operation is intended",
		e.during, e.rel, e.links, e.during)
}

// symlinkRefusal reports that traversal hit a symbolic link where the pinned
// expectation required the literal directory or file.
type symlinkRefusal struct {
	component string
	during    string
}

func (e *symlinkRefusal) Error() string {
	if e.during == "read" {
		// A read says it is a read and gives the remedy: the reader never
		// follows a final-component link, so what it can read is the file
		// itself.
		return fmt.Sprintf(
			"refusing to read %q: it is a symbolic link, and reading through links is how a file "+
				"outside the repository, or one the read gate withholds, reaches the model. "+
				"Replace the link with the file itself, or with a copy of it, to have it read", e.component)
	}
	return fmt.Sprintf(
		"refusing to %s through %q: it is a symbolic link, and following links is how a "+
			"contained path becomes an uncontained one", e.during, e.component)
}

// pinnedTarget is the T0 snapshot of where a relative path is supposed to
// land, taken while policy holds its view of the world.
type pinnedTarget struct {
	root string
	rel  string
	// parts is rel split on "/"; the last element is the leaf.
	parts []string
	// dirIDs[0] is the root's identity and dirIDs[i+1] is parts[i]'s, for the
	// components that existed at pin time. len(dirIDs) == firstMissing+1.
	dirIDs       []componentIdentity
	firstMissing int
	// targetExisted records whether the leaf existed at pin time; if it did,
	// its identity must still match when we open it.
	targetExisted bool
	targetIdent   componentIdentity
	// expect, when set, is the digest of the bytes the caller knows the leaf to
	// hold; the replace refuses unless the leaf still has exactly those bytes.
	expect    *contentDigest
	expectMsg string
}

// requireContent makes an overwrite conditional on the leaf still holding the
// bytes that hash to sum, checked inside the replace immediately before the
// rename. msgPath names the file in the refusal.
func (p *pinnedTarget) requireContent(sum contentDigest, msgPath string) {
	p.expect = &sum
	p.expectMsg = changedSinceReadMessage(msgPath)
}

// verifyContent refuses unless the leaf, read through the verified parent, is
// the pinned file and holds the bytes the caller required. A leaf that cannot
// be read back is a refusal: a check that could not run did not pass.
func (p *pinnedTarget) verifyContent(chain *verifiedChain, leaf string) (err error) {
	f, err := safefile.OpenNoFollow(chain.parent(), leaf, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("refusing to write %q: it could not be read back to check it is unchanged: %w", p.rel, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	id, err := p.checkOpened(f, chain, leaf, "write")
	if err != nil {
		return err
	}
	if !id.Equal(p.targetIdent) {
		return fmt.Errorf("refusing to write %q: the file at that path changed identity before the replace "+
			"(filesystem identity differs)", p.rel)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxToolReadBytes+1))
	if err != nil {
		return fmt.Errorf("refusing to write %q: it could not be read back to check it is unchanged: %w", p.rel, err)
	}
	var sum contentDigest
	h.Sum(sum[:0])
	if n > maxToolReadBytes || sum != *p.expect {
		return errors.New(p.expectMsg)
	}
	return nil
}

// pinnedDirID returns the T0 identity of directory component parts[i], and
// whether that component existed at pin time at all.
func (p *pinnedTarget) pinnedDirID(i int) (componentIdentity, bool) {
	if i < 0 || i >= p.firstMissing {
		return componentIdentity{}, false
	}
	return p.dirIDs[i+1], true
}

// pinWriteTarget resolves rel under root the way the policy layer understood
// it — following any symlinks once, here, under containment review — and
// snapshots the identities the later write will be held to. Call it BEFORE
// escalation prompts, so the clock the attacker races against is not the
// human one.
//
// Components that do not exist yet are tolerated: writeFile legitimately
// creates directories, so the snapshot records how far the existing chain
// reaches. The missing tail is not trusted for being absent — it is created
// and verified at write time, through descriptors, by openVerifiedParent.
func pinWriteTarget(root, rel string) (*pinnedTarget, error) { return pinForOp(root, rel, "write") }

// pinForOp is pinWriteTarget for an operation named op ("write", "read" or
// "remove"), so a refusal at pin time says which one it refused.
func pinForOp(root, rel, op string) (*pinnedTarget, error) {
	clean := path.Clean(filepath.ToSlash(rel))
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || clean == "." {
		return nil, fmt.Errorf("path %q is not a contained repository-relative path", rel)
	}

	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolving repository root: %w", err)
	}

	parts := strings.Split(clean, "/")
	pinned := &pinnedTarget{
		root:  rootResolved,
		rel:   clean,
		parts: parts,
	}
	rootFi, err := safefile.Stat(rootResolved)
	if err != nil {
		return nil, fmt.Errorf("inspecting repository root: %w", err)
	}
	rootID, ok := identityOf(rootFi)
	if !ok {
		return nil, fmt.Errorf("platform cannot identify directories; refusing to %s %q", op, rel)
	}
	pinned.dirIDs = append(pinned.dirIDs, rootID)

	// Walk the directory components that exist, resolving symlinks
	// deliberately and checking containment of every intermediate result, so
	// a link planted mid-chain cannot carry us out even before the leaf.
	current := rootResolved
	firstMissing := len(parts) - 1
	for i, part := range parts[:len(parts)-1] {
		next := filepath.Join(current, part)
		resolved, err := filepath.EvalSymlinks(next)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				firstMissing = i
				break
			}
			return nil, fmt.Errorf("resolving %q: %w", next, err)
		}
		if !containedUnder(rootResolved, resolved) {
			return nil, fmt.Errorf("directory component %q resolves outside the repository", part)
		}
		fi, err := safefile.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("inspecting %q: %w", resolved, err)
		}
		id, ok := identityOf(fi)
		if !ok || !fi.IsDir() {
			return nil, fmt.Errorf("path component %q of %q is not a directory", part, rel)
		}
		pinned.dirIDs = append(pinned.dirIDs, id)
		current = resolved
	}

	// The resolved leaf location: the verified chain plus whatever was
	// missing. It is inspected here and then deliberately forgotten — every
	// later syscall goes through descriptors, never through a whole path,
	// because a whole path is exactly what an attacker can re-point.
	pinned.firstMissing = firstMissing
	physical := filepath.Join(append([]string{current}, parts[firstMissing:]...)...)

	if firstMissing == len(parts)-1 {
		// The leaf's own directory exists; the leaf itself must never be a
		// symlink. (Distinct names, not re-used err: a shadowed error once
		// made every missing file look like an existing one.)
		leafFi, leafErr := safefile.Lstat(physical)
		if leafErr != nil && !errors.Is(leafErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("inspecting %q: %w", physical, leafErr)
		}
		if leafErr == nil && leafFi.Mode()&fs.ModeSymlink != 0 {
			return nil, &symlinkRefusal{component: parts[len(parts)-1], during: op}
		}
		if leafErr == nil {
			pinned.targetExisted = true
			id, ok := identityOf(leafFi)
			if !ok {
				return nil, fmt.Errorf("platform cannot identify files; refusing to %s %q", op, rel)
			}
			pinned.targetIdent = id
		}
	}
	return pinned, nil
}

// verifiedChain is the descriptor chain from the repository root down to the
// leaf's parent directory. Every element was verified as it was opened, and
// every element is a file descriptor: no name in it can be re-pointed.
type verifiedChain struct {
	// dirs[0] is the repository root; dirs[len-1] is the leaf's parent.
	dirs []*os.Root
	// ids[i] is the fstat identity of dirs[i] as opened.
	ids []componentIdentity
	// op is the verb used in refusal messages ("write", "read", "remove").
	op string
	// rel is the repository-relative path, for messages.
	rel string
}

func (c *verifiedChain) parent() *os.Root { return c.dirs[len(c.dirs)-1] }

func (c *verifiedChain) Close() {
	for _, d := range c.dirs {
		if d != nil {
			_ = d.Close()
		}
	}
}

// stillLinked re-checks, from the descriptors themselves, that every directory
// in the chain is still the entry its parent names. Identity comparison alone
// cannot see a rename — the inode survives it — but a renamed directory is no
// longer reachable under the name policy approved, and following a descriptor
// that has been moved out of the repository would be an escape. Lstat, not
// Stat: a symbolic link left behind under the old name must not resolve back
// to the directory it replaced.
func (c *verifiedChain) stillLinked(parts []string) error {
	rootFi, err := safefile.Lstat(c.rootPath())
	if err != nil {
		return fmt.Errorf("refusing to %s %q: the repository root vanished mid-operation: %w", c.op, c.rel, err)
	}
	rootID, ok := identityOf(rootFi)
	if !ok {
		return fmt.Errorf("platform cannot identify directories; refusing to %s %q", c.op, c.rel)
	}
	if !rootID.Equal(c.ids[0]) {
		return fmt.Errorf(
			"refusing to %s %q: the repository root changed identity mid-operation "+
				"(filesystem identity differs)", c.op, c.rel)
	}
	for i := 1; i < len(c.dirs); i++ {
		name := parts[i-1]
		fi, err := c.dirs[i-1].Lstat(name)
		if err != nil {
			return fmt.Errorf(
				"refusing to %s %q: directory component %q was unlinked or renamed mid-operation: %w",
				c.op, c.rel, name, err)
		}
		id, ok := identityOf(fi)
		if !ok {
			return fmt.Errorf("platform cannot identify directories; refusing to %s %q", c.op, c.rel)
		}
		if !id.Equal(c.ids[i]) {
			return fmt.Errorf(
				"refusing to %s %q: directory component %q changed identity or became a symbolic "+
					"link mid-operation (filesystem identity differs)",
				c.op, c.rel, name)
		}
	}
	return nil
}

func (c *verifiedChain) rootPath() string { return c.dirs[0].Name() }

// openVerifiedParent walks from the repository root to the leaf's parent
// directory through file descriptors, verifying every component — the ones
// pinned at T0 against their pinned identity, and the ones this call has to
// create against the fact that we created them and that what we re-open is a
// real directory rather than something planted in the window.
//
// create says whether missing directory components may be created; reads and
// removals pass false, so a vanished chain is a refusal rather than a
// resurrection.
//
// The caller owns the returned chain and must Close it.
func (p *pinnedTarget) openVerifiedParent(op string, create bool) (*verifiedChain, error) {
	root, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, fmt.Errorf("opening the repository root to %s %q: %w", op, p.rel, err)
	}
	chain := &verifiedChain{dirs: []*os.Root{root}, op: op, rel: p.rel}

	rootFi, err := root.Stat(".")
	if err != nil {
		chain.Close()
		return nil, fmt.Errorf("inspecting the repository root to %s %q: %w", op, p.rel, err)
	}
	rootID, ok := identityOf(rootFi)
	if !ok {
		chain.Close()
		return nil, fmt.Errorf("platform cannot identify directories; refusing to %s %q", op, p.rel)
	}
	if !rootID.Equal(p.dirIDs[0]) {
		chain.Close()
		return nil, fmt.Errorf(
			"refusing to %s %q: the repository root changed identity between policy evaluation "+
				"and open (filesystem identity differs)", op, p.rel)
	}
	chain.ids = append(chain.ids, rootID)

	for i, part := range p.parts[:len(p.parts)-1] {
		next, id, err := p.enterDir(chain.parent(), i, part, op, create)
		if err != nil {
			chain.Close()
			return nil, err
		}
		chain.dirs = append(chain.dirs, next)
		chain.ids = append(chain.ids, id)
	}
	return chain, nil
}

// enterDir opens one directory component through its parent's descriptor and
// returns it only if it is provably the directory this operation is entitled
// to enter.
func (p *pinnedTarget) enterDir(parent *os.Root, i int, name, op string, create bool) (*os.Root, componentIdentity, error) {
	var zero componentIdentity
	expected, fromPin := p.pinnedDirID(i)

	if !fromPin {
		// This component did not exist when policy looked. It gets no trust
		// from the pin, so it gets all of its trust from being created here
		// and inspected through the parent descriptor.
		if !create {
			return nil, zero, fmt.Errorf(
				"refusing to %s %q: directory component %q does not exist: %w", op, p.rel, name, fs.ErrNotExist)
		}
		if err := parent.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, zero, fmt.Errorf("creating directory %q for %q: %w", name, p.rel, err)
		}
		// EEXIST is tolerated — a concurrent legitimate write may have created
		// the same directory — but only if what is there is a real directory.
		// A symbolic link at a name we intended to create ourselves is an
		// attacker, not a race between two honest writers.
		li, err := parent.Lstat(name)
		if err != nil {
			return nil, zero, fmt.Errorf(
				"refusing to %s %q: inspecting the directory %q we just created: %w", op, p.rel, name, err)
		}
		if li.Mode()&fs.ModeSymlink != 0 {
			return nil, zero, &symlinkRefusal{component: name, during: op}
		}
		if !li.IsDir() {
			return nil, zero, fmt.Errorf(
				"refusing to %s %q: path component %q is not a directory", op, p.rel, name)
		}
		linkID, ok := identityOf(li)
		if !ok {
			return nil, zero, fmt.Errorf("platform cannot identify directories; refusing to %s %q", op, p.rel)
		}
		// From here on this component is held to the identity we just
		// established for it, exactly as a pinned one is held to T0's.
		expected = linkID
	}

	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, zero, fmt.Errorf(
			"refusing to %s %q: directory component %q could not be entered as the directory policy "+
				"evaluated — it changed identity or became a symbolic link: %w", op, p.rel, name, err)
	}
	fi, err := next.Stat(".")
	if err != nil {
		_ = next.Close()
		return nil, zero, fmt.Errorf("inspecting directory component %q of %q: %w", name, p.rel, err)
	}
	if !fi.IsDir() {
		_ = next.Close()
		return nil, zero, fmt.Errorf(
			"refusing to %s %q: path component %q is not a directory", op, p.rel, name)
	}
	id, ok := identityOf(fi)
	if !ok {
		_ = next.Close()
		return nil, zero, fmt.Errorf("platform cannot identify directories; refusing to %s %q", op, p.rel)
	}
	// The descriptor's own fstat — immune to any path game — must be the
	// directory we verified a moment ago.
	if !id.Equal(expected) {
		_ = next.Close()
		when := "between policy evaluation and open"
		if !fromPin {
			when = "between being created and being entered"
		}
		return nil, zero, fmt.Errorf(
			"refusing to %s %q: directory component %q changed identity %s "+
				"(possible symlink swap; filesystem identity differs)",
			op, p.rel, name, when)
	}
	return next, id, nil
}

// Seams for the durability steps of a write. They are variables so a test can
// make an fsync or a close fail, which no real disk will do on demand; nothing
// else assigns them.
var (
	syncFile  = func(f *os.File) error { return f.Sync() }
	closeFile = func(f *os.File) error { return f.Close() }
	syncDir   = syncdir.Root
	// beforeReplace runs once the replacement is durable and immediately before
	// the content precondition and the rename: the window a concurrent writer
	// can land in. A test changes the file here instead of racing a sleep.
	beforeReplace = func() {}
)

// leafName is the final component of the pinned path.
func (p *pinnedTarget) leafName() string { return p.parts[len(p.parts)-1] }

// Write stores data at the pinned location, refusing unless every component of
// the path — pinned or created by this very call — is provably the one policy
// evaluated at the moment the leaf is opened.
func (p *pinnedTarget) Write(data []byte, perm fs.FileMode) error {
	chain, err := p.openVerifiedParent("write", true)
	if err != nil {
		return err
	}
	defer chain.Close()

	leaf := p.leafName()
	// O_NONBLOCK so a FIFO planted at the target cannot park the harness
	// forever; O_NOFOLLOW as belt and braces where the platform honours it
	// (os.Root resolves in-root links itself, so the refusal below is what
	// actually carries the guarantee). No O_TRUNC: truncation happens after
	// the opened file has been proved to be the pinned one, so a refused
	// write never destroys the bystander it refused to write to.
	flags := os.O_WRONLY
	if p.targetExisted {
		// The file existed at pin time. It must still exist and still be that
		// same file; re-creating it would paper over a deletion race.
		if err := p.verifyLeafIdentity(chain, leaf); err != nil {
			return err
		}
	} else {
		// It did not exist at pin time, so this call must be the one that
		// creates it. O_EXCL makes that provable, and it is also what stops a
		// symbolic link planted at the name during the window from being
		// followed: O_CREAT|O_EXCL refuses an existing link outright rather
		// than creating a file at the far end of it.
		flags |= os.O_CREATE | os.O_EXCL
	}

	f, err := safefile.OpenNoFollow(chain.parent(), leaf, flags, perm)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return &symlinkRefusal{component: p.rel, during: "write"}
		}
		if !p.targetExisted && errors.Is(err, fs.ErrExist) {
			return fmt.Errorf(
				"refusing to write %q: it did not exist when policy evaluated it but something "+
					"was created at that name before the write (possible symlink swap)", p.rel)
		}
		return fmt.Errorf("opening %q: %w", p.rel, err)
	}
	// Closed explicitly on the paths that matter, because a close error is
	// where some failures are reported; this only covers the early returns.
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()

	openedID, err := p.checkOpened(f, chain, leaf, "write")
	if err != nil {
		return err
	}
	if p.targetExisted && !openedID.Equal(p.targetIdent) {
		return fmt.Errorf(
			"refusing to write %q: the file at that path changed identity between "+
				"policy evaluation and open (filesystem identity differs)",
			p.rel)
	}
	// Asked of the descriptor rather than of the pin, because a link created
	// during the approval window is exactly the case that matters, and fstat
	// on the open file cannot be raced by a later rename. The count comes from the same kernel handle.
	links, linkErr := safefile.LinkCount(f)
	if linkErr != nil {
		return fmt.Errorf("counting links of the opened file %q: %w", p.rel, linkErr)
	}
	if links > 1 {
		return &aliasRefusal{rel: p.rel, links: links, during: "write"}
	}

	if !p.targetExisted {
		// This call created the file, so a failure takes it away again: a
		// half-written file nobody had before is not a result.
		err := writeAndClose(f, bytes.NewReader(data))
		f = nil
		if err != nil {
			return errors.Join(fmt.Errorf("writing %q: %w", p.rel, err), p.discardCreated(chain, leaf, openedID))
		}
		return p.publishDir(chain)
	}

	// The file existed, so it is never written in place: a write that fails
	// part-way (ENOSPC, EDQUOT, EIO) would leave the operator's file truncated
	// or partial with the original gone. The new content goes to a sibling
	// inside the verified parent, is made durable, and replaces the original
	// by rename only after the original is proved to still be the pinned
	// file. Links beyond one name were refused above, so no alias is left
	// pointing at the old content. What a rename does not carry over —
	// ownership, ACLs, extended attributes — is the cost of the guarantee;
	// the permission bits are kept.
	mode := openedMode(f)
	if err := f.Close(); err != nil {
		f = nil
		return fmt.Errorf("closing %q: %w", p.rel, err)
	}
	f = nil
	return p.replaceByRename(chain, leaf, bytes.NewReader(data), mode)
}

// maybeChangedError is a write failure that happened after the target's bytes
// may already have changed, so the caller must still report the path as
// written: a checker told nothing changed would certify the old file.
type maybeChangedError struct{ err error }

func (e *maybeChangedError) Error() string { return e.err.Error() }
func (e *maybeChangedError) Unwrap() error { return e.err }

// WriteMayHaveChanged reports whether a failed write may have changed the file.
func WriteMayHaveChanged(err error) bool {
	var changed *maybeChangedError
	return errors.As(err, &changed)
}

// openedMode is the permission bits of an open file, or 0o644 when they cannot
// be read.
func openedMode(f *os.File) fs.FileMode {
	if info, err := f.Stat(); err == nil {
		return info.Mode().Perm()
	}
	return 0o644
}

// writeAndClose writes all of src, makes it durable, and closes f, returning the
// first failure. f is closed on every path.
func writeAndClose(f *os.File, src io.Reader) error {
	if _, err := io.Copy(f, src); err != nil {
		return errors.Join(err, closeFile(f))
	}
	if err := syncFile(f); err != nil {
		return errors.Join(err, closeFile(f))
	}
	return closeFile(f)
}

// discardCreated removes a file this call created and failed to finish, but
// only if the name still denotes that file.
func (p *pinnedTarget) discardCreated(chain *verifiedChain, leaf string, id componentIdentity) error {
	li, err := chain.parent().Lstat(leaf)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		// Whether the partial file is still there is not known.
		return &maybeChangedError{fmt.Errorf("inspecting the unfinished %q: %w", p.rel, err)}
	}
	if cur, ok := identityOf(li); !ok || !cur.Equal(id) {
		return nil
	}
	if err := chain.parent().Remove(leaf); err != nil {
		// The partial file is still there, so the path did change.
		return &maybeChangedError{fmt.Errorf("removing the unfinished %q: %w", p.rel, err)}
	}
	return nil
}

// publishDir makes the new directory entry durable. The data was synced
// already; this is what keeps the name after a crash. A failure here comes
// after the file is in place, so it is reported as a possible change.
func (p *pinnedTarget) publishDir(chain *verifiedChain) error {
	if err := syncDir(chain.parent()); err != nil {
		return &maybeChangedError{fmt.Errorf("syncing the directory of %q: %w", p.rel, err)}
	}
	return nil
}

// Install puts a file with src's content and exactly mode at the pinned
// location, replacing whatever file was there at pin time. The replacement is a
// rename, so another name of a replaced file keeps the old content.
func (p *pinnedTarget) Install(src io.Reader, mode fs.FileMode) error {
	chain, err := p.openVerifiedParent("write", true)
	if err != nil {
		return err
	}
	defer chain.Close()
	return p.replaceByRename(chain, p.leafName(), src, mode)
}

// replaceByRename writes src to a temp sibling of the leaf and renames it
// over the pinned file, or into place when there was none.
func (p *pinnedTarget) replaceByRename(chain *verifiedChain, leaf string, src io.Reader, mode fs.FileMode) error {
	parent := chain.parent()
	var (
		tmp  string
		tf   *os.File
		open error
	)
	for attempt := 0; attempt < 16; attempt++ {
		var nonce [8]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return fmt.Errorf("naming a temporary file beside %q: %w", p.rel, err)
		}
		tmp = fmt.Sprintf(".%s.%s.tmp", leaf, hex.EncodeToString(nonce[:]))
		tf, open = safefile.OpenNoFollow(parent, tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if !errors.Is(open, fs.ErrExist) {
			break
		}
	}
	if open != nil {
		return fmt.Errorf("creating a temporary file beside %q: %w", p.rel, open)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = parent.Remove(tmp)
		}
	}()

	// OpenFile applies the umask; the mode the operator's file had is restored
	// exactly.
	if err := tf.Chmod(mode); err != nil {
		return errors.Join(fmt.Errorf("setting the mode of the replacement for %q: %w", p.rel, err), closeFile(tf))
	}
	if err := writeAndClose(tf, src); err != nil {
		return fmt.Errorf("writing %q: %w", p.rel, err)
	}
	beforeReplace()
	// The window since the pin was verified included the whole write.
	if p.targetExisted {
		if err := p.verifyLeafIdentity(chain, leaf); err != nil {
			return err
		}
	} else if _, err := parent.Lstat(leaf); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("refusing to write %q: something was created at that name after policy evaluated it", p.rel)
	}
	if err := chain.stillLinked(p.parts); err != nil {
		return err
	}
	if p.expect != nil {
		if err := p.verifyContent(chain, leaf); err != nil {
			return err
		}
	}
	if err := parent.Rename(tmp, leaf); err != nil {
		return fmt.Errorf("replacing %q: %w", p.rel, err)
	}
	renamed = true
	return p.publishDir(chain)
}

// checkOpened proves that the descriptor just opened is a regular file that is
// still the entry named leaf in the verified parent, and that the whole
// directory chain was intact at that moment.
func (p *pinnedTarget) checkOpened(f *os.File, chain *verifiedChain, leaf, op string) (componentIdentity, error) {
	var zero componentIdentity
	// What did we actually just open? fstat reads the descriptor, not the
	// path, so a concurrent rename cannot confuse it.
	opened, err := f.Stat()
	if err != nil {
		return zero, fmt.Errorf("inspecting opened %q: %w", p.rel, err)
	}
	if !opened.Mode().IsRegular() {
		return zero, fmt.Errorf("refusing to %s %q: not a regular file", op, p.rel)
	}
	openedID, ok := identityOf(opened)
	if !ok {
		return zero, fmt.Errorf("platform cannot identify files; refusing to %s %q", op, p.rel)
	}
	// The open resolved a name; prove the name still denotes this exact file
	// in the verified directory, and that nothing in the chain moved while we
	// were opening it.
	li, err := chain.parent().Lstat(leaf)
	if err != nil {
		return zero, fmt.Errorf("refusing to %s %q: inspecting the opened entry: %w", op, p.rel, err)
	}
	if li.Mode()&fs.ModeSymlink != 0 {
		return zero, &symlinkRefusal{component: leaf, during: op}
	}
	linkID, ok := identityOf(li)
	if !ok {
		return zero, fmt.Errorf("platform cannot identify files; refusing to %s %q", op, p.rel)
	}
	if !linkID.Equal(openedID) {
		return zero, fmt.Errorf(
			"refusing to %s %q: the name resolved to a different file than the one opened "+
				"(filesystem identity differs)", op, p.rel)
	}
	if err := chain.stillLinked(p.parts); err != nil {
		return zero, err
	}
	return openedID, nil
}

// verifyLeafIdentity refuses early when the pinned leaf is already gone or has
// been replaced, so the failure names the swap rather than a bare ENOENT.
func (p *pinnedTarget) verifyLeafIdentity(chain *verifiedChain, leaf string) error {
	li, err := chain.parent().Lstat(leaf)
	if err != nil {
		return fmt.Errorf(
			"refusing to write %q: the file policy evaluated is no longer there: %w", p.rel, err)
	}
	if li.Mode()&fs.ModeSymlink != 0 {
		return &symlinkRefusal{component: leaf, during: "write"}
	}
	id, ok := identityOf(li)
	if !ok {
		return fmt.Errorf("platform cannot identify files; refusing to write %q", p.rel)
	}
	if !id.Equal(p.targetIdent) {
		return fmt.Errorf(
			"refusing to write %q: the file at that path changed identity between policy "+
				"evaluation and open (filesystem identity differs)",
			p.rel)
	}
	return nil
}

// Read reads the whole file at the pinned location through the same descriptor
// traversal and identity verification as Write: reading through a swapped
// directory is an exfiltration channel, not merely a wrong result. A limit of
// 0 means unlimited.
func (p *pinnedTarget) Read(limit int64) ([]byte, error) {
	if !p.targetExisted {
		return nil, fmt.Errorf("file %s does not exist: %w", p.rel, fs.ErrNotExist)
	}
	chain, err := p.openVerifiedParent("read", false)
	if err != nil {
		return nil, err
	}
	defer chain.Close()

	leaf := p.leafName()
	f, err := safefile.OpenNoFollow(chain.parent(), leaf, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, &symlinkRefusal{component: p.rel, during: "read"}
		}
		return nil, fmt.Errorf("opening %q: %w", p.rel, err)
	}
	defer f.Close()

	openedID, err := p.checkOpened(f, chain, leaf, "read")
	if err != nil {
		return nil, err
	}
	// A pinned read is the read half of a write — patchFile reads the file it
	// is about to rewrite — so the same rule applies: reading through a second
	// name is how the contents of a file the gate would have refused reach the
	// model. Unlink is left alone deliberately: removing one of several names
	// destroys no shared content, so refusing it would be over-refusal.
	links, linkErr := safefile.LinkCount(f)
	if linkErr != nil {
		return nil, fmt.Errorf("counting links of the opened file %q: %w", p.rel, linkErr)
	}
	if links > 1 {
		return nil, &aliasRefusal{rel: p.rel, links: links, during: "read"}
	}
	if !openedID.Equal(p.targetIdent) {
		return nil, fmt.Errorf(
			"refusing to read %q: the file changed identity between evaluation and open "+
				"(filesystem identity differs)", p.rel)
	}
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspecting opened %q: %w", p.rel, err)
	}
	if limit > 0 && st.Size() > limit {
		return nil, fmt.Errorf("refusing to read %q: %d bytes exceeds the %d-byte limit", p.rel, st.Size(), limit)
	}
	return readAtMost(f, p.rel, limit)
}

// readAtMost reads r to its end, refusing more than limit bytes when limit is
// positive. The size check before it is a stat, and a file that grows (or a
// pseudo-file that reports no size) between the stat and the read would
// otherwise be read to whatever length it reaches.
func readAtMost(r io.Reader, rel string, limit int64) ([]byte, error) {
	if limit > 0 {
		r = io.LimitReader(r, limit+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", rel, err)
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, fmt.Errorf("refusing to read %q: it grew past the %d-byte limit while being read", rel, limit)
	}
	return data, nil
}

// ReadPinned pins and then reads in one step, for callers that have no
// deliberation window between evaluation and read.
func ReadPinned(root, rel string, limit int64) ([]byte, error) {
	pinned, err := pinForOp(root, rel, "read")
	if err != nil {
		// Pinning is shared with the write; the refusal it names a write is a read here.
		var link *symlinkRefusal
		if errors.As(err, &link) && link.during == "write" {
			link.during = "read"
		}
		return nil, err
	}
	return pinned.Read(limit)
}

// WritePinned pins and then writes in one step: the leaf is created or replaced
// through the verified parent's descriptor, a symlink or a file with more than
// one name is refused, and an existing file keeps its permission bits (perm is
// for a file that did not exist). It is the write Manvi makes on its own behalf
// into a checkout, after the gate has judged the path.
func WritePinned(root, rel string, data []byte, perm fs.FileMode) error {
	pinned, err := pinWriteTarget(root, rel)
	if err != nil {
		return err
	}
	return pinned.Write(data, perm)
}

// Remove deletes the leaf at the pinned location through the verified parent's
// descriptor, refusing if the target did not exist at pin time, if any
// directory in the chain changed identity or became a symlink, or if the leaf
// changed identity, became a directory, or became a symlink.
func (p *pinnedTarget) Remove() error {
	if !p.targetExisted {
		return fmt.Errorf("file %s does not exist: %w", p.rel, fs.ErrNotExist)
	}
	chain, err := p.openVerifiedParent("remove", false)
	if err != nil {
		return err
	}
	defer chain.Close()

	leaf := p.leafName()
	li, err := chain.parent().Lstat(leaf)
	if err != nil {
		return fmt.Errorf("removing %q: %w", p.rel, err)
	}
	if li.Mode()&fs.ModeSymlink != 0 {
		return &symlinkRefusal{component: leaf, during: "remove"}
	}
	if li.IsDir() {
		return fmt.Errorf("refusing to remove %q: it is a directory", p.rel)
	}
	id, ok := identityOf(li)
	if !ok {
		return fmt.Errorf("platform cannot identify files; refusing to remove %q", p.rel)
	}
	if !id.Equal(p.targetIdent) {
		return fmt.Errorf(
			"refusing to remove %q: the file at that path changed identity between policy "+
				"evaluation and removal (filesystem identity differs)",
			p.rel)
	}
	if err := chain.stillLinked(p.parts); err != nil {
		return err
	}
	if err := chain.parent().Remove(leaf); err != nil {
		if errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.EPERM) {
			return fmt.Errorf("refusing to remove %q: it is a directory", p.rel)
		}
		return fmt.Errorf("removing %q: %w", p.rel, err)
	}
	return nil
}

// RemovePinned pins and then deletes the leaf in one step, for callers that
// have no deliberation window between evaluation and removal.
func RemovePinned(root, rel string) error {
	pinned, err := pinForOp(root, rel, "remove")
	if err != nil {
		return err
	}
	return pinned.Remove()
}

// containedUnder reports whether child is root itself or lies beneath it.
func containedUnder(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
