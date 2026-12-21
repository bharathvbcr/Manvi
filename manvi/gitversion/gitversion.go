package gitversion

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	minRelativeWorktreeMajor = 2
	minRelativeWorktreeMinor = 48
	probeTimeout             = 5 * time.Second
)

var (
	relativePathsOnce sync.Once
	relativePathsOK   bool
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

// SupportsRelativeWorktreePaths probes `git --version` once per process and
// returns true if Git 2.48 or newer is installed. Fails closed (returns false)
// when Git cannot be probed or its version cannot be parsed.
func SupportsRelativeWorktreePaths(ctx context.Context) bool {
	relativePathsOnce.Do(func() {
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		// The probe inherits the caller's working directory, which can be an
		// agent-writable checkout, so it carries the same core.hooksPath and
		// core.fsmonitor settings as every other host-side git child.
		cmd := exec.CommandContext(probeCtx, "git", "--no-pager",
			"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "--version")
		cmd.Env = childenv.Git()
		out, err := cmd.Output()
		if err != nil {
			return
		}
		maj, min, _, ok := Parse(string(out))
		if ok && SupportsRelativeWorktreeVersion(maj, min) {
			relativePathsOK = true
		}
	})
	return relativePathsOK
}
