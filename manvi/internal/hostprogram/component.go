package hostprogram

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// Component is one of the programs Manvi decides with (dcstore, devmap,
// dcverify, dcgrep) as it was found when Manvi started.
type Component struct {
	Path string
	// Chosen says the person named it, so it is used for any repository.
	Chosen bool
	// Rejected says a program of this name was found when Manvi started and was
	// not taken, so nothing else is to be looked for in its place. It is false
	// where there was none at all.
	Rejected bool
	// Refused, when set, says why the person's setting runs nothing.
	Refused string
}

// Setting is the component a person's setting names. A value is a path only
// with a separator in it: a bare one would be read as a file in the folder
// Manvi was started in, which a project can supply.
func Setting(env, name, value string) Component {
	switch {
	case Off(value):
		return Component{Path: NoProgram("off-by-"+env, name), Chosen: true, Refused: name + ": turned off by " + env}
	case !strings.ContainsRune(value, '/') && !strings.ContainsRune(value, filepath.Separator):
		return Component{Path: NoProgram("not-a-path-"+env, name), Chosen: true,
			Refused: name + ": " + env + " is not a path, which needs a separator; it was not run"}
	}
	if abs, err := filepath.Abs(value); err == nil {
		value = abs
	}
	return Component{Path: value, Chosen: true}
}

// Off reports whether a setting turns its program off.
func Off(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "off", "none", "disabled":
		return true
	}
	return false
}

// lookupTimeout bounds one judgment: a folder may be on a disk that does not
// answer.
const lookupTimeout = 10 * time.Second

// SlowLookup is a judgment that ran out of its own time while its caller was
// still there. It says nothing about the program or the repository, so it is
// said to the person and nothing is kept for it.
type SlowLookup struct{ Program string }

func (e *SlowLookup) Error() string {
	return "looking for " + e.Program + " took too long; try again"
}

// Unwrap says it is a deadline, like the caller's own.
func (e *SlowLookup) Unwrap() error { return context.DeadlineExceeded }

type limitKey struct{}

// WithLookupLimit bounds each judgment under ctx by limit in place of the usual
// time.
func WithLookupLimit(ctx context.Context, limit time.Duration) context.Context {
	return context.WithValue(ctx, limitKey{}, limit)
}

type watchKey struct{}

type watch struct {
	mu   sync.Mutex
	slow error
}

// WatchLookups returns a context under which a judgment that ran out of its own
// time is kept, and what gives the first one kept. A program's client has
// nowhere to put that error, so whoever builds something that holds on to
// programs asks before handing it over.
func WatchLookups(ctx context.Context) (context.Context, func() error) {
	w := &watch{}
	return context.WithValue(ctx, watchKey{}, w), func() error {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.slow
	}
}

// For is the program to run for the repository at root. When it is not to be
// run there, the error says so and the path names no program, so a caller that
// has nowhere to put an error still starts nothing.
//
// An error that answers errors.Is for the context's error is not an answer
// about the repository: nothing was judged, and a caller that keeps programs
// must not keep this one.
func (c Component) For(ctx context.Context, root string) (string, error) {
	if c.Refused != "" {
		return c.Path, &Error{c.Refused, nil}
	}
	if c.Chosen || c.Path == "" {
		return c.Path, nil
	}
	name := filepath.Base(c.Path)
	if root == "" {
		return NoProgram("no-root", name), &Error{name + ": no repository to run it for", nil}
	}
	limit, ok := ctx.Value(limitKey{}).(time.Duration)
	if !ok {
		limit = lookupTimeout
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// Asked before the search starts, so that a search which happens to finish
	// first does not answer for a time that is already over.
	if ctx.Err() != nil {
		return late(caller, name)
	}
	answer := make(chan string, 1)
	err, timedOut := proc.RunBounded(ctx, func() error {
		p, err := proc.LookPathOutside(c.Path, root)
		answer <- p
		return err
	})
	if timedOut {
		return late(caller, name)
	}
	found := <-answer
	switch {
	case err == nil:
		return found, nil
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist):
		return c.Path, nil // there is no program; running it says so
	case worktreesUnreadable(root):
		return NoProgram("worktrees-unreadable", name), Neutral(name, root, proc.ErrRepositoryLocal)
	default:
		return NoProgram("no-program", name), Neutral(name, root, proc.ErrRepositoryLocal)
	}
}

// late is For's answer when time ran out: the caller's, or the judgment's own.
func late(caller context.Context, name string) (string, error) {
	path := NoProgram("not-looked-up-in-time", name)
	if err := caller.Err(); err != nil {
		return path, &Error{name + ": not looked up in time", err}
	}
	slow := &SlowLookup{name}
	if w, ok := caller.Value(watchKey{}).(*watch); ok {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.slow == nil {
			w.slow = slow
		}
	}
	return path, slow
}

// Neutral is err as an agent may see it. A refusal of a program for where it is
// names local paths, so it is replaced by one sentence without them; any other
// error is returned as it is.
func Neutral(name, root string, err error) error {
	switch {
	case !errors.Is(err, proc.ErrRepositoryLocal):
		return err
	case worktreesUnreadable(root):
		return &Error{name + ": the repository's worktrees could not be read", proc.ErrRepositoryLocal}
	}
	return &Error{name + ": no program to run for this repository", proc.ErrRepositoryLocal}
}

// NoProgram is an absolute path that cannot exist, so running it fails without a
// search, and that says why and what was wanted.
func NoProgram(why, name string) string {
	return filepath.Join(string(filepath.Separator), "manvi-"+why+"-"+name, name)
}

// noProgramReasons are what NoProgram is asked to say.
var noProgramReasons = []string{"no-root", "not-looked-up-in-time", "worktrees-unreadable", "no-program", "off-by-", "not-a-path-"}

// IsNoProgram reports whether path is one NoProgram made: something was refused.
// A folder somebody has that begins the same way is not one.
func IsNoProgram(path string) bool {
	name := filepath.Base(path)
	dir := filepath.Dir(path)
	folder, mine := strings.CutPrefix(filepath.Base(dir), "manvi-")
	if !mine || !strings.HasSuffix(folder, "-"+name) || filepath.Dir(dir) != string(filepath.Separator) {
		return false
	}
	return slices.ContainsFunc(noProgramReasons, func(why string) bool { return strings.HasPrefix(folder, why) })
}

type hostKey struct{}

// WithHost records a program Manvi runs once for every repository it is asked
// about. CheckHost judges it for each of them.
func WithHost(ctx context.Context, programs ...Component) context.Context {
	return context.WithValue(ctx, hostKey{}, programs)
}

// CheckHost refuses a repository that one of the host's programs is not to be
// run for.
func CheckHost(ctx context.Context, root string) error {
	programs, _ := ctx.Value(hostKey{}).([]Component)
	for _, program := range programs {
		if _, err := program.For(ctx, root); err != nil {
			return err
		}
	}
	return nil
}

// worktreesUnreadable reports whether the record of root's worktrees cannot be
// read, which leaves every checkout on the machine unplaced. It only chooses
// what a refusal says; what runs is DevCouncil's decision.
func worktreesUnreadable(root string) bool {
	dir, err := resolve(root)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
	// at reads a file that names a folder, relative to the one it lies in.
	at := func(base, file, prefix string) (string, error) {
		data, err := os.ReadFile(file) // #nosec G304 -- git's own records in the repository asked about.
		if err != nil {
			return "", err
		}
		named := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), prefix))
		if named == "" {
			return "", errors.New("empty")
		}
		if !filepath.IsAbs(named) {
			named = filepath.Join(base, named)
		}
		return named, nil
	}
	gitDir := filepath.Join(dir, ".git")
	if info, err := os.Stat(gitDir); err != nil {
		return true
	} else if !info.IsDir() {
		if gitDir, err = at(dir, gitDir, "gitdir:"); err != nil {
			return true
		}
		if common, err := at(gitDir, filepath.Join(gitDir, "commondir"), ""); err == nil {
			gitDir = common
		} else if !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	records := filepath.Join(gitDir, "worktrees")
	entries, err := os.ReadDir(records)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, entry := range entries {
		record := filepath.Join(records, entry.Name())
		if _, err := at(record, filepath.Join(record, "gitdir"), ""); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}
