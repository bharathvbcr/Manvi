package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// Bounds on one child.
const (
	defaultTimeout   = 20 * time.Second
	defaultMaxOutput = 256 << 10
	// waitDelay is how long output pipes may stay open after the child is gone.
	waitDelay = 2 * time.Second
)

// ErrNoCompanion reports that a segment needs a program that is neither beside
// manvi nor installed.
var ErrNoCompanion = errors.New("companion program not found")

// Result is what one command answered.
type Result struct {
	// Argv is the arguments after "manvi".
	Argv []string
	// Output is stdout and stderr together, with the workspace's and the
	// person's real paths rewritten.
	Output    []byte
	Exit      int
	Truncated bool
	Duration  time.Duration
}

// Workspace is a throwaway repository, home and temp directory. It is safe for
// concurrent use; commands run one at a time, since they share the ledger.
type Workspace struct {
	mu        sync.Mutex
	binary    string
	root      string // removed by Close
	repo      string
	env       []string
	found     map[string]bool // companions linked into the workspace
	redact    *strings.Replacer
	longest   int // the longest path redact looks for
	timeout   time.Duration
	maxOutput int
}

// NewWorkspace builds the fictional repository that commands run in. binary is
// the manvi to run, and find locates git and the companions. The caller must
// Close the workspace.
func NewWorkspace(ctx context.Context, binary string, find Finder) (*Workspace, error) {
	binary, err := filepath.Abs(binary)
	if err != nil {
		return nil, fmt.Errorf("manvi binary: %w", err)
	}
	info, err := os.Stat(binary) // #nosec G703 -- checks the kind of the running manvi; nothing is opened here.
	if err != nil {
		return nil, fmt.Errorf("manvi binary: %w", err)
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
		return nil, fmt.Errorf("manvi binary %s is not an executable file", binary)
	}
	git, ok := find("git")
	if !ok || !filepath.IsAbs(git) {
		return nil, errors.New("the demo repository needs git, and none was found that manvi would run")
	}
	root, err := os.MkdirTemp("", "manvi-demo-")
	if err != nil {
		return nil, fmt.Errorf("demo workspace: %w", err)
	}
	w := &Workspace{
		binary: binary, root: root, repo: filepath.Join(root, "lantern"),
		found: map[string]bool{}, timeout: defaultTimeout, maxOutput: defaultMaxOutput,
	}
	if err := w.prepare(ctx, git, find); err != nil {
		return nil, errors.Join(err, w.Close())
	}
	return w, nil
}

// Close removes the workspace. It is safe to call twice.
func (w *Workspace) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.root == "" {
		return nil
	}
	if err := os.RemoveAll(w.root); err != nil {
		return fmt.Errorf("removing the demo workspace: %w", err)
	}
	w.root = ""
	return nil
}

func (w *Workspace) prepare(ctx context.Context, git string, find Finder) error {
	home, tmp, bin := filepath.Join(w.root, "home"), filepath.Join(w.root, "tmp"), filepath.Join(w.root, "bin")
	for _, dir := range []string{w.repo, home, tmp, bin, filepath.Join(w.repo, ".devcouncil", "graph")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("demo workspace: %w", err)
		}
	}
	realHome, err := os.UserHomeDir()
	if err != nil {
		// Without it real paths could not be rewritten out of the output.
		return fmt.Errorf("finding the home directory to redact: %w", err)
	}
	w.redact, w.longest = redactor(w.root, realHome)

	for _, name := range []string{companionStore, companionMap, companionSearch, companionVerify} {
		path, ok := find(name)
		if !ok || !filepath.IsAbs(path) {
			continue
		}
		// A link, so that the child's PATH need not name a real directory,
		// which would hold much else.
		if err := os.Symlink(path, filepath.Join(bin, exeName(name))); err != nil {
			return fmt.Errorf("linking %s into the demo workspace: %w", name, err)
		}
		w.found[name] = true
	}
	w.env = environment(home, tmp, bin, git)
	for name, key := range map[string]string{companionStore: "MANVI_STORE_BINARY", companionMap: "MANVI_MAP_BINARY"} {
		if w.found[name] {
			w.env = append(w.env, key+"="+filepath.Join(bin, exeName(name)))
		}
	}
	return w.seed(ctx, git)
}

// environment is everything a child of the demo is told. It is built from
// nothing rather than filtered from this process's own, so a credential or an
// account setting added tomorrow is withheld today.
func environment(home, tmp, bin, git string) []string {
	env := []string{
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"TERM=xterm-256color",
		"LANG=en_US.UTF-8",
		"TZ=UTC",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		// A throwaway HOME is not what keeps manvi out of the macOS Keychain;
		// this is.
		"MANVI_KEYCHAIN=off",
		// The discard port: provider and doctor reports must not describe a
		// model server that happens to run on this machine.
		"MANVI_LLM_LOCAL_BASE_URL=http://127.0.0.1:9/v1",
		// Enforcing, so a refusal is shown as one.
		"MANVI_POLICY_FILE_MODE=enforce",
		"MANVI_POLICY_COMMAND_MODE=enforce",
	}
	if runtime.GOOS != "windows" {
		path := []string{bin, "/usr/bin", "/bin"}
		if dir := filepath.Dir(git); !slices.Contains(path, dir) {
			path = append(path, dir)
		}
		return append(env, "PATH="+strings.Join(path, string(os.PathListSeparator)))
	}
	system := os.Getenv("SystemRoot")
	return append(env,
		"PATH="+strings.Join([]string{bin, filepath.Dir(git), filepath.Join(system, "System32")}, string(os.PathListSeparator)),
		"SystemRoot="+system,
		"USERPROFILE="+home,
		"APPDATA="+filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"),
		"TEMP="+tmp,
		"TMP="+tmp,
	)
}

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// Finder locates a program by its fixed name: git, or one of the companions. The
// host supplies it, because where an executable may come from is the host's
// trust decision and this package must not make a second one. ok is false when
// there is no program it would run.
type Finder func(name string) (path string, ok bool)

// Missing names the companion program that c needs and that find does not
// locate, or "" when c can run. It lets a caller leave a segment out of a list,
// and say so, before a workspace exists.
func Missing(c Command, find Finder) string {
	if c.companion == "" {
		return ""
	}
	if _, ok := find(c.companion); ok {
		return ""
	}
	return c.companion
}

// redactor rewrites the workspace and the real home directory out of output, in
// every spelling a child may print: as given, with symlinks resolved, and with
// and without macOS's /private.
func redactor(root, home string) (*strings.Replacer, int) {
	type pair struct{ old, new string }
	var pairs []pair
	seen := map[string]bool{}
	add := func(path, with string) {
		if path == "" || filepath.Dir(path) == path { // never rewrite a filesystem root
			return
		}
		forms := []string{path}
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			forms = append(forms, resolved)
		}
		for _, f := range slices.Clone(forms) {
			if rest, ok := strings.CutPrefix(f, "/private/"); ok {
				forms = append(forms, "/"+rest)
			} else if strings.HasPrefix(f, "/var/") || strings.HasPrefix(f, "/tmp/") {
				forms = append(forms, "/private"+f)
			}
			if strings.ContainsRune(f, '\\') { // Windows, inside JSON and in slash form
				forms = append(forms, strings.ReplaceAll(f, `\`, `\\`), filepath.ToSlash(f))
			}
		}
		for _, f := range forms {
			if !seen[f] {
				seen[f] = true
				pairs = append(pairs, pair{f, with})
			}
		}
	}
	add(filepath.Join(root, "lantern"), "~/lantern")
	add(filepath.Join(root, "home"), "~")
	// The two above do not exist in every caller's view before they are
	// created, so the root's resolved spellings cover them as well.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		add(filepath.Join(resolved, "lantern"), "~/lantern")
		add(filepath.Join(resolved, "home"), "~")
	}
	add(root, "~/.demo")
	add(home, "~")
	// strings.Replacer prefers the earlier pair at a position, so the longest
	// goes first.
	slices.SortStableFunc(pairs, func(a, b pair) int { return len(b.old) - len(a.old) })
	args, longest := make([]string, 0, 2*len(pairs)), 0
	for _, p := range pairs {
		args = append(args, p.old, p.new)
		longest = max(longest, len(p.old))
	}
	return strings.NewReplacer(args...), longest
}

// The fictional project.
var seedFiles = []struct{ path, body string }{
	{".gitignore", ".devcouncil/*\n!/.devcouncil/\n!.devcouncil/config.yaml\n"},
	{"README.md", "# lantern\n\nA small light for dark terminals.\n"},
	{"go.mod", "module example.com/lantern\n\ngo 1.22\n"},
	{"cmd/lantern/main.go", "package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/lantern/internal/beam\"\n)\n\nfunc main() {\n\tfmt.Println(beam.Shine(3))\n}\n"},
	{"internal/beam/beam.go", "// Package beam draws light.\npackage beam\n\nimport \"strings\"\n\n// Shine returns a beam n cells long.\nfunc Shine(n int) string {\n\treturn strings.Repeat(\"*\", max(n, 0))\n}\n"},
	{"internal/beam/beam_test.go", "package beam\n\nimport \"testing\"\n\nfunc TestShine(t *testing.T) {\n\tif got := Shine(2); got != \"**\" {\n\t\tt.Fatalf(\"Shine(2) = %q\", got)\n\t}\n}\n"},
}

func (w *Workspace) seed(ctx context.Context, git string) error {
	for _, f := range seedFiles {
		path := filepath.Join(w.repo, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("demo repository: %w", err)
		}
		if err := os.WriteFile(path, []byte(f.body), 0o600); err != nil {
			return fmt.Errorf("demo repository: %w", err)
		}
	}
	identity := []string{
		"GIT_AUTHOR_NAME=Ada Lantern", "GIT_AUTHOR_EMAIL=ada@lantern.example", "GIT_AUTHOR_DATE=2026-01-05T09:00:00Z",
		"GIT_COMMITTER_NAME=Ada Lantern", "GIT_COMMITTER_EMAIL=ada@lantern.example", "GIT_COMMITTER_DATE=2026-01-05T09:00:00Z",
	}
	env := slices.Concat(w.env, identity)
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "-A"},
		{"commit", "-q", "--no-gpg-sign", "-m", "Light the lantern"},
	} {
		res, err := w.exec(ctx, git, args, env)
		if err != nil {
			return fmt.Errorf("demo repository: git %s: %w", args[0], err)
		}
		if res.Exit != 0 {
			return fmt.Errorf("demo repository: git %s exited %d: %s", args[0], res.Exit, res.Output)
		}
	}
	// One uncommitted line, so that a status has something to report.
	readme := filepath.Join(w.repo, "README.md")
	if err := os.WriteFile(readme, []byte(seedFiles[1].body+"\nRun it with: go run ./cmd/lantern\n"), 0o600); err != nil {
		return fmt.Errorf("demo repository: %w", err)
	}
	return nil
}

// Run runs one segment's command. A nonzero exit is a result, not an error; an
// error means there is no answer to show, or only part of one.
func (w *Workspace) Run(ctx context.Context, c Command) (Result, error) {
	if len(c.Argv) == 0 {
		return Result{}, fmt.Errorf("segment %q has no arguments", c.ID)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.root == "" {
		return Result{}, errors.New("the demo workspace is closed")
	}
	if c.companion != "" && !w.found[c.companion] {
		return Result{}, fmt.Errorf("segment %q needs %s beside manvi or on PATH: %w", c.ID, c.companion, ErrNoCompanion)
	}
	for _, args := range c.setup {
		res, err := w.exec(ctx, w.binary, args, w.env)
		if err != nil {
			return Result{}, fmt.Errorf("segment %q setup %v: %w", c.ID, args, err)
		}
		if res.Exit != 0 {
			return Result{}, fmt.Errorf("segment %q setup %v exited %d: %s", c.ID, args, res.Exit, res.Output)
		}
	}
	res, err := w.exec(ctx, w.binary, c.Argv, w.env)
	if err != nil {
		return res, fmt.Errorf("segment %q: %w", c.ID, err)
	}
	return res, nil
}

// capped keeps the first limit bytes written to it and accepts the rest, so a
// talkative child is neither blocked nor held in memory.
type capped struct {
	buf   bytes.Buffer
	limit int
	cut   bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.limit - c.buf.Len()
	if len(p) > room {
		c.cut = true
		c.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

// exec runs one child in the repository, bounded in time and output.
func (w *Workspace) exec(ctx context.Context, program string, args, env []string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	// #nosec G204 -- program is this manvi or the git the caller's resolver chose; args come from the fixed command table.
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = w.repo
	cmd.Env = env
	out := &capped{limit: w.maxOutput}
	var sink io.Writer = out // one value for both, so writes are serialised
	cmd.Stdout, cmd.Stderr = sink, sink
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = waitDelay

	start := time.Now()
	err := cmd.Run()
	if cmd.Process != nil {
		// A grandchild the command left behind must not outlive the segment.
		proc.KillGroup(cmd.Process.Pid)
	}
	res := Result{Argv: slices.Clone(args), Truncated: out.cut, Duration: time.Since(start), Output: w.clean(out)}
	if cmd.ProcessState != nil {
		res.Exit = cmd.ProcessState.ExitCode()
	}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return res, fmt.Errorf("stopped after %s: %w", res.Duration.Round(time.Millisecond), ctx.Err())
	case err == nil:
		return res, nil
	case errors.As(err, &exit) && res.Exit >= 0:
		return res, nil
	default:
		return res, err
	}
}

// clean rewrites real paths out of the output. A cut can leave half a path at
// the end, which no rewrite would match, so a cut answer ends at its last whole
// line.
func (w *Workspace) clean(out *capped) []byte {
	raw := out.buf.Bytes()
	if out.cut {
		if i := bytes.LastIndexByte(raw, '\n'); i >= 0 {
			raw = raw[:i+1]
		} else {
			raw = raw[:max(len(raw)-w.longest, 0)]
		}
	}
	return []byte(w.redact.Replace(string(raw)))
}
