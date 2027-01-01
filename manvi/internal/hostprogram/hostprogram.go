// Package hostprogram finds and starts the git and gh that Manvi itself asks.
// It is the one place in this module that does. Both are taken from outside the
// repository the request is about.
package hostprogram

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// Program is a program Manvi asks on its own account, and the repository it was
// looked up for.
type Program struct {
	// Name is the name it is called by.
	Name string
	// Path is the program as found on PATH, judged through every link to its end.
	Path string
	// SearchPath is PATH without the folders left out, for the program's
	// environment: what it starts by name comes from there too.
	SearchPath string
	// Root is the repository's folder with every link followed: the one that was
	// judged, and the one the program is told about.
	Root string
}

// Find is name ("git" or "gh") from the first folder on PATH outside the
// repository at root, every other checkout of it included. root is the
// repository the request is about, not the folder this process was started in,
// and is required. With no program found it is an error: a caller never falls
// back to the bare name. Nothing is remembered: what is in a checkout, and which
// folders are checkouts, can change between two calls.
func Find(ctx context.Context, name, root string) (Program, error) {
	return FindOn(ctx, name, os.Getenv("PATH"), root)
}

// FindOn is Find on path in place of this process's PATH.
func FindOn(ctx context.Context, name, path, root string) (Program, error) {
	// The search takes an empty root to mean the working directory.
	if root == "" {
		return Program{}, errors.New(name + ": no repository to search outside of")
	}
	folder, err := resolve(root)
	if err != nil {
		return Program{}, refusal(ctx, name, root, err)
	}
	program, err := search(ctx, name, path, folder)
	if err != nil {
		return Program{}, refusal(ctx, name, root, err)
	}
	program.Root = folder
	return program, nil
}

// Chosen is the program the person named in setting, or else name. A full path
// of theirs is taken as it is; a bare name is looked up like any other. Either
// way the program's PATH is the one git gets, so there has to be a git.
func Chosen(ctx context.Context, setting, name, root string) (Program, error) {
	setting = strings.TrimSpace(setting)
	if Off(setting) {
		return Program{}, &Error{name + ": turned off", exec.ErrNotFound}
	}
	if setting == "" {
		return Find(ctx, name, root)
	}
	if !strings.ContainsRune(setting, '/') && !strings.ContainsRune(setting, filepath.Separator) {
		return Find(ctx, setting, root)
	}
	if !filepath.IsAbs(setting) {
		return Program{}, &Error{name + ": the program chosen for it is not named by a full path", nil}
	}
	path, err := exec.LookPath(setting)
	if err != nil {
		return Program{}, &Error{name + ": the program chosen for it cannot be run", exec.ErrNotFound}
	}
	git, err := Find(ctx, "git", root)
	if err != nil {
		return Program{}, err
	}
	return Program{Name: filepath.Base(path), Path: path, SearchPath: git.SearchPath, Root: git.Root}, nil
}

// resolve is the folder dir leads to, with every link followed before a `..`
// after it is taken. The same answer is what gets judged and what git is told,
// so nothing here tidies a path by its text.
func resolve(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd + string(filepath.Separator) + dir
	}
	return filepath.EvalSymlinks(dir)
}

// Error is why no program was had. Its text is a fixed sentence with no path in
// it, since it reaches the person and the agent; errors.Is still answers for
// exec.ErrNotFound, proc.ErrRepositoryLocal and the context's error.
type Error struct {
	sentence string
	cause    error
}

func (e *Error) Error() string { return e.sentence }

// Unwrap is the kind of failure.
func (e *Error) Unwrap() error { return e.cause }

func refusal(ctx context.Context, name, root string, err error) error {
	switch {
	case ctx.Err() != nil:
		return &Error{name + ": not looked up in time", ctx.Err()}
	case errors.Is(err, proc.ErrRepositoryLocal) && worktreesUnreadable(root):
		return &Error{name + ": the repository's worktrees could not be read", proc.ErrRepositoryLocal}
	// What was left out is not said: only that there is none to run.
	case errors.Is(err, proc.ErrRepositoryLocal):
		return &Error{name + ": not found on PATH", proc.ErrRepositoryLocal}
	case errors.Is(err, exec.ErrNotFound):
		return &Error{name + ": not found on PATH", exec.ErrNotFound}
	}
	return &Error{name + ": could not be looked up outside the repository", nil}
}

// search is the one call to DevCouncil's search.
func search(ctx context.Context, name, path, root string) (Program, error) {
	// A folder on PATH may be on a disk that does not answer.
	found := make(chan Program, 1)
	err, timedOut := proc.RunBounded(ctx, func() error {
		p, err := proc.SearchOutside(ctx, name, path, root)
		found <- Program{Name: name, Path: p.Path, SearchPath: p.SearchPath}
		return err
	})
	if timedOut {
		return Program{}, ctx.Err()
	}
	if err != nil {
		return Program{}, err
	}
	return <-found, nil
}

// Command is the program as it is started: under the name it is called by, with
// env as its environment and PATH in it replaced, at the top of the file system
// so that a version manager's shim follows no project's settings. env must not
// be nil.
func (p Program) Command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	// #nosec G204 -- the path is the one Find judged; the arguments are the caller's.
	cmd := exec.CommandContext(ctx, p.Path, args...)
	cmd.Args[0] = p.Name
	cmd.Dir = filepath.VolumeName(p.Path) + string(filepath.Separator)
	cmd.Env = append(append([]string(nil), env...), "PATH="+p.SearchPath, "PWD="+cmd.Dir)
	return cmd
}

// GitIn is git working in its repository: it is told so by the folder's full
// name, and started where Command starts it.
func (p Program) GitIn(ctx context.Context, env []string, args ...string) *exec.Cmd {
	return p.Command(ctx, env, append([]string{"-C", p.Root}, args...)...)
}

// InRoot is Command for a program that reads which repository it is asked about
// from where it is started.
func (p Program) InRoot(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := p.Command(ctx, env, args...)
	cmd.Dir = p.Root
	cmd.Env = append(cmd.Env, "PWD="+p.Root)
	return cmd
}

// Git finds git outside the repository at dir and has it work there.
func Git(ctx context.Context, dir string, env []string, args ...string) (*exec.Cmd, error) {
	p, err := Find(ctx, "git", dir)
	if err != nil {
		return nil, err
	}
	return p.GitIn(ctx, env, args...), nil
}
