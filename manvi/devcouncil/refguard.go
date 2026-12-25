package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The post-exec ref guard.
//
// devcouncil_exec_command may run `git commit` (hooks included; since
// DevCouncil cc203919 the gate refuses --no-verify and inline commit-tree /
// update-ref as hard command.bypass_flag), and a command string is not a
// security boundary: sh
// builds the words it runs at run time (`git \<nl>commit`, `git${IFS}commit`,
// `{git,commit}`, positional parameters, `xargs git`, `| sh`), and anything
// else can commit for it (a renamed git, an interpreter, make, a script, a
// pre-commit hook that stages after a pre-exec check, commit-tree + update-ref).
// So the check is not made on the command. It is made on the outcome:
//
//  1. Before the shell runs, every ref in the repository at Registry root is
//     recorded (refs, refs/stash, and a detached HEAD).
//  2. After it returns, whatever the way it ended, every ref that changed or
//     appeared is read, and the commits newly reachable from it, and not from
//     any recorded oid, are listed (at most maxGuardCommits; more is an
//     unscanned set, reported as such and never scanned in part).
//  3. Each such commit is judged by treeContentLeaks, the commit tool's own
//     content scanner, against its parent(s), and by the secret-path names.
//  4. Only a ref whose new commits leak is rolled back, to its recorded oid
//     with `git update-ref <ref> <old> <current>` (a ref that did not exist is
//     deleted with `update-ref -d <ref> <current>`), so a ref an operator moved
//     meanwhile is not clobbered. The result is a hard violation naming the
//     ref, the commit and the files, never the value.
//
// A snapshot, scan or restore that fails is a violation too, with the exact
// ref and oid state and "manual intervention needed". It is never a pass. A
// snapshot that cannot be taken in a repository means the command is not run.
// A directory that is not a git repository is not guarded and does not fail.
//
// Two different results block. A commit that leaks is path.secret. A set the
// guard could not scan (over the cap, a timeout, an unreadable ref or worktree)
// is ruleRefUnscanned: the same hard block, because an unexamined commit is not
// a clean one, but never labelled or worded as a credential found.
//
// The index and working tree are not touched by a rollback: what a leaking
// commit recorded stays staged, like a commit the tool refused.
//
// Residuals, stated because the guard does not cover them:
//   - commit and push in one command line: the objects have left before the
//     check. The guard detects it and names the remote when a leaking ref is a
//     remote-tracking ref, and says so when the command mentions push or
//     send-pack. A plain `git push` is allowed by the command policy (only
//     force pushes are denied); the guard cannot un-send it.
//   - after a rollback the leaking object is still in the object database, and
//     `git push <remote> <sha>:refs/heads/x` on a later call delivers it: git
//     takes a raw object id as a push source, and no ref reaches it for the guard
//     to snapshot. The reflog entry of the rolled-back update names it too, and
//     both stay until git expires them;
//   - a repository other than the one at Registry root (a fresh `git init`, a
//     clone elsewhere); linked worktrees share refs and are covered;
//   - an object written but never referenced (hash-object -w, commit-tree
//     without update-ref), which no ref reaches;
//   - a leak committed between calls (by a process that outlived a call, or by
//     the operator) is reported on the next call, not rolled back: refGuard
//     keeps the last call's refs as a baseline and the harness never rewrites
//     what may be the operator's refs;
//   - the secret set is read after the command, from the files as they are then;
//   - a two-step disable: `mv .git .gitx`, a command run in what is then a
//     non-repository (not guarded), `mv .gitx .git`, then the commit. Same class
//     as commit-and-push: the guard looks at refs around one command, not at what
//     happens between two;
//   - an admin directory of a linked worktree that git cannot read, that git
//     itself lists as prunable with its directory gone, and that holds no ref
//     file, is skipped with a note; every other unreadable one refuses the
//     command (see snapshotRefs, which lists the namespaces covered);
//   - a ref git resolves from a file below objects/, logs/ or modules/ of a git
//     directory (`git push <remote> logs/x:refs/heads/z` delivers): those trees
//     are not walked, see refguard_rootfiles.go;
//   - a leak behind a symbolic link in a git directory (a link to a file, or a
//     file below a link to a directory) is reported and blocks every later
//     command, but is not put back: the link target is the user's, so a rollback
//     never replaces or writes through it;
//   - a git directory with more than maxRootWalkFiles entries or nested deeper
//     than maxRootWalkDepth refuses the command instead of being read in part;
//   - a repository on a git too old to say its ref format (before 2.46) is read as
//     the files backend, which is the only one such a git can have;
//   - the admin-directory shapes that are refused rather than read (a link or
//     other non-directory, non-regular entry under worktrees/, a HEAD without a
//     gitdir file, a file below an admin directory's refs/ outside refs/worktree,
//     refs/bisect or refs/rewritten, and any file below its worktrees/; see
//     checkAdminDir) have no rollback: the command that made one is blocked as
//     ref.unscanned and the file stays, and every later command is refused before
//     it runs until the operator removes it;
//   - a leak committed in the same command as one of those refused shapes is
//     never rolled back: the after-snapshot fails, the baseline is cleared, and
//     once the operator removes the shape the next call runs with the leaking ref
//     in place. The refused shapes are cheap for a command to make;
//   - ref.unscanned blocks only the call that caused it: an over-cap, timed-out
//     or unreadable outcome is not rolled back, and the unscanned tip joins the
//     next call's baseline, so a push of it on the next call delivers. A restart,
//     or a sub-agent Registry (ForWorktree builds a new one), starts with no
//     baseline at all. Nothing in the harness can scan an over-cap set;
//   - the raw-sha push, the objects/logs/modules trees and the two entries just
//     before are tracked by card ft-fec1ac5b;
//   - rollback is per Registry, not per author. Overlap with another writer is
//     detected only between exec_command calls of one Registry, so a leaking
//     commit that an operator or a sub-agent of another Registry made during
//     this command's window is rolled back with the command's own. The guard
//     cannot tell whose commit it is, because attribution needs an identity
//     (committer, session) that a ref snapshot does not carry. Scoping rollback
//     to attributable commits is an owner decision, not made here.
const maxGuardCommits = 200

// ruleRefUnscanned is the rule id of a guard result that is not a finding: the
// guard could not read or scan what a command (or the interval between two
// commands) made reachable, so it cannot say whether a credential is in it. It
// blocks like a leak does (hard, no grant), because an unexamined commit is not
// a clean one, but it is a different rule on purpose: path.secret says a
// credential was found, and a fetch of 300 foreign commits found none.
const ruleRefUnscanned = "ref.unscanned"

var pushWord = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b(push|send-pack)\b`)
})

// refSnapshot is every ref's oid at one moment; a detached HEAD is "HEAD".
type refSnapshot struct {
	refs map[string]string
	// scanned is the linked worktrees whose own refs were read; skipped is the
	// ones that were not, with why. See snapshotRefs.
	scanned map[string]bool
	skipped map[string]string
	// files is the object ids of each ref-source file (ORIG_HEAD, FETCH_HEAD and
	// the like), by path; refs holds one entry per id. See refguard_rootfiles.go.
	files map[string][]string
	// raw is each such file's bytes, so a rollback writes back exactly what was
	// there; viaLink marks the files reached through a symbolic link.
	raw     map[string][]byte
	viaLink map[string]bool
}

func (r *Registry) snapshotRefs(ctx context.Context) (*refSnapshot, error) {
	dirs, derr := r.adminDirs(ctx)
	if derr != nil {
		// Whether this is a repository is not read from git's message, which is
		// translated by locale (and by the fake or wrapper a PATH may supply). It
		// is read from the tree: git finds a repository through a .git entry in
		// the directory or an ancestor, or because the directory is itself a bare
		// one, and a directory with neither has nothing to guard. Any other
		// failure, including one inside a repository, is an error: the command
		// is not run.
		if !insideRepository(r.deps.Root) {
			return nil, nil
		}
		return nil, derr
	}
	args := []string{"for-each-ref", "--format=%(objectname) %(refname) %(symref)"}
	if dirs.reftable {
		// A reftable repository keeps its root refs (ORIG_HEAD and any name a command
		// makes) in the stack, where neither the namespaces below nor a file walk
		// sees them; git lists them with this flag.
		args = append(args, "--include-root-refs")
	}
	out, err := runGit(ctx, r.deps.Root, args...)
	if err != nil {
		return nil, fmt.Errorf("listing refs: %w", err)
	}
	snap := &refSnapshot{refs: map[string]string{}, scanned: map[string]bool{}, skipped: map[string]string{},
		files: map[string][]string{}, raw: map[string][]byte{}, viaLink: map[string]bool{}}
	if err := addRefRecords(snap, "", out); err != nil {
		return nil, err
	}
	// Every worktree has a HEAD of its own, and a detached one is a ref that
	// for-each-ref does not list. A symbolic HEAD is its branch, already listed.
	// The per-worktree namespaces of the other worktrees are not listed from
	// here either, so each is read through its administrative directory.
	list, err := runGit(ctx, r.deps.Root, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("listing worktrees: %w", err)
	}
	entries := parseWorktrees(list)
	admins, mainGit := dirs.admins, dirs.mainGit()
	adminOf := map[string]string{} // working-tree path -> admin dir, from the gitdir files
	for _, a := range admins {
		if p := adminWorktreePath(a); p != "" {
			adminOf[p] = a
		}
	}
	for i, wt := range entries {
		if wt.detached && wt.head != "" {
			if admin, ok := adminOf[wt.path]; ok && i != 0 {
				snap.refs[adminKey(admin, "HEAD")] = wt.head
			} else {
				snap.refs[worktreeKey(wt.path, "HEAD")] = wt.head
			}
		}
	}
	// The per-worktree refs git resolves from this root, by namespace:
	//   - this root's own refs/worktree, refs/bisect, refs/rewritten and HEAD: in
	//     the root listing above;
	//   - the main worktree's, when the root is a linked worktree (every GitPulse
	//     and Manvi lane): `main-worktree/refs/<ns>/...` resolves to them, the root
	//     listing does not show them, so they are read through the common git
	//     directory (mainGit);
	//   - each other linked worktree's: `worktrees/<id>/refs/<ns>/...`, read
	//     through its admin directory <common>/worktrees/<id> for EVERY one that
	//     exists, listed or not, prunable-looking or not.
	// `git --git-dir=<dir>` reads and writes them with no working tree at all, so
	// whether the working tree exists, was moved, lost its .git or has a garbage
	// one changes nothing about where those refs are or who can move them.
	//
	// The guarantee. Every ref in those namespaces that git can list is in the
	// snapshot. An admin directory git cannot list (no HEAD, a broken HEAD) is
	// still a ref source if it holds a ref file under those namespaces, because
	// git resolves `worktrees/<id>/refs/<ns>/x` through it regardless
	// (hasRefSource); that is an error, so the command is not run, and one made by
	// a command is reported unscanned after it. It is skipped only when git has
	// abandoned it (prunable, directory gone) AND it holds no ref source, which is
	// a directory `git worktree prune` would remove and no ref can be read from.
	// Ref-source files (ORIG_HEAD, FETCH_HEAD, MERGE_HEAD, any name a command
	// creates in a git directory) are read directly, below; see
	// refguard_rootfiles.go for what is and is not read.
	// A skipped one that was readable before the command is reported unscanned
	// (unreadableNow). One that becomes readable again is read as new refs against
	// a snapshot that lacked them and scanned.
	if mainGit != "" {
		own, err := r.listPerWorktreeRefs(ctx, mainGit, dirs.reftable)
		if err != nil {
			return nil, fmt.Errorf("listing the main worktree's own refs in %s: %w", mainGit, err)
		}
		if err := addRefRecords(snap, mainGit, own); err != nil {
			return nil, err
		}
		snap.scanned[mainGit] = true
	}
	for _, admin := range admins {
		own, err := r.listPerWorktreeRefs(ctx, admin, dirs.reftable)
		if err != nil {
			if why := prunableAndGone(entries, admin); why != "" && !hasRefSource(admin, dirs.hashLen) {
				snap.skipped[admin] = why
				continue
			}
			return nil, fmt.Errorf("listing the refs of the linked worktree administered in %s: %w", admin, err)
		}
		if err := addRefRecords(snap, admin, own); err != nil {
			return nil, err
		}
		snap.scanned[admin] = true
	}
	// Ref-source files (ORIG_HEAD, FETCH_HEAD, MERGE_HEAD, any root name a command
	// creates): the root's own git directory, the common one when the root is a
	// linked worktree, and every admin directory git did not abandon.
	scan := []string{dirs.own}
	if mainGit != "" {
		scan = append(scan, mainGit)
	}
	for _, admin := range admins {
		if _, skipped := snap.skipped[admin]; !skipped {
			scan = append(scan, admin)
		}
	}
	for _, dir := range scan {
		files, err := walkRootFiles(dir, dirs.hashLen)
		if err != nil {
			return nil, err
		}
		addRootFiles(snap, files)
	}
	if err := r.markAbsent(ctx, snap, dirs.common); err != nil {
		return nil, err
	}
	return snap, nil
}

// listPerWorktreeRefs lists the refs a git directory keeps for its worktree:
// refs/worktree, refs/bisect and refs/rewritten. A reftable stack has no such
// namespaces to ask for and holds the root refs too, so it is listed whole with
// --include-root-refs and narrowed here to those, which is dearer and only for
// reftable repositories.
func (r *Registry) listPerWorktreeRefs(ctx context.Context, gitDir string, reftable bool) (string, error) {
	if !reftable {
		return runGit(ctx, r.deps.Root, "--git-dir="+gitDir, "for-each-ref", "--format=%(objectname) %(refname) %(symref)",
			"refs/worktree", "refs/bisect", "refs/rewritten")
	}
	out, err := runGit(ctx, r.deps.Root, "--git-dir="+gitDir, "for-each-ref", "--format=%(objectname) %(refname) %(symref)", "--include-root-refs")
	if err != nil {
		return "", err
	}
	var keep []string
	for _, line := range strings.Split(out, "\n") {
		_, rest, _ := strings.Cut(line, " ")
		name, _, _ := strings.Cut(rest, " ")
		if name == "" || name == "HEAD" {
			continue // HEAD is read through `worktree list`.
		}
		if !strings.HasPrefix(name, "refs/") || strings.HasPrefix(name, "refs/worktree/") ||
			strings.HasPrefix(name, "refs/bisect/") || strings.HasPrefix(name, "refs/rewritten/") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n"), nil
}

// gitDirs is every git directory a ref can be read from at the root.
type gitDirs struct {
	// own is the root's git directory; common is the shared one (the same
	// directory unless the root is a linked worktree).
	own, common string
	// admins is <common>/worktrees/*, the administrative directory of every
	// linked worktree git still has a directory for, whether or not it lists it,
	// without the root's own.
	admins []string
	// hashLen is the length of an object id in hex digits (40, or 64 for sha256),
	// and reftable says the repository keeps its refs in reftable.
	hashLen  int
	reftable bool
}

// mainGit is the common git directory when the root is a linked worktree, where
// the main worktree keeps its own refs; "" otherwise.
func (d gitDirs) mainGit() string {
	if realPath(d.common) != realPath(d.own) {
		return d.common
	}
	return ""
}

// parseGitDirs reads adminDirs' rev-parse answer.
func parseGitDirs(out string) (gitDirs, error) {
	dirs := gitDirs{hashLen: 40}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 || len(lines) > 4 || strings.TrimSpace(lines[0]) == "" || strings.TrimSpace(lines[1]) == "" {
		return gitDirs{}, fmt.Errorf("git named no common directory: %q", out)
	}
	dirs.common, dirs.own = strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	if len(lines) == 4 {
		switch strings.TrimSpace(lines[2]) {
		case "sha1":
		case "sha256":
			dirs.hashLen = 64
		default:
			return gitDirs{}, fmt.Errorf("git named an object format this guard does not know: %q", lines[2])
		}
		switch strings.TrimSpace(lines[3]) {
		case "files", "--show-ref-format":
			// rev-parse prints an option it does not know and exits 0. A git from
			// before --show-ref-format (2.46) refuses to open a reftable repository
			// it cannot read, so the refs it answers for are files.
		case "reftable":
			dirs.reftable = true
		default:
			return gitDirs{}, fmt.Errorf("git named a ref format this guard does not know: %q", lines[3])
		}
	}
	return dirs, nil
}

func (r *Registry) adminDirs(ctx context.Context) (gitDirs, error) {
	out, err := runGit(ctx, r.deps.Root, "rev-parse", "--path-format=absolute", "--git-common-dir", "--absolute-git-dir", "--show-object-format", "--show-ref-format")
	if err != nil {
		// --show-object-format came with git 2.29.
		out, err = runGit(ctx, r.deps.Root, "rev-parse", "--path-format=absolute", "--git-common-dir", "--absolute-git-dir")
		if err != nil {
			return gitDirs{}, fmt.Errorf("finding the common git directory: %w", err)
		}
	}
	dirs, err := parseGitDirs(out)
	if err != nil {
		return gitDirs{}, err
	}
	ownReal := realPath(dirs.own)
	dir := filepath.Join(dirs.common, "worktrees")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return dirs, nil
	}
	if err != nil {
		return gitDirs{}, fmt.Errorf("listing %s: %w", dir, err)
	}
	// When the root is itself a linked worktree, the root listing already shows
	// that worktree's own refs under their plain names, so its admin directory
	// (its own git dir) is left out: read twice, one leak would be two entries
	// and the second rollback would fail its compare-and-swap.
	for _, e := range ents {
		a := filepath.Join(dir, e.Name())
		if !e.IsDir() {
			if e.Type().IsRegular() {
				continue // git ignores a plain file there.
			}
			// A symbolic link, or on Windows a junction (reported as irregular since Go
			// 1.23): git resolves worktrees/<id>/... through it as through a directory.
			return gitDirs{}, fmt.Errorf("the administrative directory %s is a link or other non-directory entry; the refs reached through it are not read", a)
		}
		// The root's own admin directory is checked too: git resolves
		// worktrees/<own-id>/refs/heads/y through it by that literal path.
		if err := checkAdminDir(a); err != nil {
			return gitDirs{}, err
		}
		if realPath(a) == ownReal {
			continue
		}
		dirs.admins = append(dirs.admins, a)
	}
	sort.Strings(dirs.admins)
	return dirs, nil
}

// maxAdminEntries bounds what checkAdminDir looks at in one admin directory.
const maxAdminEntries = 10000

// checkAdminDir refuses an admin directory holding a ref source the snapshot
// does not read, so that nothing git resolves through it is left unexamined:
//   - a HEAD but no gitdir file: `git worktree list` omits the directory, and git
//     still resolves worktrees/<id>/HEAD through it;
//   - a file below refs/ outside the per-worktree namespaces the snapshot lists,
//     or below worktrees/: `git update-ref worktrees/<id>/refs/heads/y` writes
//     <admin>/refs/heads/y and git resolves it by that literal path. The
//     ref-source walk (refguard_rootfiles.go) skips both trees.
//
// There is no rollback for these: the command is not run when one exists before
// it, and one a command makes is reported unscanned, with the file left for the
// operator. A real admin directory holds neither.
func checkAdminDir(admin string) error {
	if _, err := os.Lstat(filepath.Join(admin, "gitdir")); errors.Is(err, fs.ErrNotExist) {
		if _, herr := os.Lstat(filepath.Join(admin, "HEAD")); !errors.Is(herr, fs.ErrNotExist) {
			return fmt.Errorf("the administrative directory %s has a HEAD but no gitdir file: git does not list its worktree and resolves worktrees/<id>/HEAD through it", admin)
		}
	} else if err != nil {
		return fmt.Errorf("examining the administrative directory %s: %w", admin, err)
	}
	if err := checkLiteralRefTree(filepath.Join(admin, "refs"), true); err != nil {
		return err
	}
	return checkLiteralRefTree(filepath.Join(admin, "worktrees"), false)
}

// checkLiteralRefTree errors when dir holds a file (or link), or more than
// maxAdminEntries entries. With perWorktree, dir is an admin directory's refs/
// and the subtrees worktree, bisect and rewritten are left out: git lists those.
func checkLiteralRefTree(dir string, perWorktree bool) error {
	count := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if count++; count > maxAdminEntries {
			return fmt.Errorf("more than %d entries", maxAdminEntries)
		}
		if d.IsDir() {
			if perWorktree && filepath.Dir(p) == dir {
				switch d.Name() {
				case "worktree", "bisect", "rewritten":
					return fs.SkipDir
				}
			}
			return nil
		}
		return fmt.Errorf("%s is a ref git resolves by its literal path (worktrees/<id>/refs/... or worktrees/<id>/worktrees/...), which the snapshot does not read", p)
	})
	if err != nil {
		return fmt.Errorf("reading %s: %w", dir, err)
	}
	return nil
}

// hasRefSource reports whether an admin directory holds anything git resolves a
// ref from: a file or link under refs/worktree, refs/bisect or refs/rewritten, a
// packed-refs file, a reftable directory, or a ref-source file (see
// refguard_rootfiles.go). It errs toward "yes": an entry it
// cannot examine counts, because the answer decides whether an unreadable admin
// directory may be skipped.
func hasRefSource(admin string, hashLen int) bool {
	for _, name := range []string{"packed-refs", "reftable"} {
		if _, err := os.Lstat(filepath.Join(admin, name)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	for _, ns := range []string{"worktree", "bisect", "rewritten"} {
		found := false
		err := filepath.WalkDir(filepath.Join(admin, "refs", ns), func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				found = true
				return fs.SkipAll
			}
			if !d.IsDir() {
				found = true
				return fs.SkipAll
			}
			return nil
		})
		if found || err != nil {
			return true
		}
	}
	// A ref-source file at the top of it (ORIG_HEAD and the like) is read the
	// same way: git resolves `worktrees/<id>/ORIG_HEAD` through it as well.
	files, err := walkRootFiles(admin, hashLen)
	return err != nil || len(files) > 0
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// adminWorktreePath is the working-tree path an admin directory's gitdir file
// names (it holds "<worktree>/.git"), or "" when it cannot be read.
func adminWorktreePath(admin string) string {
	b, err := os.ReadFile(filepath.Join(admin, "gitdir")) // #nosec G304 -- the gitdir file of an admin directory git itself listed under the common dir.
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(b))
	if line == "" {
		return ""
	}
	return filepath.Dir(line)
}

// prunableAndGone says why an admin directory whose refs git cannot read may be
// skipped: git lists its worktree as prunable and the directory is gone. "" means
// it may not.
func prunableAndGone(entries []worktreeEntry, admin string) string {
	path := adminWorktreePath(admin)
	if path == "" {
		return ""
	}
	for _, wt := range entries {
		// git prints a worktree's path with forward slashes on every platform and
		// the gitdir file holds the same spelling, but adminWorktreePath returns
		// filepath.Dir of it, which is backslash-spelled on Windows: compared raw,
		// no prunable worktree ever matched there and every stale one refused exec.
		if filepath.Clean(wt.path) != path || !wt.prunable {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return "git lists its worktree as prunable and the directory is gone"
		}
	}
	return ""
}

// insideRepository reports whether git could find a repository from dir: a .git
// entry (directory, or the file of a linked worktree or submodule) in dir or an
// ancestor, or dir being a bare repository. It errs toward "yes": an entry it
// cannot examine counts, because the answer decides whether a failing git is
// ignored.
func insideRepository(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	if isBareRepoShape(abs) {
		return true
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

func isBareRepoShape(dir string) bool {
	for _, name := range []string{"HEAD", "objects", "refs"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

func addRefRecords(snap *refSnapshot, worktree, out string) error {
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		oid, rest, ok := strings.Cut(line, " ")
		if !ok {
			return fmt.Errorf("git answered an unreadable ref record: %q", line)
		}
		name, sym, _ := strings.Cut(rest, " ")
		if name == "HEAD" || sym != "" && !strings.HasPrefix(name, "refs/") {
			continue // a symbolic root ref is its target, which is listed itself.
		}
		if worktree != "" {
			name = adminKey(worktree, name)
		}
		snap.refs[name] = oid
	}
	return nil
}

// worktreeKey names a ref of a worktree that is addressed by its directory (the
// main worktree's detached HEAD). Ref names hold no colon, so the last one
// splits it.
func worktreeKey(path, ref string) string { return "worktree:" + path + ":" + ref }

// adminKey names a ref of a linked worktree, addressed by its administrative
// directory so that it can be read and restored with no working tree.
// The "@" after the prefix marks it: a worktree path never starts with one.
func adminKey(admin, ref string) string { return "worktree:@" + admin + ":" + ref }

// refLocation is where a snapshot key lives: the directory to run git in, the
// global arguments that point it at the right git directory, and the ref's name
// there.
func (r *Registry) refLocation(key string) (dir string, global []string, name string) {
	if rest, ok := strings.CutPrefix(key, "worktree:"); ok {
		i := strings.LastIndex(rest, ":")
		if admin, isAdmin := strings.CutPrefix(rest[:i], "@"); isAdmin {
			return r.deps.Root, []string{"--git-dir=" + admin}, rest[i+1:]
		}
		return rest[:i], nil, rest[i+1:]
	}
	return r.deps.Root, nil, key
}

type worktreeEntry struct {
	path, head     string
	detached, bare bool
	prunable       bool
}

// parseWorktrees reads `git worktree list --porcelain`: blank-line separated
// records of "worktree <path>", "HEAD <oid>", "branch <ref>", "detached",
// "bare", "locked [reason]" and "prunable [reason]".
func parseWorktrees(out string) []worktreeEntry {
	var entries []worktreeEntry
	var cur *worktreeEntry
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			entries = append(entries, worktreeEntry{path: strings.TrimPrefix(line, "worktree ")})
			cur = &entries[len(entries)-1]
		case cur == nil:
		case strings.HasPrefix(line, "HEAD "):
			cur.head = strings.TrimPrefix(line, "HEAD ")
		case line == "detached":
			cur.detached = true
		case line == "bare":
			cur.bare = true
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.prunable = true
		}
	}
	return entries
}

func (s *refSnapshot) oids() []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s.refs {
		oid := entryOID(v)
		if strings.HasSuffix(v, absentMark) {
			continue // an object that is not there is not a base to walk from.
		}
		if !seen[oid] {
			seen[oid] = true
			out = append(out, oid)
		}
	}
	sort.Strings(out)
	return out
}

// guardedRef is one ref that moved, with what happened to it.
type guardedRef struct {
	Ref      string   `json:"ref"`
	Was      string   `json:"was,omitempty"`
	Now      string   `json:"now"`
	Commits  []string `json:"commits,omitempty"`
	Files    []string `json:"files,omitempty"`
	Restored bool     `json:"restored"`
	// RestoreTo is where a worktree's detached HEAD that did not exist before
	// the command is put back: the parent of the oldest new commit.
	RestoreTo string `json:"restore_to,omitempty"`
	Problem   string `json:"problem,omitempty"`
}

// refViolation is what the guard found, ready to become a tool result.
type refViolation struct {
	refs   []guardedRef
	manual bool
	notes  []string
	// between marks commits found on refs that moved between agent calls: they
	// are reported, never rolled back.
	between bool
}

// verifyRefs is the after half of the guard. It returns nil when no ref moved
// or every new commit is clean, and the refs as they stand once any rollback is
// done (nil when they could not be read), which is the next call's baseline.
func (r *Registry) verifyRefs(ctx context.Context, before *refSnapshot, command string) (*refViolation, *refSnapshot) {
	if before == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*gitTimeout)
	defer cancel()

	after, err := r.snapshotRefs(ctx)
	if err != nil || after == nil {
		return &refViolation{manual: true, notes: []string{
			fmt.Sprintf("the refs could not be read after the command (%v); whether it committed a secret is unknown", err),
			"recorded refs before the command: " + describeRefs(before.refs),
		}}, nil
	}
	v := r.judgeMoves(ctx, before, after, true)
	if v != nil {
		v.notes = append(v.notes, r.pushNotes(v.refs, command)...)
	}
	return v, after
}

// moveVerdict is what scanning the commits a ref gained came to. It depends on
// the new object id alone, so it is made once for every entry that carries it:
// a fetch of a thousand branches writes the same tip into a thousand
// refs/remotes entries and into FETCH_HEAD, and judging each again is the
// difference between a minute and many.
type moveVerdict struct {
	newCommits []string
	leaking    []string
	files      []string
	problem    string
	manual     bool
}

func (r *Registry) judgeOID(ctx context.Context, set secretFileSet, now string, base []string, verdicts map[string][]stagedLeak) *moveVerdict {
	mv := &moveVerdict{}
	commits, tags, nonCommitKind, peeledOID, err := r.classifyNewCommits(ctx, now, base)
	if err != nil {
		mv.problem = fmt.Sprintf("the commits it added could not be listed: %v", err)
		mv.manual = true
		return mv
	}
	files := map[string]bool{}
	leakingSet := map[string]bool{}
	addLeaking := func(id string) {
		if !leakingSet[id] {
			leakingSet[id] = true
			mv.leaking = append(mv.leaking, id)
		}
	}
	if len(tags) > 0 {
		tagItems := make([]batchItem, 0, len(tags))
		tagByLabel := make(map[string]string, len(tags))
		for _, tagOID := range tags {
			label := fmt.Sprintf("(tag %s)", tagOID[:min(12, len(tagOID))])
			tagItems = append(tagItems, batchItem{id: tagOID, label: label, objType: "tag"})
			tagByLabel[label] = tagOID
		}
		if err := r.scanBlobs(ctx, set, tagItems, func(path, _ string) {
			files[path] = true
			if tagOID, ok := tagByLabel[path]; ok {
				addLeaking(tagOID)
			} else {
				addLeaking(now)
			}
		}); err != nil {
			mv.problem = fmt.Sprintf("tag object %s could not be scanned: %v", now, err)
			mv.manual = true
			return mv
		}
	}
	switch {
	case nonCommitKind != "":
		nonCommit := r.judgeNonCommit(ctx, set, now, nonCommitKind, peeledOID)
		if nonCommit.problem != "" {
			mv.problem = nonCommit.problem
		}
		mv.manual = mv.manual || nonCommit.manual
		for _, id := range nonCommit.leaking {
			addLeaking(id)
		}
		for _, f := range nonCommit.files {
			files[f] = true
		}
	case len(commits) > maxGuardCommits:
		mv.problem = fmt.Sprintf("it added more than %d commits, too many to scan; none were scanned", maxGuardCommits)
		mv.manual = true
	default:
		mv.newCommits = commits
		for _, c := range commits {
			leaks, seen := verdicts[c]
			if !seen {
				leaks, err = r.commitLeaks(ctx, set, c)
				if err != nil {
					mv.problem = fmt.Sprintf("commit %s could not be scanned: %v", c, err)
					mv.manual = true
					break
				}
				verdicts[c] = leaks
			}
			if len(leaks) > 0 {
				addLeaking(c)
				for _, l := range leaks {
					files[l.Path] = true
				}
			}
		}
	}
	for f := range files {
		mv.files = append(mv.files, f)
	}
	sort.Strings(mv.files)
	return mv
}

// judgeNonCommit inspects a ref target that peels to a non-commit object (a
// blob or a tree) against set.blobs, set.values, KnownSecret, and (for trees)
// secretPaths. Any secret match marks now as leaking so judgeMoves rolls back
// the ref; an unreadable object or a tree exceeding the entry cap fails closed
// with manual intervention required.
func (r *Registry) judgeNonCommit(ctx context.Context, set secretFileSet, now, kind, peeledOID string) *moveVerdict {
	mv := &moveVerdict{}
	files := map[string]bool{}
	recordHit := func(path, _ string) {
		files[path] = true
	}
	switch kind {
	case "blob":
		label := fmt.Sprintf("(blob %s)", peeledOID[:min(12, len(peeledOID))])
		if source, ok := set.blobs[peeledOID]; ok {
			files[source] = true
			label = source
		}
		if err := r.scanBlobs(ctx, set, []batchItem{{id: peeledOID, label: label}}, recordHit); err != nil {
			mv.problem = fmt.Sprintf("non-commit blob %s could not be scanned: %v", now, err)
			mv.manual = true
			return mv
		}
	case "tree":
		out, err := runGit(ctx, r.deps.Root, "ls-tree", "-r", "-z", peeledOID)
		if err != nil {
			mv.problem = fmt.Sprintf("non-commit tree %s could not be listed: %v", now, err)
			mv.manual = true
			return mv
		}
		maxEntries := r.scan.limits.resolved().guardTreeEntries
		var items []batchItem
		var paths []string
		entries := 0
		for _, rec := range strings.Split(out, "\x00") {
			if rec == "" {
				continue
			}
			entries++
			if entries > maxEntries {
				mv.problem = fmt.Sprintf("non-commit tree %s has more than %d entries, too many to scan; none were scanned", now, maxEntries)
				mv.manual = true
				return mv
			}
			meta, path, ok := strings.Cut(rec, "\t")
			fields := strings.Fields(meta)
			if !ok || len(fields) != 3 {
				mv.problem = fmt.Sprintf("non-commit tree %s returned an unreadable entry: %q", now, rec)
				mv.manual = true
				return mv
			}
			mode, objType, objID := fields[0], fields[1], fields[2]
			if objType != "blob" || (mode != "100644" && mode != "100755" && mode != "120000") {
				continue
			}
			paths = append(paths, path)
			if _, ok := set.blobs[objID]; ok {
				files[path] = true
			}
			items = append(items, batchItem{id: objID, label: path})
		}
		if len(paths) > 0 {
			hit, err := secretPaths(r.matcher(), paths)
			if err != nil {
				mv.problem = fmt.Sprintf("non-commit tree %s could not be checked against secret-path patterns: %v", now, err)
				mv.manual = true
				return mv
			}
			for _, p := range hit {
				files[p] = true
			}
		}
		if err := r.scanBlobs(ctx, set, items, recordHit); err != nil {
			mv.problem = fmt.Sprintf("non-commit tree %s could not be scanned: %v", now, err)
			mv.manual = true
			return mv
		}
	default:
		mv.problem = fmt.Sprintf("non-commit object %s has unsupported type %q", now, kind)
		mv.manual = true
		return mv
	}
	if len(files) > 0 {
		mv.leaking = []string{now}
		for f := range files {
			mv.files = append(mv.files, f)
		}
		sort.Strings(mv.files)
	}
	return mv
}

// newDanglingAdminHEAD says whether key is the HEAD of an admin directory that
// the command itself created (it was not read before) and whose working tree
// does not exist. Such a HEAD is a ref source git resolves
// (`worktrees/<id>/HEAD`) and, unlike a real worktree's, can be removed.
func newDanglingAdminHEAD(before *refSnapshot, key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "worktree:@")
	if !ok {
		return "", false
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 || rest[i+1:] != "HEAD" {
		return "", false
	}
	admin := rest[:i]
	if before.scanned[admin] {
		return "", false
	}
	if _, skipped := before.skipped[admin]; skipped {
		return "", false
	}
	if p := adminWorktreePath(admin); p != "" {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
	}
	return admin, true
}

// removeAdminHEAD removes the HEAD file of a dangling admin directory the command
// created, compare-and-swap on the id it holds.
func removeAdminHEAD(admin string, g *guardedRef, v *refViolation) {
	path := filepath.Join(admin, "HEAD")
	b, err := os.ReadFile(path) // #nosec G304 -- the HEAD of an admin directory git listed under the common dir.
	if err != nil || strings.Fields(string(b) + " ")[0] != g.Now {
		g.Problem = "the HEAD of the worktree administered here could not be removed: it changed since it was read, or cannot be read"
		v.manual = true
		return
	}
	if err := os.Remove(path); err != nil { // #nosec G122 -- compared with what was scanned just above.
		g.Problem = fmt.Sprintf("the HEAD of the worktree administered here could not be removed (%v)", err)
		v.manual = true
		return
	}
	g.Restored = true
}

// judgeMoves scans the commits that appeared on every ref that differs between
// two snapshots. With rollback it restores the leaking refs and updates after to
// match; without it the leak is only reported.
func (r *Registry) judgeMoves(ctx context.Context, before, after *refSnapshot, rollback bool) *refViolation {
	var moved []string
	for name, now := range after.refs {
		if before.refs[name] != now {
			moved = append(moved, name)
		}
	}
	lost := before.unreadableNow(after)
	if len(moved) == 0 && len(lost) == 0 {
		return nil
	}
	sort.Strings(moved)

	v := &refViolation{between: !rollback}
	set, err := r.collectSecretFiles(ctx)
	if err != nil {
		return &refViolation{manual: rollback, between: !rollback, notes: []string{
			fmt.Sprintf("the secret files could not be read to judge the new commits (%v); they were not scanned", err),
			"moved refs: " + describeMoved(before, after, moved),
		}}
	}
	base := before.oids()
	verdicts := map[string][]stagedLeak{}
	restoredFiles := map[string]bool{}
	judged := map[string]*moveVerdict{}
	for _, name := range moved {
		if path := filePathOfKey(name); path != "" && restoredFiles[path] {
			continue // another line of a file already put back
		}
		if strings.HasSuffix(after.refs[name], absentMark) {
			continue // names no object: nothing is reachable from it until one exists, and then it moves.
		}
		now := after.refs[name]
		g := guardedRef{Ref: name, Was: entryOID(before.refs[name]), Now: now}
		mv := judged[now]
		if mv == nil {
			mv = r.judgeOID(ctx, set, now, base, verdicts)
			judged[now] = mv
		}
		g.Problem, g.Commits, g.Files = mv.problem, mv.leaking, mv.files
		v.manual = v.manual || (rollback && mv.manual)
		if len(g.Commits) > 0 && g.Problem == "" && rollback {
			commits := mv.newCommits
			if _, _, refName := r.refLocation(name); g.Was == "" && refName == "HEAD" && len(commits) > 0 {
				// A worktree created by the command: its HEAD cannot be deleted,
				// so it goes back to the commit the new ones were built on.
				if parent, err := runGit(ctx, r.deps.Root, "rev-parse", "--verify", "--quiet", commits[len(commits)-1]+"^"); err == nil {
					g.RestoreTo = strings.TrimSpace(parent)
				}
			}
			admin, dangling := newDanglingAdminHEAD(before, name)
			switch {
			case filePathOfKey(name) != "":
				restoreRootFile(before, after, name, &g, v, restoredFiles) //nolint:contextcheck // writeRootFile calls treefile.Publish with Replace: true and no AliasLock, so its context path is never entered
			case dangling && g.Was == "":
				removeAdminHEAD(admin, &g, v)
				if g.Restored {
					g.RestoreTo = ""
				}
			default:
				r.restoreRef(ctx, &g, v)
			}
			if g.Restored && filePathOfKey(name) == "" {
				if g.Was == "" && g.RestoreTo == "" {
					delete(after.refs, name)
				} else if g.Was == "" {
					after.refs[name] = g.RestoreTo
				} else {
					after.refs[name] = g.Was
				}
			}
		}
		if len(g.Commits) > 0 || g.Problem != "" {
			v.refs = append(v.refs, g)
		}
	}
	for _, path := range lost {
		v.refs = append(v.refs, guardedRef{Ref: "worktree:@" + path, Problem: fmt.Sprintf(
			"the linked worktree's refs could be read before and cannot now (%s): its own refs were not scanned and may have moved",
			after.skipped[path])})
		v.manual = v.manual || rollback
	}
	if len(v.refs) == 0 {
		return nil
	}
	return v
}

// unreadableNow lists the linked worktrees whose own refs were read in s and
// that after still lists but cannot read, sorted.
func (s *refSnapshot) unreadableNow(after *refSnapshot) []string {
	var lost []string
	for path := range s.scanned {
		if _, skipped := after.skipped[path]; skipped {
			lost = append(lost, path)
		}
	}
	sort.Strings(lost)
	return lost
}

// maxGuardTagDepth bounds how many nested annotated tag objects refguard will
// peel before failing closed.
const maxGuardTagDepth = 64

// newCommits lists the commits reachable from oid and from none of the
// recorded oids, at most maxGuardCommits+1 of them. A ref that now points at
// something that is not a commit (a blob, a tree, or an annotated tag peeling
// to one) adds no commits; judgeOID inspects those targets and any newly
// created tag objects via classifyNewCommits and judgeNonCommit.
func (r *Registry) newCommits(ctx context.Context, oid string, recorded []string) ([]string, error) {
	commits, _, _, _, err := r.classifyNewCommits(ctx, oid, recorded)
	return commits, err
}

// collectTagChain peels any annotated tag chain starting at oid, recording
// every newly created tag OID (not present in recordedSet) before peeling to
// the underlying non-tag object.
func (r *Registry) collectTagChain(ctx context.Context, oid string, recordedSet map[string]bool) (tags []string, peeledKind, peeledOID string, err error) {
	kind, err := runGit(ctx, r.deps.Root, "cat-file", "-t", oid)
	if err != nil {
		return nil, "", "", err
	}
	kind = strings.TrimSpace(kind)
	cur := oid
	visited := map[string]bool{}
	for kind == "tag" {
		if visited[cur] {
			return nil, "", "", fmt.Errorf("tag cycle detected at %s", cur)
		}
		if len(visited) >= maxGuardTagDepth {
			return nil, "", "", fmt.Errorf("tag chain starting at %s exceeds depth limit of %d", oid, maxGuardTagDepth)
		}
		visited[cur] = true
		if !recordedSet[cur] {
			tags = append(tags, cur)
		}
		hdr, _, err := runGitCapped(ctx, r.deps.Root, 1024, "cat-file", "tag", cur)
		if err != nil {
			return nil, "", "", fmt.Errorf("reading tag %s: %w", cur, err)
		}
		var targetOID, targetType string
		for _, line := range strings.Split(hdr, "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" {
				break
			}
			if rest, ok := strings.CutPrefix(line, "object "); ok && targetOID == "" {
				targetOID = strings.TrimSpace(rest)
			} else if rest, ok := strings.CutPrefix(line, "type "); ok && targetType == "" {
				targetType = strings.TrimSpace(rest)
			}
		}
		if err := checkBareObjectName(targetOID); err != nil {
			return nil, "", "", fmt.Errorf("tag %s has unreadable target object %q: %w", cur, targetOID, err)
		}
		if targetType == "" {
			return nil, "", "", fmt.Errorf("tag %s has no target type header", cur)
		}
		cur = targetOID
		kind = targetType
	}
	return tags, kind, cur, nil
}

// classifyNewCommits collects any newly created annotated tag objects starting
// at oid, then either lists newly reachable commits for a commit-ish oid or
// returns the peeled object type ("blob", "tree", etc.) and peeled oid for a
// non-commit ref target.
func (r *Registry) classifyNewCommits(ctx context.Context, oid string, recorded []string) (commits []string, tags []string, nonCommitKind string, peeledOID string, err error) {
	// The names go to rev-list line by line on standard input, where an empty
	// line ends the list (dropping every exclusion after it) and a newline or a
	// leading dash would add a line or an option. Only a bare hex object name
	// (full or abbreviated, either case) is safe to pass, so anything else is
	// refused rather than judged against a shorter list.
	if err := checkBareObjectName(oid); err != nil {
		return nil, nil, "", "", err
	}
	recordedSet := make(map[string]bool, len(recorded))
	for _, id := range recorded {
		if err := checkBareObjectName(id); err != nil {
			return nil, nil, "", "", err
		}
		recordedSet[id] = true
	}
	tags, peeledKind, peeledOID, err := r.collectTagChain(ctx, oid, recordedSet)
	if err != nil {
		return nil, nil, "", "", err
	}
	if peeledKind != "commit" {
		return nil, tags, peeledKind, peeledOID, nil
	}
	// The recorded ids grow with the number of refs, so they go on standard
	// input: as arguments, tens of thousands of them exceed the operating
	// system's limit and the call fails with "argument list too long".
	out, err := runGitStdin(ctx, r.deps.Root, revListInput(peeledOID, recorded), "rev-list", fmt.Sprintf("--max-count=%d", maxGuardCommits+1), "--stdin")
	if err != nil {
		return nil, nil, "", "", err
	}
	return strings.Fields(out), tags, "", "", nil
}

// revListInput is what newCommits writes to `git rev-list --stdin`: the tip as
// a plain line and each excluded id as a "^<id>" line. There is no option line:
// git before 2.42 reads only revisions from standard input (a "--not" line is
// an error there), and every line is parsed as a revision argument, where the
// "^" prefix means exclusion. The names were checked as bare hex by the caller,
// so the prefix cannot be turned into an option.
func revListInput(oid string, recorded []string) string {
	var in strings.Builder
	in.WriteString(oid + "^{commit}\n")
	for _, id := range recorded {
		in.WriteString("^" + id + "\n")
	}
	return in.String()
}

// maxObjectNameLen is the longest object name git writes (SHA-256, in hex).
const maxObjectNameLen = 64

// checkBareObjectName refuses a name that is not hex digits, at most
// maxObjectNameLen of them.
func checkBareObjectName(name string) error {
	if name == "" || len(name) > maxObjectNameLen || !isHexString(name) {
		return fmt.Errorf("refusing to pass %q to git rev-list: not a bare object name", name)
	}
	return nil
}

// commitLeaks judges one commit by what it adds over each parent, with the
// commit tool's scanner and its secret-path names. A merge is judged against
// every parent and reported only for what leaks against all of them, so a
// secret that one side of a merge already held is not blamed on the merge.
func (r *Registry) commitLeaks(ctx context.Context, set secretFileSet, commit string) ([]stagedLeak, error) {
	line, err := runGit(ctx, r.deps.Root, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return nil, err
	}
	parents := strings.Fields(line)
	if len(parents) > 0 {
		parents = parents[1:]
	}
	if len(parents) == 0 {
		empty, err := r.emptyTree(ctx)
		if err != nil {
			return nil, err
		}
		parents = []string{empty}
	}
	var common map[string]stagedLeak
	for _, parent := range parents {
		leaks, _, err := r.treeContentLeaksWith(ctx, set, parent, commit)
		if err != nil {
			return nil, err
		}
		names, err := runGit(ctx, r.deps.Root, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=AMCRT", parent, commit)
		if err != nil {
			return nil, err
		}
		hit, err := secretPaths(r.matcher(), strings.FieldsFunc(names, func(c rune) bool { return c == 0 }))
		if err != nil {
			return nil, err
		}
		byPath := map[string]stagedLeak{}
		for _, l := range leaks {
			byPath[l.Path] = l
		}
		for _, p := range hit {
			l := byPath[p]
			l.Path = p
			l.Reason = append(l.Reason, "matches the secret-path patterns")
			byPath[p] = l
		}
		if common == nil {
			common = byPath
			continue
		}
		for p := range common {
			if _, ok := byPath[p]; !ok {
				delete(common, p)
			}
		}
	}
	commitLabel := fmt.Sprintf("(commit %s)", commit[:min(12, len(commit))])
	commitReasons := map[string]bool{}
	if err := r.scanBlobs(ctx, set, []batchItem{{id: commit, label: commitLabel, objType: "commit"}}, func(_, reason string) {
		commitReasons[reason] = true
	}); err != nil {
		return nil, err
	}
	out := make([]stagedLeak, 0, len(common)+1)
	for _, l := range common {
		out = append(out, l)
	}
	if len(commitReasons) > 0 {
		reasons := make([]string, 0, len(commitReasons))
		for reason := range commitReasons {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		out = append(out, stagedLeak{Path: commitLabel, Reason: reasons})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// runGitStdin runs one git command with its standard input, bounded like the
// others.
func runGitStdin(ctx context.Context, root, in string, args ...string) (string, error) {
	spec := gitSpec(root, "", args)
	spec.stdin = strings.NewReader(in)
	spec.stdoutLimit = maxGitCaptureBytes
	res := runProc(ctx, spec)
	switch {
	case res.timedOut:
		return "", fmt.Errorf("git %s: timed out", strings.Join(args, " "))
	case res.stdoutNote != "":
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), res.stdoutNote)
	case res.err != nil:
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), res.err)
	}
	return string(res.stdout), nil
}

// restoreRef puts a leaking ref back, compare-and-swap on the current value.
func (r *Registry) restoreRef(ctx context.Context, g *guardedRef, v *refViolation) {
	dir, global, name := r.refLocation(g.Ref)
	args := append(global, "update-ref")
	if name == "HEAD" {
		args = append(args, "--no-deref")
	}
	target := g.Was
	if target == "" {
		target = g.RestoreTo
	}
	switch {
	case target != "":
		args = append(args, name, target, g.Now)
	case name == "HEAD":
		g.Problem = "a worktree's HEAD that did not exist before the command cannot be put back: its first new commit has no parent"
		v.manual = true
		return
	default:
		args = append(args, "-d", name, g.Now)
	}
	if _, err := runGit(ctx, dir, args...); err != nil {
		g.Problem = fmt.Sprintf("it could not be restored (%v); it may have moved since it was read", err)
		v.manual = true
		return
	}
	g.Restored = true
}

func (r *Registry) pushNotes(refs []guardedRef, command string) []string {
	var notes []string
	remotes := map[string]bool{}
	for _, g := range refs {
		if rest, ok := strings.CutPrefix(g.Ref, "refs/remotes/"); ok && len(g.Commits) > 0 {
			remote, _, _ := strings.Cut(rest, "/")
			remotes[remote] = true
		}
	}
	for remote := range remotes {
		notes = append(notes, fmt.Sprintf("a remote-tracking ref of %q moved onto the leaking commit: it was probably pushed or fetched there, and rolling back the local ref does not recall it", remote))
	}
	if pushWord().MatchString(command) {
		notes = append(notes, "the command mentions push: if it pushed, the objects have left this repository and only the remote's owner can remove them")
	}
	sort.Strings(notes)
	return notes
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func describeRefs(refs map[string]string) string {
	names := make([]string, 0, len(refs))
	for n := range refs {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 20 {
		return fmt.Sprintf("%d refs (first 20 shown) ", len(names)) + describeRefs(subset(refs, names[:20]))
	}
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, n+"="+refs[n])
	}
	return strings.Join(parts, " ")
}

func subset(refs map[string]string, names []string) map[string]string {
	out := make(map[string]string, len(names))
	for _, n := range names {
		out[n] = refs[n]
	}
	return out
}

func describeMoved(before, after *refSnapshot, moved []string) string {
	parts := make([]string, 0, len(moved))
	for _, n := range moved {
		parts = append(parts, fmt.Sprintf("%s: was %q now %q", n, before.refs[n], after.refs[n]))
	}
	return strings.Join(parts, "; ")
}

// leaked reports whether the guard found a credential: some ref's new commits
// carry one. A violation with none is the guard failing to look, not finding.
func (v *refViolation) leaked() bool {
	for _, g := range v.refs {
		if len(g.Commits) > 0 {
			return true
		}
	}
	return false
}

func (v *refViolation) describe() (rule, operation, reason string) {
	rule, operation, reason = string(policy.RuleSecretPath), "shell_commit", v.leakReason()
	if v.between {
		operation = "ref_changed_between_calls"
	}
	if !v.leaked() {
		rule, reason = ruleRefUnscanned, v.unscannedReason()
		operation = "shell_ref_unscanned"
		if v.between {
			operation = "ref_unscanned_between_calls"
		}
	}
	return rule, operation, reason
}

// withViolation makes the command's result the violation it caused. A finding
// is path.secret. A set the guard could not scan is ruleRefUnscanned: the same
// block (hard, is_error, no grant) with its own label and words, because "could
// not scan" is not "carries a credential".
func (v *refViolation) withViolation(res tools.Result) tools.Result {
	rule, operation, reason := v.describe()
	payload := map[string]any{
		"operation":            operation,
		"rule":                 rule,
		"severity":             string(policy.Hard),
		"reason":               reason,
		"refs":                 v.refs,
		"manual_intervention":  v.manual,
		"notes":                v.notes,
		"command_output_below": true,
	}
	data, _ := json.Marshal(payload)
	res.Text = string(data) + "\n" + res.Text
	res.IsError = true
	res.Blocked = true
	res.Rule = rule
	res.Severity = string(policy.Hard)
	res.PolicyReason = reason
	res.Demoted = ""
	res.GrantID = ""
	res.GrantedBy = ""
	res.Widened = ""
	return res
}

// withBetweenNotice prepends a between-calls report onto a result that already
// carries this command's own violation, preserving the command's own block and
// primary policy reason while still surfacing the external ref movement.
func (v *refViolation) withBetweenNotice(res tools.Result) tools.Result {
	rule, operation, reason := v.describe()
	payload := map[string]any{
		"operation":            operation,
		"rule":                 rule,
		"severity":             string(policy.Hard),
		"reason":               reason,
		"refs":                 v.refs,
		"manual_intervention":  v.manual,
		"notes":                v.notes,
		"command_output_below": true,
	}
	data, _ := json.Marshal(payload)
	res.Text = string(data) + "\n" + res.Text
	return res
}

// withBetweenAdvisory reports an external between-calls ref change as a
// non-blocking advisory under yolo posture when this command itself did not
// move any leaking ref. The command's own exit status is preserved so an
// unrelated sibling branch moving in another worktree does not falsely hard-block
// an autonomous model loop, while still leaving a durable PolicyQualified record
// with the real between-calls reason (replacing any stale command.no_lease text).
func (v *refViolation) withBetweenAdvisory(res tools.Result) tools.Result {
	rule, operation, reason := v.describe()
	payload := map[string]any{
		"operation":            operation,
		"advisory":             true,
		"action":               "continue",
		"rule":                 rule,
		"severity":             "advisory",
		"reason":               reason,
		"refs":                 v.refs,
		"manual_intervention":  v.manual,
		"notes":                v.notes,
		"command_output_below": true,
	}
	data, _ := json.Marshal(payload)
	res.Text = string(data) + "\n" + res.Text
	res.Rule = rule
	res.Severity = "advisory"
	res.PolicyReason = reason
	res.Demoted = mergeQualificationField(res.Demoted, operation+" (harness.posture=yolo)")
	res.Degraded = append(res.Degraded, operation)
	return res
}

func (v *refViolation) leakReason() string {
	if v.between {
		return "a ref changed between agent calls, and the commits it gained carry a credential (see refs). " +
			"This was not done by the command that just ran, and nothing was rolled back: the writer may be the operator, whose refs the harness never rewrites, or another worktree or process that outlived an earlier call. " +
			"Your command ran normally and its output is below. If you did not create those commits, continue your task without retrying this command or waiting for the operator; if an earlier background process of yours created them, inspect the refs named before pushing."
	}
	reason := "the command left commits that carry a credential reachable from a ref. A shell command is not a boundary the harness can read, so the refs are checked after it ran. "
	if v.manual {
		reason += "MANUAL INTERVENTION NEEDED: the state below could not be settled automatically. "
	} else {
		reason += "The refs named were restored to where they stood before the command; the files stay staged or in the working tree. "
	}
	return reason + "Use the devcouncil git commit tool, which refuses before committing."
}

func (v *refViolation) unscannedReason() string {
	names := make([]string, 0, len(v.refs))
	for _, g := range v.refs {
		names = append(names, g.Ref)
	}
	where := "the refs it could not read"
	if len(names) > 0 {
		where = "ref(s) " + strings.Join(names, ", ")
	}
	reason := "the ref guard could not scan what " + where + " made reachable, so it cannot say whether it holds a credential; none was found and nothing was rolled back. " +
		"Each ref's \"problem\" says why (a cap of " + fmt.Sprint(maxGuardCommits) + " commits, a timeout, or an unreadable repository). "
	if v.between {
		reason = "between agent calls, " + reason +
			"This was not done by the command that just ran: the writer may be the operator, whose refs the harness never rewrites, or another worktree. "
	}
	if v.manual {
		reason += "MANUAL INTERVENTION NEEDED: inspect the refs named before relying on them. "
	}
	if v.between {
		return reason + "Your command ran normally and its output is below. Continue your task unless you depend on the refs named; the operator will need to review those refs before relying on them."
	}
	return reason + "This blocks only the call that caused it: nothing here can scan a set this large, so the operator has to review the refs named (or the objects they reach) before relying on them, and remove them if they should not be there."
}

// guardTimeout bounds the snapshot taken before the command.
const guardTimeout = time.Minute

// refGuard is what the guard remembers between exec_command calls: the refs as
// the last call left them, so a ref that moved in between is compared with them
// and not simply absorbed into the next call's starting snapshot. Without it a
// process that outlived a call (a descendant that called setsid leaves the
// process group the call kills) could move a ref after the check and have the
// next call record the result as its baseline.
//
// Calls may overlap (sub-agents), and a call cannot tell its own ref changes
// from another's, so overlapping calls drop the baseline and the next call
// alone says so, as a note, rather than comparing against a baseline that two
// writers share.
type refGuard struct {
	mu       sync.Mutex
	active   map[*guardRun]bool
	baseline *refSnapshot
	note     string
	// stuck is each leak a call's rollback detected and could not put back, by
	// snapshot key, with the object id it holds. Until the key no longer holds it
	// no call runs: the next snapshot would otherwise take the leak as part of
	// its own starting refs, and a push of it would deliver (see guardBegin).
	stuck map[string]string
}

// guardRun is one exec_command call's guard state.
type guardRun struct {
	before     *refSnapshot
	between    *refViolation
	notes      []string
	overlapped bool
}

// begin takes the starting snapshot and, when the call is alone and a baseline
// is held, scans what moved since that baseline (report only, no rollback).
func (r *Registry) guardBegin(ctx context.Context) (*guardRun, error) {
	snapCtx, cancel := context.WithTimeout(ctx, guardTimeout)
	defer cancel()
	g := &r.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	snap, err := r.snapshotRefs(snapCtx)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return &guardRun{}, nil
	}
	var still []string
	for key, oid := range g.stuck {
		if snap.refs[key] == oid {
			still = append(still, key)
		} else {
			delete(g.stuck, key)
		}
	}
	if len(still) > 0 {
		sort.Strings(still)
		return nil, fmt.Errorf("a leaking commit that an earlier command left, and that could not be put back, is still reachable from %s: "+
			"no command runs until it is removed (MANUAL INTERVENTION NEEDED)", strings.Join(still, ", "))
	}
	run := &guardRun{before: snap}
	for _, path := range sortedKeys(snap.skipped) {
		run.notes = append(run.notes, fmt.Sprintf("the linked worktree administered in %s was not scanned for its own refs: %s", path, snap.skipped[path]))
	}
	if g.active == nil {
		g.active = map[*guardRun]bool{}
	}
	if len(g.active) > 0 {
		run.overlapped = true
		for other := range g.active {
			other.overlapped = true
		}
	} else {
		if g.note != "" {
			run.notes = append(run.notes, g.note)
			g.note = ""
		}
		if g.baseline != nil {
			run.between = r.judgeMoves(snapCtx, g.baseline, snap, false)
		}
	}
	g.active[run] = true
	return run, nil
}

// guardFinish is the after half: it judges and rolls back this call's own ref
// changes, then keeps the resulting refs as the baseline when the call was alone.
func (r *Registry) guardFinish(ctx context.Context, run *guardRun, command string) (*refViolation, *refViolation) {
	if run.before == nil {
		return nil, nil
	}
	v, final := r.verifyRefs(ctx, run.before, command)
	g := &r.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	if v != nil {
		for _, ref := range v.refs {
			if len(ref.Commits) > 0 && !ref.Restored {
				if g.stuck == nil {
					g.stuck = map[string]string{}
				}
				g.stuck[ref.Ref] = ref.Now
			}
		}
	}
	delete(g.active, run)
	switch {
	case run.overlapped:
		g.baseline = nil
		g.note = "exec_command calls overlapped, so refs that changed between calls were not compared with a baseline"
	case len(g.active) > 0:
	case final == nil:
		g.baseline = nil
		g.note = "the refs could not be read after the previous call, so refs that changed between calls were not compared"
	default:
		g.baseline = final
	}
	return v, run.between
}
