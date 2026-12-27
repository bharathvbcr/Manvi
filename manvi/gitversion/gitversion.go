package gitversion

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

const (
	minRelativeWorktreeMajor = 2
	minRelativeWorktreeMinor = 48
	probeTimeout             = 5 * time.Second
)

var (
	relativePaths versionCache // by program path, whether it is 2.48 or newer
)

// Parse extracts (major, minor, patch) from a `git --version` output line
// such as `git version 2.48.0`, `git version 2.48.0 (Apple Git-155)`, or
// `git version 2.50.1.windows.1`.
func Parse(line string) (major, minor, patch int, ok bool) {
	trimmed := strings.TrimSpace(line)
	rest, found := strings.CutPrefix(trimmed, "git version ")
	if !found {
		return 0, 0, 0, false
	}
	fields := strings.FieldsFunc(rest, func(r rune) bool {
		return r < '0' || r > '9'
	})
	if len(fields) == 0 {
		return 0, 0, 0, false
	}
	maj, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, 0, false
	}
	min := 0
	if len(fields) >= 2 {
		min, err = strconv.Atoi(fields[1])
		if err != nil {
			return 0, 0, 0, false
		}
	}
	pat := 0
	if len(fields) >= 3 {
		pat, err = strconv.Atoi(fields[2])
		if err != nil {
			return 0, 0, 0, false
		}
	}
	return maj, min, pat, true
}

// SupportsRelativeWorktreeVersion reports whether Git version (major, minor)
// supports `git worktree add --relative-paths` (introduced in Git 2.48).
func SupportsRelativeWorktreeVersion(major, minor int) bool {
	return major > minRelativeWorktreeMajor || (major == minRelativeWorktreeMajor && minor >= minRelativeWorktreeMinor)
}

// SupportsRelativeWorktreePaths reports whether the git for the repository at
// root is 2.48 or newer. The answer is kept per git program. Fails closed
// (returns false) when Git cannot be probed or its version cannot be parsed,
// and then nothing is kept.
func SupportsRelativeWorktreePaths(ctx context.Context, root string) bool {
	program, err := hostprogram.Find(ctx, "git", root)
	if err != nil {
		return false
	}
	if known, ok := relativePaths.load(program.Path); ok {
		return known
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// The probe carries the same core.hooksPath and core.fsmonitor settings as
	// every other host-side git child.
	cmd := program.Command(probeCtx, childenv.Git(), "--no-pager",
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "--version")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	maj, min, _, ok := Parse(string(out))
	if !ok {
		return false
	}
	supported := SupportsRelativeWorktreeVersion(maj, min)
	relativePaths.store(program.Path, supported)
	return supported
}

// versionCache is one yes or no per program, safe for concurrent use.
type versionCache struct {
	mu    sync.Mutex
	known map[string]bool
}

func (c *versionCache) load(program string) (supported, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	supported, known = c.known[program]
	return supported, known
}

func (c *versionCache) store(program string, supported bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known == nil {
		c.known = map[string]bool{}
	}
	c.known[program] = supported
}

// Clear forgets every answer.
func (c *versionCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.known)
}
