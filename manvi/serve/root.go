package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

// ErrBadRoot means a repository root the request named is not usable: not
// absolute, missing, a symlink, or not the top of a git work tree. It is never
// retryable, and the server never substitutes its own working directory for
// it: a sidecar's cwd is wherever its host launched it, so an answer about
// that directory is an answer about the wrong tree.
const ErrBadRoot = "E_BAD_ROOT"

func badRoot(format string, args ...any) *Error {
	return &Error{Code: ErrBadRoot, Message: fmt.Sprintf(format, args...)}
}

// CanonicalWorktree is canonicalRepoRoot for callers outside the package that
// are handed a worktree path and must not trust it (the serve critic): the path
// must exist, be free of symlinks and be the top of a git work tree.
func CanonicalWorktree(ctx context.Context, raw string) (string, error) {
	root, e := canonicalRepoRoot(ctx, "worktree", raw)
	if e != nil {
		return "", e
	}
	return root, nil
}

// oneFolder reports whether raw and the tidied clean lead to the same folder.
// The system takes a `..` after a link from where the link leads, and the text
// does not: a path that reads as two folders names neither.
func oneFolder(raw, clean string) bool {
	followed, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return false
	}
	tidied, err := filepath.EvalSymlinks(clean)
	return err == nil && followed == tidied
}

// canonicalRepoRoot validates an explicit repository root: absolute, existing,
// free of symlinks, and the top of a git work tree. A symlinked root is
// refused rather than followed so the path a host names is the path read.
// field names the request parameter in the refusal.
func canonicalRepoRoot(ctx context.Context, field, raw string) (string, *Error) {
	if raw == "" || strings.ContainsRune(raw, 0) || !filepath.IsAbs(raw) {
		return "", badRoot("%s must be an absolute path", field)
	}
	clean := filepath.Clean(raw)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", badRoot("%s does not exist or cannot be resolved: %v", field, err)
	}
	if resolved != clean {
		return "", badRoot("%s is or passes through a symlink; pass the resolved path %s", field, resolved)
	}
	if !oneFolder(raw, clean) {
		return "", badRoot("%s names one folder as written and another as followed; pass the resolved path", field)
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return "", badRoot("%s is not a directory", field)
	}
	top, err := scanGit(ctx, resolved, "rev-parse", "--show-toplevel")
	if err != nil {
		if ctx.Err() != nil {
			return "", dependencyError("git", ctx.Err())
		}
		var noGit *hostprogram.Error
		if errors.As(err, &noGit) {
			return "", dependencyError("git", noGit)
		}
		return "", badRoot("%s is not a git work tree", field)
	}
	topResolved, err := filepath.EvalSymlinks(strings.TrimSpace(string(top)))
	if err != nil || topResolved != resolved {
		return "", badRoot("%s is not the top of a git work tree", field)
	}
	// A program Manvi runs once for every repository is judged for each of them.
	if err := hostprogram.CheckHost(ctx, resolved); err != nil {
		return "", dependencyError("component", err)
	}
	return resolved, nil
}
