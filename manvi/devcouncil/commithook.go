package devcouncil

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
	"sort"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	// envHookHelper signals a test binary (TestMain) to dispatch to RunGitHook
	// instead of running the test suite.
	envHookHelper = "MANVI_GIT_HOOK_HELPER"
	// envHookBinary overrides the executable invoked by managed git hook scripts.
	envHookBinary = "MANVI_HOOK_BINARY"
	// maxHookStdinBytes bounds stdin buffered for pre-push / reference-transaction.
	maxHookStdinBytes = 16 << 20
	// maxHookCommits bounds how many commits a single push or reference
	// transaction scans before failing closed.
	maxHookCommits = 200
)

var (
	managedHooksMu  sync.Mutex
	managedHooksDir string
	managedHooksBin string
)

// managedHookNames are the git hooks materialized in the managed core.hooksPath.
var managedHookNames = []string{
	"pre-commit",
	"pre-push",
	"reference-transaction",
}

// gitConfigParam formats one key=value entry for GIT_CONFIG_PARAMETERS using
// git's sq_dequote_to_argv single-quote rules.
func gitConfigParam(key, value string) string {
	escaped := strings.ReplaceAll(value, "'", `'\''`)
	return "'" + key + "=" + escaped + "'"
}

// ensureManagedHooksDir materializes (and caches per process) a directory
// containing executable pre-commit, pre-push, and reference-transaction hook
// scripts that invoke `manvi git-hook <name> "$@"`.
func ensureManagedHooksDir() (string, error) {
	bin := os.Getenv(envHookBinary)
	if bin != "" {
		if !filepath.IsAbs(bin) {
			return "", fmt.Errorf("%s must be an absolute path: %q", envHookBinary, bin)
		}
		bin = filepath.Clean(bin)
	} else {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolving hook helper executable: %w", err)
		}
		bin = filepath.Clean(exe)
	}

	managedHooksMu.Lock()
	defer managedHooksMu.Unlock()

	if managedHooksDir != "" && managedHooksBin == bin && hooksDirIntact(managedHooksDir) {
		return managedHooksDir, nil
	}

	dir, err := os.MkdirTemp("", "manvi-git-hooks-*")
	if err != nil {
		return "", fmt.Errorf("creating managed hooks directory: %w", err)
	}
	if err := writeManagedHookScripts(dir, bin); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	managedHooksDir = dir
	managedHooksBin = bin
	return dir, nil
}

func hooksDirIntact(dir string) bool {
	for _, name := range managedHookNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

func writeManagedHookScripts(dir, bin string) error {
	escapedBin := strings.ReplaceAll(bin, "'", `'\''`)
	for _, name := range managedHookNames {
		script := fmt.Sprintf("#!/bin/sh\nexec env %s=1 '%s' git-hook %s \"$@\"\n",
			envHookHelper, escapedBin, name)
		path := filepath.Join(dir, name)
		// #nosec G306 -- git hooks must be executable by the owner.
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			return fmt.Errorf("writing managed %s hook: %w", name, err)
		}
	}
	return nil
}

// runGitHookIfAsked dispatches `manvi git-hook <name> [args...]` when the test
// binary is invoked as a managed git hook helper from TestMain.
func runGitHookIfAsked() (int, bool) {
	if os.Getenv(envHookHelper) != "1" {
		return 0, false
	}
	if len(os.Args) < 3 || os.Args[1] != "git-hook" {
		return 0, false
	}
	err := RunGitHook(context.Background(), os.Args[2], "", os.Args[3:], os.Stdin, os.Stdout, os.Stderr)
	if err != nil {
		var exitErr *hookExitError
		if errors.As(err, &exitErr) {
			return exitErr.code, true
		}
		_, _ = fmt.Fprintf(os.Stderr, "manvi git-hook %s: %v\n", os.Args[2], err)
		return 1, true
	}
	return 0, true
}

// hookExitError carries a non-zero exit code from a chained repository hook
// whose stderr has already been forwarded.
type hookExitError struct {
	hook string
	code int
}

func (e *hookExitError) Error() string {
	return fmt.Sprintf("chained %s hook exited with status %d", e.hook, e.code)
}

// RunGitHook executes one managed git hook (pre-commit, pre-push, or
// reference-transaction) for repoRoot (resolved from cwd / GIT_DIR when empty).
// After secret scanning succeeds, it chains to any existing repository hook,
// replaying stdin and args and propagating its exit status.
func RunGitHook(ctx context.Context, hookName, repoRoot string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	switch hookName {
	case "pre-commit", "pre-push", "reference-transaction":
	default:
		return fmt.Errorf("unknown git hook %q", hookName)
	}

	var stdinBytes []byte
	if stdin != nil {
		limited := io.LimitReader(stdin, maxHookStdinBytes+1)
		data, err := io.ReadAll(limited)
		if err != nil {
			return fmt.Errorf("reading %s hook stdin: %w", hookName, err)
		}
		if len(data) > maxHookStdinBytes {
			return fmt.Errorf("%s hook stdin exceeded %d bytes", hookName, maxHookStdinBytes)
		}
		stdinBytes = data
	}

	resolvedRoot, gitDir, isBare, err := resolveHookRepo(ctx, repoRoot)
	if err != nil {
		return fmt.Errorf("resolving repository for %s hook: %w", hookName, err)
	}

	// Only normalize relative GIT_DIR / GIT_INDEX_FILE in process env when
	// invoked as a standalone hook process (repoRoot == "").
	if repoRoot == "" {
		normalizeHookGitEnv(gitDir)
	}

	if !isBare {
		reg := &Registry{deps: Deps{Root: resolvedRoot}}
		switch hookName {
		case "pre-commit":
			if err := reg.runPreCommitHook(ctx); err != nil {
				return err
			}
		case "pre-push":
			if err := reg.runPrePushHook(ctx, stdinBytes); err != nil {
				return err
			}
		case "reference-transaction":
			state := ""
			if len(args) > 0 {
				state = args[0]
			}
			if state == "prepared" {
				if err := reg.runRefTransactionHook(ctx, stdinBytes); err != nil {
					return err
				}
			}
		}
	}

	return chainExistingHook(ctx, hookName, resolvedRoot, gitDir, args, stdinBytes, stdout, stderr)
}

func normalizeHookGitEnv(absGitDir string) {
	if raw := os.Getenv("GIT_DIR"); raw != "" && !filepath.IsAbs(raw) && absGitDir != "" {
		_ = os.Setenv("GIT_DIR", absGitDir)
	}
	if raw := os.Getenv("GIT_INDEX_FILE"); raw != "" && !filepath.IsAbs(raw) {
		if abs, err := filepath.Abs(raw); err == nil {
			_ = os.Setenv("GIT_INDEX_FILE", abs)
		}
	}
}

func resolveHookRepo(ctx context.Context, explicitRoot string) (repoRoot, gitDir string, isBare bool, err error) {
	probeDir := explicitRoot
	if probeDir == "" {
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			return "", "", false, cwdErr
		}
		probeDir = cwd
	}

	gdOut, err := runGit(ctx, probeDir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", "", false, err
	}
	gitDir = strings.TrimSpace(gdOut)

	if explicitRoot != "" {
		return explicitRoot, gitDir, false, nil
	}

	if bareOut, bareErr := runGit(ctx, probeDir, "rev-parse", "--is-bare-repository"); bareErr == nil {
		if strings.TrimSpace(bareOut) == "true" {
			return gitDir, gitDir, true, nil
		}
	}

	if topOut, topErr := runGit(ctx, probeDir, "rev-parse", "--show-toplevel"); topErr == nil {
		if top := strings.TrimSpace(topOut); top != "" {
			return top, gitDir, false, nil
		}
	}

	if wt := os.Getenv("GIT_WORK_TREE"); wt != "" {
		if abs, absErr := filepath.Abs(wt); absErr == nil {
			return abs, gitDir, false, nil
		}
		return wt, gitDir, false, nil
	}

	// Inside .git (e.g. reference-transaction): derive worktree root from gitDir.
	if filepath.Base(gitDir) == ".git" {
		return filepath.Dir(gitDir), gitDir, false, nil
	}
	if raw, readErr := os.ReadFile(filepath.Join(gitDir, "gitdir")); readErr == nil { // #nosec G304 -- gitDir came from git rev-parse
		if dotGit := strings.TrimSpace(string(raw)); dotGit != "" {
			if !filepath.IsAbs(dotGit) {
				dotGit = filepath.Join(gitDir, dotGit)
			}
			return filepath.Dir(dotGit), gitDir, false, nil
		}
	}
	return "", "", false, errors.New("could not determine repository working tree")
}

func (r *Registry) runPreCommitHook(ctx context.Context) error {
	refusal, _, _ := r.checkStagedForCommit(ctx)
	if refusal == nil {
		return nil
	}
	if refusal.Rule != "" {
		return fmt.Errorf("blocked (%s): %s", refusal.Rule, refusal.Text)
	}
	return fmt.Errorf("blocked: %s", refusal.Text)
}

func (r *Registry) runPrePushHook(ctx context.Context, stdinBytes []byte) error {
	lines := strings.Split(string(stdinBytes), "\n")
	seen := map[string]bool{}
	var commits []string

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			return fmt.Errorf("unreadable pre-push ref update line: %q", line)
		}
		localOID := fields[1]
		remoteOID := fields[3]
		if isZeroOID(localOID) {
			continue
		}

		var revArgs []string
		if !isZeroOID(remoteOID) && r.commitExists(ctx, remoteOID) {
			revArgs = []string{"rev-list", fmt.Sprintf("--max-count=%d", maxHookCommits+1), remoteOID + ".." + localOID}
		} else {
			revArgs = []string{"rev-list", fmt.Sprintf("--max-count=%d", maxHookCommits+1), localOID, "--not", "--remotes"}
		}
		out, err := runGit(ctx, r.deps.Root, revArgs...)
		if err != nil {
			return fmt.Errorf("listing commits to push: %w", err)
		}
		for _, sha := range strings.Fields(out) {
			if !seen[sha] {
				seen[sha] = true
				commits = append(commits, sha)
				if len(commits) > maxHookCommits {
					return fmt.Errorf("blocked (ref.unscanned): push introduces more than %d commits to scan", maxHookCommits)
				}
			}
		}
	}

	if len(commits) == 0 {
		return nil
	}
	return r.scanCommitsForSecrets(ctx, commits)
}

func (r *Registry) runRefTransactionHook(ctx context.Context, stdinBytes []byte) error {
	lines := strings.Split(string(stdinBytes), "\n")
	candidateOIDs := map[string]bool{}
	var orderedOIDs []string

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		oldOID, newOID, refName := fields[0], fields[1], fields[2]
		if newOID == oldOID || isZeroOID(newOID) {
			continue
		}
		if strings.HasPrefix(refName, "refs/remotes/") {
			continue
		}
		if !isHexOID(newOID) {
			continue
		}
		if !candidateOIDs[newOID] {
			candidateOIDs[newOID] = true
			orderedOIDs = append(orderedOIDs, newOID)
		}
	}
	if len(orderedOIDs) == 0 {
		return nil
	}

	born, err := headExists(ctx, r.deps.Root)
	if err != nil {
		return fmt.Errorf("checking HEAD in reference-transaction: %w", err)
	}

	seen := map[string]bool{}
	var commits []string
	for _, oid := range orderedOIDs {
		peeled, err := runGit(ctx, r.deps.Root, "rev-parse", "--verify", "--quiet", oid+"^{commit}")
		if err != nil {
			// Not a commit (e.g., tag pointing to a blob/tree): skip.
			continue
		}
		commitOID := strings.TrimSpace(peeled)
		if commitOID == "" {
			continue
		}
		revArgs := []string{"rev-list", fmt.Sprintf("--max-count=%d", maxHookCommits+1), commitOID, "--not", "--all"}
		if born {
			revArgs = append(revArgs, "HEAD")
		}
		out, err := runGit(ctx, r.deps.Root, revArgs...)
		if err != nil {
			return fmt.Errorf("listing new commits in reference-transaction: %w", err)
		}
		for _, sha := range strings.Fields(out) {
			if !seen[sha] {
				seen[sha] = true
				commits = append(commits, sha)
				if len(commits) > maxHookCommits {
					return fmt.Errorf("blocked (ref.unscanned): reference transaction introduces more than %d commits to scan", maxHookCommits)
				}
			}
		}
	}

	if len(commits) == 0 {
		return nil
	}
	return r.scanCommitsForSecrets(ctx, commits)
}

func (r *Registry) commitExists(ctx context.Context, oid string) bool {
	_, err := runGit(ctx, r.deps.Root, "cat-file", "-e", oid+"^{commit}")
	return err == nil
}

func isZeroOID(oid string) bool {
	return len(oid) >= 40 && strings.Trim(oid, "0") == ""
}

func isHexOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (r *Registry) scanCommitsForSecrets(ctx context.Context, commits []string) error {
	set, err := r.collectSecretFiles(ctx)
	if err != nil {
		return fmt.Errorf("collecting secret files: %w", err)
	}
	empty, err := r.emptyTree(ctx)
	if err != nil {
		return fmt.Errorf("computing empty tree: %w", err)
	}

	var findings []string
	for _, commit := range commits {
		parentsOut, err := runGit(ctx, r.deps.Root, "rev-list", "--parents", "-n", "1", commit)
		if err != nil {
			return fmt.Errorf("reading parents of commit %s: %w", commit, err)
		}
		fields := strings.Fields(parentsOut)
		var bases []string
		if len(fields) > 1 {
			bases = fields[1:]
		} else {
			bases = []string{empty}
		}

		leakedByPath := map[string]map[string]bool{}
		addLeak := func(path, reason string) {
			if leakedByPath[path] == nil {
				leakedByPath[path] = map[string]bool{}
			}
			leakedByPath[path][reason] = true
		}

		for _, base := range bases {
			changedRaw, err := runGit(ctx, r.deps.Root, "diff", "--name-only", "-z", "--no-renames", base, commit)
			if err != nil {
				return fmt.Errorf("listing changed files in commit %s: %w", commit, err)
			}
			var changed []string
			for _, p := range strings.Split(changedRaw, "\x00") {
				if p != "" {
					changed = append(changed, p)
				}
			}
			secretHits, err := secretPaths(r.matcher(), changed)
			if err != nil {
				return fmt.Errorf("checking secret paths in commit %s: %w", commit, err)
			}
			for _, p := range secretHits {
				addLeak(p, "matches secret-path pattern")
			}

			contentLeaks, _, err := r.treeContentLeaksWith(ctx, set, base, commit)
			if err != nil {
				return fmt.Errorf("scanning content of commit %s: %w", commit, err)
			}
			for _, leak := range contentLeaks {
				for _, reason := range leak.Reason {
					addLeak(leak.Path, reason)
				}
			}
		}

		if len(leakedByPath) > 0 {
			paths := make([]string, 0, len(leakedByPath))
			for p := range leakedByPath {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			var parts []string
			for _, p := range paths {
				reasons := make([]string, 0, len(leakedByPath[p]))
				for reason := range leakedByPath[p] {
					reasons = append(reasons, reason)
				}
				sort.Strings(reasons)
				parts = append(parts, fmt.Sprintf("%s (%s)", p, strings.Join(reasons, "; ")))
			}
			short := commit
			if len(short) > 12 {
				short = short[:12]
			}
			findings = append(findings, fmt.Sprintf("commit %s: %s", short, strings.Join(parts, ", ")))
		}
	}

	if len(findings) > 0 {
		return fmt.Errorf("blocked (%s): secret material detected in %s", policy.RuleSecretPath, strings.Join(findings, "; "))
	}
	return nil
}

// chainExistingHook runs any repository-configured hook for hookName after our
// managed secret scan succeeds, replaying stdin and args and propagating exit
// status.
func chainExistingHook(ctx context.Context, hookName, repoRoot, gitDir string, args []string, stdinBytes []byte, stdout, stderr io.Writer) error {
	candidate := resolveExistingHookPath(ctx, hookName, repoRoot, gitDir)
	if candidate == "" {
		return nil
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return nil
	}

	// Never recurse into our own managed hooks directory.
	managedHooksMu.Lock()
	mDir := managedHooksDir
	managedHooksMu.Unlock()
	if mDir != "" && sameHookPath(filepath.Dir(candidate), mDir) {
		return nil
	}
	// Also guard when invoked in a fresh child process where managedHooksDir is
	// unset: compare against the currently executing hook script's directory.
	if currentHooksDir := managedHooksDirFromEnv(); currentHooksDir != "" && sameHookPath(filepath.Dir(candidate), currentHooksDir) {
		return nil
	}

	// #nosec G204 -- chaining to the repository's own configured git hook after secret scanning.
	cmd := exec.CommandContext(ctx, candidate, args...)
	cmd.Stdin = bytes.NewReader(stdinBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = filteredEnvForChainedHook()
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return &hookExitError{hook: hookName, code: exitErr.ExitCode()}
		}
		return fmt.Errorf("running chained %s hook %s: %w", hookName, candidate, err)
	}
	return nil
}

func resolveExistingHookPath(ctx context.Context, hookName, repoRoot, gitDir string) string {
	// Check local repo config first (git config --local reads .git/config only,
	// unaffected by GIT_CONFIG_PARAMETERS or -c core.hooksPath=/dev/null).
	probeDir := repoRoot
	if probeDir == "" {
		probeDir = gitDir
	}
	if out, err := runGit(ctx, probeDir, "config", "--local", "--get", "core.hooksPath"); err == nil {
		if configured := strings.TrimSpace(out); configured != "" {
			if !filepath.IsAbs(configured) {
				configured = filepath.Join(probeDir, configured)
			}
			return filepath.Join(configured, hookName)
		}
	}
	if gitDir == "" {
		return ""
	}
	return filepath.Join(gitDir, "hooks", hookName)
}

func managedHooksDirFromEnv() string {
	params := os.Getenv("GIT_CONFIG_PARAMETERS")
	const prefix = "'core.hooksPath="
	idx := strings.Index(params, prefix)
	if idx < 0 {
		return ""
	}
	rest := params[idx+len(prefix):]
	// Unescape git's '\'' single-quote escaping until the closing unescaped '.
	var b strings.Builder
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\'' {
			if strings.HasPrefix(rest[i:], `'\''`) {
				b.WriteByte('\'')
				i += 3
				continue
			}
			break
		}
		b.WriteByte(rest[i])
	}
	return b.String()
}

func sameHookPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ea, errA := filepath.EvalSymlinks(ca)
	eb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ea == eb
}

func runGitStdin(ctx context.Context, root, in string, args ...string) (string, error) {
	spec := gitSpec(root, "", args)
	spec.stdin = strings.NewReader(in)
	spec.stdoutLimit = maxGitCaptureBytes
	res := runProc(ctx, spec)
	if res.timedOut {
		return "", fmt.Errorf("git %s: timed out", strings.Join(args, " "))
	}
	if res.stdoutNote != "" {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), res.stdoutNote)
	}
	if res.err != nil {
		msg := strings.TrimSpace(string(res.stderr))
		if len(msg) > gitStderrPreview {
			msg = msg[:gitStderrPreview] + "…"
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), res.err, msg)
	}
	return string(res.stdout), nil
}

func filteredEnvForChainedHook() []string {
	base := childenv.Git()
	out := make([]string, 0, len(base))
	for _, kv := range base {
		if strings.HasPrefix(kv, envHookHelper+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
