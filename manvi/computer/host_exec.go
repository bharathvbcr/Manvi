package computer

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// exec_script and run_command each start a program an artifact named. What may
// be started, with which environment, and how it is bounded and stopped are the
// same questions for both, so they are answered once, here.

// binaryListed reports whether an allowlist admits binary, as the artifact wrote
// it. A bare name is admitted by the same bare name, and a full path by the same
// full path. A name and a path admit each other only when PATH leads from the
// one to the other: "git" on the list does not admit /tmp/evil/git, which only
// shares its last element. A relative path is never admitted, because what it
// names depends on the folder it is read from.
func binaryListed(binary string, allowed []string) bool {
	bare := bareName(binary)
	if !bare && (!filepath.IsAbs(binary) || filepath.Clean(binary) != binary) {
		return false
	}
	for _, entry := range allowed {
		entry = strings.TrimSpace(entry)
		if entry == "" || strings.ContainsRune(entry, '*') {
			continue
		}
		if entry == binary {
			return true
		}
		if bareName(entry) == bare {
			continue
		}
		name, path := binary, entry
		if !bare {
			name, path = entry, binary
		}
		if found, err := lookBinary(name); err == nil && found == filepath.Clean(path) {
			return true
		}
	}
	return false
}

func bareName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`) && filepath.VolumeName(name) == ""
}

// lookBinary is the full path binary names. It refuses one found through a
// relative PATH entry.
func lookBinary(binary string) (string, error) {
	path, err := exec.LookPath(binary)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%q is not on PATH under a full path", binary)
	}
	return filepath.Clean(path), nil
}

// insideDir reports whether path is under dir, links in either followed. A path
// that cannot be followed counts as inside.
func insideDir(path, dir string) bool {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return true
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return true
	}
	for _, p := range []string{path, realPath} {
		for _, d := range []string{dir, realDir} {
			rel, err := filepath.Rel(d, p)
			if err != nil {
				continue
			}
			if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// hostChild is one bounded run of a program.
type hostChild struct {
	path string
	// name is argv[0], the name the artifact used.
	name        string
	args        []string
	dir         string
	env         []string
	stdoutLimit int
	stderrLimit int
}

type hostChildResult struct {
	stdout, stderr       []byte
	stdoutCut, stderrCut bool
	exitCode             int
	// started says the program ran, whatever it then answered.
	started bool
}

// run starts the program in its own process group and waits for it. The group is
// killed when ctx ends and again after a normal exit, so nothing it left running
// there outlives the step.
func (c hostChild) run(ctx context.Context) (hostChildResult, error) {
	if c.env == nil {
		return hostChildResult{}, errors.New("refusing to run without a built environment: a nil one inherits this process's credentials")
	}
	// #nosec G204 -- path was admitted by binaryListed; the arguments belong to
	// the reviewed artifact and never pass through a shell.
	cmd := exec.CommandContext(ctx, c.path, c.args...)
	cmd.Args[0] = c.name
	cmd.Dir = c.dir
	cmd.Env = c.env
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	stdout := &proc.CappedBuffer{Limit: c.stdoutLimit}
	stderr := &proc.CappedBuffer{Limit: c.stderrLimit}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Start()
	if err != nil {
		return hostChildResult{}, err
	}
	err = cmd.Wait()
	proc.KillGroup(cmd.Process.Pid)
	if ctx.Err() != nil {
		err = fmt.Errorf("stopped before it finished: %w", ctx.Err())
	}
	out := hostChildResult{
		stdout: stdout.Bytes(), stdoutCut: stdout.Overflowed(),
		stderr: stderr.Bytes(), stderrCut: stderr.Overflowed(),
		started: true, exitCode: -1,
	}
	if cmd.ProcessState != nil {
		out.exitCode = cmd.ProcessState.ExitCode()
	}
	return out, err
}

// scrubCut is Scrub for text that was cut off at a limit. A secret that straddles
// the cut is not a whole occurrence any more, so what is left of it at the end is
// dropped too. Whole occurrences go first: one at the very end can finish with the
// characters it starts with, and taking those off would hide it from Scrub.
func (p PrivacyPolicy) scrubCut(text string) string {
	text = p.Scrub(text)
	for _, secret := range p.Watched {
		for n := min(len(secret)-1, len(text)); n > 0; n-- {
			if strings.HasSuffix(text, secret[:n]) {
				text = text[:len(text)-n]
				break
			}
		}
	}
	return strings.ToValidUTF8(text, "\uFFFD")
}

// snippet is at most limit bytes of text that has already been scrubbed, cut
// between characters.
func snippet(scrubbed string, limit int) string {
	if len(scrubbed) <= limit {
		return scrubbed
	}
	for limit > 0 && !utf8.RuneStart(scrubbed[limit]) {
		limit--
	}
	return scrubbed[:limit]
}

// shellWord spells s as one shell word, so a policy that parses a command line
// reads the arguments that are actually passed.
func shellWord(s string) string {
	safe := s != ""
	for i := 0; i < len(s) && safe; i++ {
		c := s[i]
		safe = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.IndexByte("_-./@+=:,%", c) >= 0
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellLine(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = shellWord(a)
	}
	return strings.Join(words, " ")
}
