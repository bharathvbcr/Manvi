package serve

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/testplan"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/gitversion"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// affectedTestsGateEnv turns on the prototype of
// docs/research/affected-tests-gate.md. Off by default. With it on:
//
//   - a changed Rust or Go file selects its whole crate or package and every one
//     that depends on it, read from the manifests and imports, beside whatever
//     the DevMap blast reached;
//   - an empty Python or TypeScript selection, or one over the path cap, runs the
//     project's whole suite instead of nothing;
//   - the sandboxed command gets a private in-memory copy of the checkout, at the
//     checkout's own path, and build caches in the sandbox's private /tmp. An
//     auto-fix's files are shown at the path of the reviewed checkout, where the
//     dependencies are installed. Nothing it writes reaches the host. Only
//     bubblewrap can do this; elsewhere the tests are reported as not run;
//   - an auto-fix is verified only when a test command ran and passed.
const affectedTestsGateEnv = "MANVI_EXP_AFFECTED_TESTS_GATE"

func affectedTestsGateOn() bool { return os.Getenv(affectedTestsGateEnv) == "1" }

// affectedTestsGateScratch is inside the sandbox's own /tmp, never the host's.
const affectedTestsGateScratch = "/tmp/manvi-affected-tests"

// affectedTestsGateBuildEnv points build tools at writable sandbox paths. When
// checkoutDir is non-empty, CARGO_TARGET_DIR stays inside the private in-memory
// checkout copy so workspace tests that invoke cargo from target/ remain under
// the workspace root. Host paths and caches stay read-only.
func affectedTestsGateBuildEnv(checkoutDir string) []string {
	targetDir := affectedTestsGateScratch + "/target"
	if strings.TrimSpace(checkoutDir) != "" {
		targetDir = filepath.Join(checkoutDir, "target")
	}
	return verifyBuildEnv(affectedTestsGateScratch, "/tmp", targetDir)
}

// hostVerifyBuildEnv is the same for a containment backend that has no private
// /tmp of its own. dir is this run's own directory: a fixed path in the host's
// temporary directory would let one pull request's tests, or another user, put
// build results where the next run reads them, and Windows has no /tmp.
func hostVerifyBuildEnv(dir string) []string {
	return verifyBuildEnv(dir, dir, filepath.Join(dir, "target"))
}

func verifyBuildEnv(scratch, tmp, cargoTarget string) []string {
	name := "manvi"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return []string{
		"USER=" + name, // HOME already says as much, and tests ask for it
		"XDG_RUNTIME_DIR=" + scratch + "/run",
		"GOCACHE=" + scratch + "/go-build",
		"CARGO_TARGET_DIR=" + cargoTarget,
		"CARGO_INCREMENTAL=0",
		"TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp, // the host's may not be writable here
		"CARGO_PROFILE_DEV_DEBUG=0", // the directory is memory-backed
	}
}

// affectedTestsGateCopyScript unpacks the private copy and runs the command in it.
// $1 tar, $2 checkout, $3 directory under it, $4 how many pairs follow, then that
// many "directory, where its content is" pairs, then the command. The archive
// arrives on standard input.
//
// A node_modules directory is rebuilt as links to its entries, because Vite
// writes beside them. Its caches are left out, and a link that was there, or a
// scope, is rebuilt as itself.
const affectedTestsGateCopyScript = `tar=$1 to=$2 dir=$3 n=$4; shift 4
mirror() {
  mkdir -p "$2" || return 1
  for e in "$1"/* "$1"/.[!.]*; do
    case ${e##*/} in .vite|.vite-temp|.cache) continue ;; esac
    if [ -L "$e" ]; then cp -P "$e" "$2/" || return 1
    elif [ -d "$e" ] && [ "${e##*/@}" != "$e" ]; then ( mirror "$e" "$2/${e##*/}" ) || return 1
    elif [ -e "$e" ]; then ln -s "$e" "$2/" || return 1
    fi
  done
}
{ "$tar" -C "$to" --no-same-owner -xf - && mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"; } || exit 97
while [ "$n" -gt 0 ]; do mirror "$2" "$1" || exit 97; shift 2; n=$((n-1)); done
cd "$to/$dir" || exit 97
exec "$@" </dev/null`

// affectedTestsGateLocalBin runs an installed Node program by path. npx would run
// the same file, but refuses when the project asks for another Node or npm.
const affectedTestsGateLocalBin = `d=$PWD
while [ ! -x "$d/node_modules/.bin/$0" ]; do [ "$d" = / ] && { echo "$0 is not installed"; exit 97; }; d=$(dirname "$d"); done
exec "$d/node_modules/.bin/$0" "$@"`

const (
	affectedTestsGateCopyFailed = 97 // the scripts' own exit status: no test ran
	affectedTestsGateMaxKept    = 256
)

var (
	errNoTestRan = errors.New("the command ran no test")
)

// gatePatterns compiles the gate's patterns on first use: the gate is off by
// default, so a start of manvi must not pay for them.
var gatePatterns = sync.OnceValue(func() *gatePatternSet {
	return &gatePatternSet{
		ansiCodes:     regexp.MustCompile("\x1b\\[[0-9;]*m"),
		ranCargo:      regexp.MustCompile(`(?m)^test result: ok\. [1-9]\d* passed`),
		ranGo:         regexp.MustCompile(`(?m)^ok\s+\S+\s+[\d.]+s(?:\s+coverage: .*)?\s*$`),
		ranPytest:     regexp.MustCompile(`(?m)\b[1-9]\d* passed\b|^[.sxX]*\.[.sxX]*\s+\[ *\d+%\]\s*$`), // with -qq only the dots are left
		ranNode:       regexp.MustCompile(`(?m)^\s*Tests:?\s.*\b[1-9]\d* passed|^(?:#|ℹ) pass [1-9]`),
		cargoNotReady: regexp.MustCompile(`(?m)^(?:error: | +)[^|\n]*(?:failed to (?:download|get|fetch|load source)|[Cc]ould not resolve host|--locked was passed|attempting to make an HTTP request, but --offline)`),
		cargoReadOnly: regexp.MustCompile(`(?m)^(?:error: | +)[^|\n]*Read-only file system \(os error 30\)`),
		goNoCache:     regexp.MustCompile(`(?m)^build cache is required, `),
		goTestFailed:  regexp.MustCompile(`(?m)^--- FAIL|^FAIL\t\S+\t[0-9.]+s$`),
		goNotReady:    regexp.MustCompile(`(?m)module lookup disabled|/mod/\S*: read-only file system|dial tcp|no such host`),
		goModuleLine:  regexp.MustCompile(`(?m)^module\s+"?([^\s"]+)`),
		goReplace:     regexp.MustCompile(`(?m)^\s*(?:replace\s+)?\S+(?:\s+v\S+)?\s+=>\s+(\.{1,2}(?:/\S*)?)\s*(?://.*)?$`),
		cargoTable:    regexp.MustCompile(`^\s*\[\[?\s*([A-Za-z0-9_-](?:"[^"]*"|'[^']*'|[^\]"'])*?)\s*\]\]?\s*(?:#.*)?$`),
		cargoKey:      regexp.MustCompile(`^\s*["']?([A-Za-z0-9_-]+)["']?\s*(?:\.\s*([A-Za-z0-9_-]+)\s*)?=`),
		cargoRename:   regexp.MustCompile(`\bpackage\s*=\s*["']([^"']+)["']`),
		cargoPathDep:  regexp.MustCompile(`\bpath\s*=\s*["']([^"']+)["']`),
		cargoQuoted:   regexp.MustCompile(`"([^"]*)"|'([^']*)'`),
		cargoComment:  regexp.MustCompile(`(?m)^\s*#.*$`),
	}
})

type gatePatternSet struct {
	ansiCodes, ranCargo, ranGo, ranPytest, ranNode, cargoNotReady, cargoReadOnly, goNoCache, goTestFailed, goNotReady, goModuleLine, goReplace, cargoTable, cargoKey, cargoRename, cargoPathDep, cargoQuoted, cargoComment *regexp.Regexp
}

// runsTests reports whether a command is a test runner's. A required check may
// be any other program, whose exit status is all there is to read.
func runsTests(program string, argv []string) bool {
	switch program {
	case "cargo", "go":
		return len(argv) > 1 && argv[1] == "test"
	case "node":
		return slices.Contains(argv, "--test")
	case "sh":
		return slices.Contains(argv, affectedTestsGateLocalBin)
	}
	return program == "pytest"
}

// ranNoTest reports whether a test command ended well without running a test.
func ranNoTest(program string, argv []string, exitCode int, output string) bool {
	if program == "pytest" && exitCode == 5 { // pytest's own status for "no tests collected"
		return true
	}
	return exitCode == 0 && runsTests(program, argv) && !testsRan(program, output)
}

// testsRan reports whether the output of a command that exited 0 shows a test.
func testsRan(program, output string) bool {
	output = gatePatterns().ansiCodes.ReplaceAllString(output, "")
	switch program {
	case "cargo":
		return gatePatterns().ranCargo.MatchString(output)
	case "go":
		return gatePatterns().ranGo.MatchString(output)
	case "pytest":
		return gatePatterns().ranPytest.MatchString(output)
	}
	return gatePatterns().ranNode.MatchString(output)
}

// affectedTestsGateRunner runs a command on root's files, shown at the path at,
// in Manvi's sandbox: no network, no host path writable, secrets left out. at
// differs from root when an auto-fix worktree stands in for the reviewed
// checkout. A command that exits 0 without running a test has not run.
func affectedTestsGateRunner(root, at string) PRVerifyCmdRunner {
	return privateCopyVerifyRunner(root, at, verifyRunOptions{testsMustRun: true})
}

// privateCopyVerifyRunner executes a verification command inside a bubblewrap
// private in-memory copy of root mounted at at, keeping all host paths
// read-only.
func privateCopyVerifyRunner(root, at string, opts verifyRunOptions) PRVerifyCmdRunner {
	return func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult {
		notRun := func(err error) PRVerifyCmdResult { return PRVerifyCmdResult{ExitCode: -1, Err: err} }
		if len(argv) == 0 {
			return notRun(errors.New("empty command"))
		}
		if backend := prVerifyProbeContainment(ctx).Backend; backend != sandbox.ContainmentBackendBwrap {
			return notRun(fmt.Errorf("the affected-tests prototype needs bubblewrap; this host has %q", backend))
		}
		root, err := filepath.EvalSymlinks(root)
		if err != nil {
			return notRun(err)
		}
		at, err := filepath.EvalSymlinks(at)
		if err != nil {
			return notRun(err)
		}
		dir, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return notRun(err)
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil || !filepath.IsLocal(rel) {
			return notRun(fmt.Errorf("%s is outside the checkout", dir))
		}
		// Validate the target command first so a missing toolchain binary on an
		// empty PATH surfaces its own name rather than a helper binary's.
		cmdBin, err := resolveVerifyExecutable(argv[0], at, root)
		if err != nil {
			return notRun(err)
		}
		shBin, err := resolveVerifyExecutable("/bin/sh", at, root)
		if err != nil {
			return notRun(err)
		}
		tarBin, err := resolveVerifyExecutable("tar", at, root)
		if err != nil {
			return notRun(err)
		}
		names, private, err := planPrivateCopy(ctx, root, at, opts.showBuildOutputs)
		if err != nil {
			return notRun(fmt.Errorf("plan the private copy: %w", err))
		}
		var asides []string
		for i, d := range private.Aside {
			asides = append(asides, filepath.Join(at, filepath.FromSlash(d)), private.PrivateCopyAside(i))
		}

		if timeout <= 0 {
			timeout = defaultPRVerifyCheckTimeout
		}
		runCtx, cancel := context.WithTimeout(ctx, min(max(timeout, time.Second), maxPRVerifyCheckTimeout))
		defer cancel()
		full := append([]string{shBin, "-c", affectedTestsGateCopyScript, "sh", tarBin, at, filepath.ToSlash(rel), strconv.Itoa(len(private.Aside))}, asides...)
		full = append(append(full, cmdBin), argv[1:]...)
		wrapped, err := prVerifyWrapExec(runCtx, sandbox.WorkspaceSpec{
			WorktreeRoot: at, ReadOnly: true, PrivateCopy: private,
			EgressMode: sandbox.EgressDenyAll, EgressPolicy: &sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
		}, full)
		if err != nil {
			return notRun(fmt.Errorf("OS containment unavailable for verification command: %w", err))
		}
		defer func() { _ = wrapped.Close() }()
		if len(wrapped.Argv) == 0 {
			return notRun(errors.New("OS containment wrapper produced empty argv"))
		}

		start := time.Now()
		cmd := exec.CommandContext(runCtx, wrapped.Argv[0], wrapped.Argv[1:]...) //nolint:gosec // OS-contained verification command with validated external argv[0]
		cmd.ExtraFiles = append(cmd.ExtraFiles, wrapped.ExtraFiles...)
		proc.ConfigureGroup(cmd)
		cmd.Dir = at
		buildIn := filepath.Join(at, filepath.FromSlash(rel))
		if slices.Contains(private.Keep, path.Join(filepath.ToSlash(rel), "target")) {
			buildIn = "" // the checkout's own target is shown read-only, so cargo builds elsewhere
		}
		cmd.Env = append(sandbox.SanitizedSandboxEnv(prVerifyAllowlistedEnv()), affectedTestsGateBuildEnv(buildIn)...)
		archive, writer := io.Pipe()
		copied := make(chan error, 1)
		go func() {
			err := writeCopyArchive(writer, root, names)
			writer.CloseWithError(err)
			copied <- err
		}()
		cmd.Stdin = archive
		var buf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		err, timedOut := proc.RunBounded(runCtx, cmd.Run)
		_ = archive.Close()
		copyErr := <-copied
		output := buf.String()
		res := PRVerifyCmdResult{Output: truncateReviewTail(output, maxPRVerifyOutputExcerpt), DurationMS: time.Since(start).Milliseconds(), TimedOut: timedOut, Err: err}
		program := strings.TrimSuffix(filepath.Base(argv[0]), ".exe")
		if err != nil {
			res.ExitCode = -1
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				res.ExitCode = exitErr.ExitCode()
			}
		}
		switch {
		case copyErr != nil && !errors.Is(copyErr, io.ErrClosedPipe): // tar takes a stream cut between two files for a whole one
			res.ExitCode, res.Err = -1, copyErr
		case res.ExitCode == affectedTestsGateCopyFailed:
			res.ExitCode, res.Err = -1, fmt.Errorf("the tests could not be started: %s", res.Output)
		case classifyVerifyBuildNotReady(program, res.ExitCode, output) != nil:
			res.ExitCode, res.Err = -1, classifyVerifyBuildNotReady(program, res.ExitCode, output)
		case opts.testsMustRun && ranNoTest(program, argv, res.ExitCode, output):
			res.ExitCode, res.Err = -1, errNoTestRan
		case res.ExitCode > 0 && runsTests(program, argv):
			res.failures = testFailures(program, output) // the excerpt may have lost some
		}
		return res
	}
}

func insideEither(p string, roots ...string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		within, err := pathWithin(root, p)
		return err != nil || within
	})
}

// writeCopyArchive writes the named files of root as a tar stream. It reads
// through os.Root, so no link in the checkout can lead it outside.
func writeCopyArchive(w io.Writer, root string, names []string) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	out := tar.NewWriter(w)
	add := func(name string) error {
		info, err := dir.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil // tracked, and deleted by the change
		}
		if err != nil {
			return err
		}
		link := ""
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if link, err = dir.Readlink(name); err != nil {
				return err
			}
		case !info.IsDir() && !info.Mode().IsRegular():
			return nil
		}
		head, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		head.Name, head.Format = name, tar.FormatPAX
		if info.IsDir() {
			head.Name += "/"
		}
		if err := out.WriteHeader(head); err != nil || !info.Mode().IsRegular() {
			return err
		}
		f, err := dir.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		_, err = io.CopyN(out, f, info.Size())
		return err
	}
	for _, name := range names {
		if err := add(name); err != nil {
			return fmt.Errorf("copy %s: %w", name, err)
		}
	}
	return out.Close()
}

// isIgnoredBuildOutputDir reports whether base is a git-ignored generated build
// or test-output directory that should be omitted from read-only Keep mounts so
// sandboxed tests can create or replace it inside the writable private copy.
func isIgnoredBuildOutputDir(base string) bool {
	if isCommandMadeDir(base) {
		return true
	}
	switch base {
	case "book", "build", "dist", "out", "_build", "htmlcov", ".cache",
		".next", ".nuxt", ".svelte-kit", ".turbo", ".parcel-cache",
		".vite", ".vitest", ".jest", ".tox", ".nox", ".hypothesis", ".eggs",
		".coverage", "test-results", "playwright-report", "tmp":
		return true
	}
	return false
}

// isCommandMadeDir reports whether base is something a build or test command
// makes for itself, under a name no project gives its sources.
func isCommandMadeDir(base string) bool {
	switch base {
	case ".", ".devmap", "target", "coverage", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache":
		return true
	}
	return false
}

// planPrivateCopy lists the files of root to copy, without the secrets Manvi
// finds, and what is shown in place from at: its git metadata and whatever git
// ignores there, which is where dependencies are installed. Links are never
// bound, since one could point at something the sandbox masks.
//
// An ignored build output is left out, so that the command starts without one,
// unless showOutputs asks for it. It is then copied, for a command that builds
// again has to replace it, or shown read-only when it is too large for memory.
func planPrivateCopy(ctx context.Context, root, at string, showOutputs bool) ([]string, *sandbox.PrivateCopy, error) {
	secretFiles, secretDirs, err := sandbox.FindSecretPaths(ctx, root, nil)
	if err != nil {
		return nil, nil, err
	}
	// FindSecretPaths names what it finds under the resolved root. A root given
	// by another name (a link, or a Windows short name) would match none of them,
	// and every secret would be copied.
	secretRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, err
	}
	secret := func(rel string) bool {
		p := filepath.Join(secretRoot, filepath.FromSlash(rel))
		return slices.Contains(secretFiles, p) || slices.ContainsFunc(secretDirs, func(d string) bool {
			return p == d || strings.HasPrefix(p, d+string(filepath.Separator))
		})
	}

	files, err := scanGit(ctx, root, "ls-files", "-z", "--cached", "--recurse-submodules")
	if err != nil {
		// Only a directory with no git metadata is read without git. Where git
		// failed (a deadline, a broken index), what it ignores is unknown.
		if _, statErr := os.Lstat(filepath.Join(root, ".git")); !errors.Is(statErr, fs.ErrNotExist) {
			return nil, nil, err
		}
		return planPrivateCopyNonGit(root, at, secret)
	}
	untracked, err := scanGit(ctx, root, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, nil, err
	}
	files = append(files, untracked...)
	ignored, err := scanGit(ctx, at, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return nil, nil, err
	}

	var names []string
	seen := map[string]bool{}
	for rel := range strings.SplitSeq(string(files), "\x00") {
		rel = strings.TrimSuffix(rel, "/")
		if rel == "" || seen[rel] || secret(rel) || strings.HasPrefix(rel, ".devmap/") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(at, filepath.FromSlash(rel), ".git")); err == nil && root != at {
			return nil, nil, fmt.Errorf("the submodule %s is not checked out beside the patch", rel)
		}
		seen[rel] = true
		names = append(names, rel)
	}
	out := &sandbox.PrivateCopy{}
	if root != at {
		out.Hide = []string{root}
	}
	outputs := buildOutputBudget{files: affectedTestsGateMaxFiles, bytes: buildOutputsMaxBytes}
	for rel := range strings.SplitSeq(".git\x00"+string(ignored), "\x00") {
		rel = strings.TrimSuffix(rel, "/")
		if base := path.Base(rel); isIgnoredBuildOutputDir(base) {
			if !showOutputs || root != at || base == "." || base == ".devmap" {
				continue // empty, or generated output the command makes/replaces for itself
			}
			if copied, ok := outputs.take(root, rel, secret); ok {
				names = append(names, copied...)
				continue
			}
		}
		info, err := os.Lstat(filepath.Join(at, filepath.FromSlash(rel)))
		if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) || seen[rel] {
			continue
		}
		if path.Base(rel) == "node_modules" && info.IsDir() {
			out.Aside = append(out.Aside, rel)
		} else {
			out.Keep = append(out.Keep, rel)
		}
		if len(out.Keep)+len(out.Aside) > affectedTestsGateMaxKept {
			return nil, nil, fmt.Errorf("more than %d ignored paths", affectedTestsGateMaxKept)
		}
	}
	return names, out, nil
}

// buildOutputsMaxBytes bounds the build outputs copied into the sandbox's
// memory-backed checkout.
const buildOutputsMaxBytes = 256 << 20

// buildOutputBudget is how much more build output one private copy may hold.
type buildOutputBudget struct {
	files int
	bytes int64
}

// take lists the build output at rel for copying and pays for it. It takes all
// of it but the secrets, or nothing: what does not fit, cannot be read, or holds
// a repository of its own, whose metadata only a mount keeps apart, is left to
// be shown in place.
func (b *buildOutputBudget) take(root, rel string, secret func(rel string) bool) ([]string, bool) {
	left := *b
	var names []string
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(rel)), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if secret(name) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			left.bytes -= info.Size()
		}
		left.files--
		if left.files < 0 || left.bytes < 0 || d.Name() == ".git" {
			return errors.New("not copied")
		}
		names = append(names, name)
		return nil
	})
	if err != nil {
		return nil, false
	}
	*b = left
	return names, true
}

// planPrivateCopyNonGit plans a private copy for a checkout directory without
// git metadata (e.g. a temporary module or crate directory). Nothing says there
// what is generated, so a "build" or "out" directory is copied: it may be source.
func planPrivateCopyNonGit(root, at string, secret func(rel string) bool) ([]string, *sandbox.PrivateCopy, error) {
	var names []string
	out := &sandbox.PrivateCopy{}
	if root != at {
		out.Hide = []string{root}
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		base := path.Base(rel)
		if base == ".git" || isCommandMadeDir(base) || secret(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if base == "node_modules" && d.IsDir() {
			if len(out.Keep)+len(out.Aside) >= affectedTestsGateMaxKept {
				return fmt.Errorf("more than %d ignored paths", affectedTestsGateMaxKept)
			}
			out.Aside = append(out.Aside, rel)
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		if len(names) >= affectedTestsGateMaxFiles {
			return fmt.Errorf("more than %d files in checkout", affectedTestsGateMaxFiles)
		}
		names = append(names, rel)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return names, out, nil
}

// baselineCheckFunc lazily materializes the unchanged base tree and returns a
// runner for it along with a cleanup callback. Called only when a planned test
// command fails on the changed tree.
type baselineCheckFunc func(ctx context.Context) (baseDir string, baseRunner PRVerifyCmdRunner, cleanup func(), err error)

// gitBaselineCheck returns a baselineCheckFunc that checks out the merge base
// (or baseSHA when headSHA is empty) into a temporary detached worktree on
// demand and cleans it up when done.
func gitBaselineCheck(root, baseSHA, headSHA string, injected PRVerifyCmdRunner) baselineCheckFunc {
	baseSHA = strings.TrimSpace(baseSHA)
	headSHA = strings.TrimSpace(headSHA)
	if baseSHA == "" {
		return nil
	}
	return func(ctx context.Context) (string, PRVerifyCmdRunner, func(), error) {
		ref := baseSHA
		if headSHA != "" {
			if mb, err := prMergeBase(ctx, root, baseSHA, headSHA); err == nil {
				ref = mb
			}
		}
		resolved, err := scanGit(ctx, root, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
		if err != nil {
			return "", nil, nil, fmt.Errorf("resolve baseline ref %q: %w", ref, err)
		}
		sha := strings.TrimSpace(string(resolved))
		if !isPRReviewSHA40(sha) {
			return "", nil, nil, fmt.Errorf("baseline ref %q resolved to invalid commit %q", ref, sha)
		}
		wtParent, err := os.MkdirTemp("", "manvi-baseline-wt-*")
		if err != nil {
			return "", nil, nil, fmt.Errorf("create baseline worktree dir: %w", err)
		}
		wtDir := filepath.Join(wtParent, "wt")
		wtAddArgs := []string{"worktree", "add"}
		if gitversion.SupportsRelativeWorktreePaths(ctx, root) {
			wtAddArgs = append(wtAddArgs, "--relative-paths")
		}
		wtAddArgs = append(wtAddArgs, "--detach", wtDir, sha)
		if _, err := scanGit(ctx, root, wtAddArgs...); err != nil {
			_ = os.RemoveAll(wtParent)
			return "", nil, nil, fmt.Errorf("create baseline worktree at %s: %w", sha, err)
		}
		cleanup := func() {
			rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _ = scanGit(rmCtx, root, "worktree", "remove", "--force", wtDir)
			_ = os.RemoveAll(wtParent)
		}
		baseRunner := injected
		if baseRunner == nil {
			baseRunner = affectedTestsGateRunner(wtDir, root)
		}
		return wtDir, baseRunner, cleanup, nil
	}
}

// baselineHasTargets reports whether the group's working directory and any
// explicit file or Go package targets already exist on the unchanged tree.
// A newly added test file or package that fails on the changed tree must not
// be downgraded just because it does not exist on the base commit.
func baselineHasTargets(baseDir string, g testplan.Group) bool {
	baseWorkDir := filepath.Join(baseDir, filepath.FromSlash(g.WorkDir))
	info, err := os.Stat(baseWorkDir)
	if err != nil || !info.IsDir() {
		return false
	}
	if g.Kind == testplan.LangGo {
		for _, target := range g.Targets {
			if target == "" || target == "./..." || target == "..." {
				continue
			}
			if _, err := os.Stat(filepath.Join(baseWorkDir, filepath.FromSlash(target))); err != nil {
				return false
			}
		}
	}
	for _, f := range g.Files {
		if f == "" {
			continue
		}
		_, errRoot := os.Stat(filepath.Join(baseDir, filepath.FromSlash(f)))
		_, errWork := os.Stat(filepath.Join(baseWorkDir, filepath.FromSlash(f)))
		if errRoot != nil && errWork != nil {
			return false
		}
	}
	return true
}

// runAffectedTestsGate plans and runs. It always returns at least one check, so
// a selection of nothing is reported as not run and never as silence. whole is for
// a list of reached tests that was computed for other changes than these. When
// baseline is non-nil and a planned command fails, the same command is replayed
// against the unchanged tree. Only if it fails there too, and names no failure
// the unchanged tree does not have, is the check downgraded to PRCheckNotRun with
// the baseline failure reason.
func runAffectedTestsGate(ctx context.Context, root string, changed, reached []string, whole bool, runner PRVerifyCmdRunner, baseline baselineCheckFunc) []PRVerificationCheck {
	groups, unplaced := planAffectedTestsGate(root, changed, reached, whole)
	var (
		baseReady   bool
		baseErr     error
		baseDir     string
		baseRunner  PRVerifyCmdRunner
		baseCleanup func()
	)
	defer func() {
		if baseCleanup != nil {
			baseCleanup()
		}
	}()
	var checks []PRVerificationCheck
	for i, g := range groups {
		name := "affected_tests:" + g.Kind
		if g.WorkDir != "." && g.WorkDir != "" {
			name += ":" + g.WorkDir
		}
		if i >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{Name: name, Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun, Targets: g.Targets,
				Reason: fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns)})
			continue
		}
		argv := g.Argv
		if baseline != nil && g.Runner == testplan.RunnerCargo {
			// cargo stops at the first target that fails, which would leave the
			// failures behind it out of the comparison.
			argv = append(slices.Clone(argv), "--no-fail-fast")
		}
		res := runner(ctx, filepath.Join(root, filepath.FromSlash(g.WorkDir)), argv, maxPRVerifyCheckTimeout)
		chk := verifyCmdResultToCheck(name, PRCheckKindAffectedTests, g.Targets, res)
		if chk.Status == PRCheckFailed && baseline != nil && ctx.Err() == nil {
			if !baseReady {
				baseReady = true
				baseDir, baseRunner, baseCleanup, baseErr = baseline(ctx)
			}
			if baseErr == nil && baseRunner != nil && baselineHasTargets(baseDir, g) {
				baseRes := baseRunner(ctx, filepath.Join(baseDir, filepath.FromSlash(g.WorkDir)), argv, maxPRVerifyCheckTimeout)
				baseChk := verifyCmdResultToCheck(name, PRCheckKindAffectedTests, g.Targets, baseRes)
				chk.DurationMS += baseRes.DurationMS
				missingNewCrate := g.Kind == testplan.LangRust && strings.Contains(baseRes.Output, "did not match any packages")
				failures, baseFailures := res.failureNames(argv), baseRes.failureNames(argv)
				added := newTestFailures(failures, baseFailures)
				switch {
				case baseChk.Status == PRCheckFailed && !missingNewCrate && len(added) > 0:
					chk.Reason += "; the unchanged tree fails too, but not in: " + testFailureList(added)
				case baseChk.Status == PRCheckFailed && !missingNewCrate && len(failures) == 0 && len(baseFailures) > 0:
					chk.Reason += "; the unchanged tree fails too, but in named tests, and this failure names none"
				case baseChk.Status == PRCheckFailed && !missingNewCrate:
					chk.Status = PRCheckNotRun
					chk.Reason = fmt.Sprintf("command also failed on the unchanged tree (%s): %s", baseChk.Reason, chk.Reason)
				case baseChk.Status == PRCheckNotRun:
					// A run that did not happen says nothing about the unchanged
					// tree, so the failure stands.
					chk.Reason += fmt.Sprintf("; the unchanged tree could not be tried: %s", baseChk.Reason)
				}
			}
		}
		checks = append(checks, chk)
	}
	if len(unplaced) > 0 {
		checks = append(checks, PRVerificationCheck{Name: "affected_tests:unsupported", Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun,
			Reason: "files in no project with a supported test runner, or tests it cannot run", Targets: unplaced})
	}
	if len(checks) == 0 {
		checks = append(checks, PRVerificationCheck{Name: "affected_tests", Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun,
			Reason: "no test command covers the changed files"})
	}
	return checks
}

// verifyAutoFixTestsGate verifies a patch only when every planned test command
// ran a test and passed. The tests DevMap reached were computed for the reviewed
// pull request, not for the patch, so they only ever add to what runs.
func (m *PRReviewModule) verifyAutoFixTestsGate(ctx context.Context, checkout, wtDir string, changed, reached, notes []string) (string, error) {
	runner := m.Deps.RunVerificationCmd
	if runner == nil {
		if !m.Deps.AllowVerificationExec {
			return strings.Join(append(notes, "affected_tests:not_run"), ", "), errors.New("not_run: no test ran on the patch, because running repository commands is disabled")
		}
		if checkout == "" {
			checkout = wtDir
		}
		runner = affectedTestsGateRunner(wtDir, checkout)
	}
	var baseline baselineCheckFunc
	if checkout != "" && checkout != wtDir {
		baseline = func(context.Context) (string, PRVerifyCmdRunner, func(), error) {
			baseRunner := m.Deps.RunVerificationCmd
			if baseRunner == nil {
				baseRunner = affectedTestsGateRunner(checkout, checkout)
			}
			return checkout, baseRunner, func() {}, nil
		}
	}
	var refused, undecided error
	for _, tc := range runAffectedTestsGate(ctx, wtDir, changed, reached, true, runner, baseline) {
		notes = append(notes, fmt.Sprintf("%s:%s", tc.Name, tc.Status))
		why := formatAutoFixCheckError(tc)
		switch {
		case tc.Status == PRCheckFailed && refused == nil:
			refused = why
		case tc.Status != PRCheckPassed && tc.Status != PRCheckFailed && undecided == nil:
			undecided = why
		}
	}
	if refused == nil {
		refused = undecided
	}
	return strings.Join(notes, ", "), refused
}

// prChangedPaths lists the files that differ between two commits.
func prChangedPaths(ctx context.Context, root, from, to string) ([]string, error) {
	out, err := scanGit(ctx, root, "diff", "--name-only", "--no-renames", "-z", "--no-ext-diff", "--end-of-options", from, to)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}
