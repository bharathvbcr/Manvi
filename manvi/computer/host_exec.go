package computer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"

	"github.com/bharathvbcr/Manvi/manvi/internal/proctree"
)

// exec_script and run_command each start a program an artifact named. With which
// environment, and how it is bounded and stopped, are the same questions for both,
// so they are answered once, here. What may be started is not: exec_script runs
// only a file that the host listed by its absolute path (OffDesktopPolicy.program),
// and run_command may also name one that the host listed by name.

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

// pathListed reports whether an allowlist names path itself, by its full path.
func pathListed(path string, allowed []string) bool {
	return slices.ContainsFunc(allowed, func(entry string) bool { return strings.TrimSpace(entry) == path })
}

// sameProgram reports whether two spellings of a program, a bare name or a full
// path, lead to one file, links followed. known is false if either leads nowhere
// that can be looked at.
func sameProgram(a, b string) (same, known bool) {
	var files [2]os.FileInfo
	for i, name := range []string{a, b} {
		path, err := lookBinary(name)
		if err != nil {
			return false, false
		}
		if files[i], err = os.Stat(path); err != nil {
			return false, false
		}
	}
	return os.SameFile(files[0], files[1]), true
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

// insideDir reports whether path is under dir, or gets to its file through a link
// under dir, which whoever writes to dir can point elsewhere. A path that cannot
// be followed counts as inside, except that a folder which does not exist holds
// nothing.
func insideDir(path, dir string) bool {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return true
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	// The text of two paths can differ where the folder is one: another letter
	// case, or a second mount of it.
	dirInfo, err := os.Stat(realDir)
	if err != nil {
		return true
	}
	for _, p := range append(linkStages(path), realPath) {
		for _, d := range []string{dir, realDir} {
			rel, err := filepath.Rel(d, p)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		for at := p; ; at = filepath.Dir(at) {
			info, err := os.Stat(at)
			if err != nil || os.SameFile(info, dirInfo) {
				return true
			}
			if at == filepath.Dir(at) {
				break
			}
		}
	}
	return false
}

// linkStages is path and each path it becomes as its links, the first one first,
// are replaced by what they point to.
func linkStages(path string) []string {
	stages := []string{path}
	for range 255 { // As many links as filepath.EvalSymlinks follows.
		next, linked := followFirstLink(path)
		if !linked {
			break
		}
		path = next
		stages = append(stages, path)
	}
	return stages
}

func followFirstLink(path string) (string, bool) {
	sep := string(filepath.Separator)
	root := filepath.VolumeName(path) + sep
	at := root
	rest := strings.Split(strings.TrimPrefix(path, root), sep)
	for i, element := range rest {
		parent := at
		at = filepath.Join(at, element)
		// A Windows junction is irregular and not a symlink.
		info, err := os.Lstat(at)
		if err != nil || info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
			continue
		}
		target, err := os.Readlink(at)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(parent, target)
		}
		return filepath.Join(append([]string{target}, rest[i+1:]...)...), true
	}
	return path, false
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

// run starts the program at the head of its own process tree (a process group, or
// a job object on Windows) and waits for it. The tree is killed when ctx ends and
// again after a normal exit, so nothing it left running there outlives the step.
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
	tree, err := proctree.Start(cmd)
	if err != nil {
		return hostChildResult{}, err
	}
	defer tree.Close()
	err = cmd.Wait()
	tree.Kill()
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
