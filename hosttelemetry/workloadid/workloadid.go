// Package workloadid provides canonical workload deduplication keys, SHA-256
// digests, and read-only clean git checkout inspection shared across Manvi and
// forge-sched so both tools always agree on workload identity.
package workloadid

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Spec describes the workload fields that determine whether two runs represent
// the same execution for deduplication.
type Spec struct {
	Repo      string            `json:"repo,omitempty"`
	SHA       string            `json:"sha,omitempty"`
	RunAs     string            `json:"run_as,omitempty"`
	Workdir   string            `json:"workdir,omitempty"`
	Subdir    string            `json:"subdir,omitempty"`
	Siblings  map[string]string `json:"siblings,omitempty"`
	Postgres  bool              `json:"postgres,omitempty"`
	Shell     string            `json:"shell,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Artifacts []string          `json:"artifacts,omitempty"`
}

// Identity is the resolved workload identity attached to MacBroker leases and
// offload records.
type Identity struct {
	Repo      string `json:"repo,omitempty"`
	SHA       string `json:"sha,omitempty"`
	Subdir    string `json:"subdir,omitempty"`
	DedupeKey string `json:"dedupe_key,omitempty"`
}

// DedupeKey returns the canonical serialization of s used for deduplication.
//
// Byte layout (must remain backward-compatible across Manvi and forge-sched):
//
//	Repo \x1f SHA \x1f RunAs \x1f Workdir \x1f Subdir \x1f Siblings \x1f Postgres \x1f Shell \x1f Argv \x1f Env [\x1f Artifacts]
//
// where Env and Siblings are sorted "k=v" entries joined by \x00, Argv is
// joined by \x00, Postgres is "pg" or "nopg", and Artifacts (sorted and
// deduplicated, joined by \x00) is appended only when non-empty.
func (s Spec) DedupeKey() string {
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+s.Env[k])
	}

	sibKeys := make([]string, 0, len(s.Siblings))
	for k := range s.Siblings {
		sibKeys = append(sibKeys, k)
	}
	slices.Sort(sibKeys)
	sibs := make([]string, 0, len(sibKeys))
	for _, k := range sibKeys {
		sibs = append(sibs, k+"="+s.Siblings[k])
	}

	artifacts := append([]string(nil), s.Artifacts...)
	slices.Sort(artifacts)
	artifacts = slices.Compact(artifacts)

	pg := "nopg"
	if s.Postgres {
		pg = "pg"
	}

	key := []string{
		s.Repo,
		s.SHA,
		s.RunAs,
		s.Workdir,
		s.Subdir,
		strings.Join(sibs, "\x00"),
		pg,
		s.Shell,
		strings.Join(s.Argv, "\x00"),
		strings.Join(env, "\x00"),
	}
	if len(artifacts) > 0 {
		// Only when set, so clients and schedulers of different versions agree on every other key.
		key = append(key, strings.Join(artifacts, "\x00"))
	}
	return strings.Join(key, "\x1f")
}

// Digest returns the lowercase hex-encoded SHA-256 digest of s.DedupeKey().
func (s Spec) Digest() string {
	sum := sha256.Sum256([]byte(s.DedupeKey()))
	return hex.EncodeToString(sum[:])
}

// WorkloadDigest computes the normalized, secret-safe SHA-256 hex digest for
// the workload described by s. It lowercases and trims SHA and Siblings values
// and trims a trailing "/" from Subdir. It returns "" when Repo, SHA, or the
// command (both Shell and Argv) is missing.
func (s Spec) WorkloadDigest() string {
	s.SHA = strings.ToLower(strings.TrimSpace(s.SHA))
	s.Subdir = strings.TrimSuffix(s.Subdir, "/")
	if s.Repo == "" || s.SHA == "" || (s.Shell == "" && len(s.Argv) == 0) {
		return ""
	}
	if len(s.Siblings) > 0 {
		sibs := make(map[string]string, len(s.Siblings))
		for k, v := range s.Siblings {
			sibs[k] = strings.ToLower(strings.TrimSpace(v))
		}
		s.Siblings = sibs
	}
	return s.Digest()
}

// GitRunner runs one read-only git command in dir and returns its stdout with
// surrounding white space trimmed. A non-zero exit or a truncated output is an
// error.
type GitRunner func(ctx context.Context, dir string, args ...string) (string, error)

// RepoNameFromDir resolves the repository directory name even from a linked
// git worktree, without mutating the repository.
func RepoNameFromDir(ctx context.Context, dir string) (repoName, repoRoot string, err error) {
	return repoNameFromDir(ctx, dir, gitOut)
}

func repoNameFromDir(ctx context.Context, dir string, git GitRunner) (repoName, repoRoot string, err error) {
	if strings.TrimSpace(dir) == "" {
		return "", "", fmt.Errorf("empty directory")
	}
	common, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", fmt.Errorf("not a git repository (%s): %w", dir, err)
	}
	top, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	return filepath.Base(filepath.Dir(common)), top, nil
}

// CleanGitCheckout returns the lowercase HEAD commit SHA and repo-relative
// subdirectory (without a trailing "/") when dir is inside a clean git
// working tree, or ("", "") when the tree is dirty or dir is not a git
// checkout. It never mutates the repository or creates git objects.
func CleanGitCheckout(ctx context.Context, dir string) (sha, subdir string) {
	return cleanGitCheckout(ctx, dir, gitOut)
}

func cleanGitCheckout(ctx context.Context, dir string, git GitRunner) (sha, subdir string) {
	if strings.TrimSpace(dir) == "" {
		return "", ""
	}
	status, err := git(ctx, dir, "status", "--porcelain")
	if err != nil || strings.TrimSpace(status) != "" {
		return "", ""
	}
	sha, err = git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", ""
	}
	if prefix, err := git(ctx, dir, "rev-parse", "--show-prefix"); err == nil {
		subdir = strings.TrimSuffix(prefix, "/")
	}
	return strings.ToLower(strings.TrimSpace(sha)), subdir
}

// InspectLocalShell resolves the workload identity for a local shell command
// running in dir without mutating the repository. On a clean git checkout it
// populates Repo, SHA, Subdir, and DedupeKey; on a dirty git checkout it
// populates Repo and leaves SHA, Subdir, and DedupeKey empty.
//
// It runs the first git on PATH with this process's environment, which any
// program the repository's configuration names can then read. A caller that
// holds credentials uses InspectLocalShellWith.
func InspectLocalShell(ctx context.Context, dir, shell string) Identity {
	return InspectLocalShellWith(ctx, dir, shell, gitOut)
}

// InspectLocalShellWith is InspectLocalShell with every git command run by git,
// which decides the program and its environment. That environment should set
// GIT_OPTIONAL_LOCKS=0 (or git should add --no-optional-locks), so that status
// does not rewrite the index.
func InspectLocalShellWith(ctx context.Context, dir, shell string, git GitRunner) Identity {
	repo, _, err := repoNameFromDir(ctx, dir, git)
	if err != nil || repo == "" {
		return Identity{}
	}
	sha, subdir := cleanGitCheckout(ctx, dir, git)
	dedupeKey := Spec{
		Repo:   repo,
		SHA:    sha,
		Subdir: subdir,
		Shell:  shell,
	}.WorkloadDigest()
	return Identity{
		Repo:      repo,
		SHA:       sha,
		Subdir:    subdir,
		DedupeKey: dedupeKey,
	}
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	env, cleanPATH := envWithCleanPATH(runtime.GOOS, os.Environ(), os.Getenv("WAYLODE_LEASE_BIN"), os.Getenv("GITPULSE_LEASE_BIN"))
	gitBin := lookPathIn(runtime.GOOS, "git", cleanPATH)
	if gitBin == "" {
		return "", errGitNotFound
	}
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = dir
	cmd.Env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0", // status must not rewrite the index
		"LANG=C",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0="+os.DevNull,
		"GIT_CONFIG_KEY_1=core.fsmonitor",
		"GIT_CONFIG_VALUE_1=false",
	)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func stripLeaseShimDirs(goos, pathVal string, shimDirs ...string) string {
	samePath := func(a, b string) bool {
		return a == b || goos == "windows" && strings.EqualFold(a, b)
	}
	var exclude []string
	for _, raw := range shimDirs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		clean := filepath.Clean(raw)
		exclude = append(exclude, clean)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != clean {
			exclude = append(exclude, filepath.Clean(resolved))
		}
	}
	if len(exclude) == 0 || pathVal == "" {
		return pathVal
	}
	matchesExcluded := func(entry string) bool {
		if entry == "" {
			return false
		}
		clean := filepath.Clean(entry)
		for _, ex := range exclude {
			if samePath(clean, ex) {
				return true
			}
		}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = filepath.Clean(resolved)
			for _, ex := range exclude {
				if samePath(resolved, ex) {
					return true
				}
			}
		}
		return false
	}
	var kept []string
	for _, entry := range filepath.SplitList(pathVal) {
		if matchesExcluded(entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

// errGitNotFound is returned instead of running a bare "git": os/exec would look
// that up on this process's own PATH, which still has the lease shims on it.
var errGitNotFound = errors.New("git was not found on PATH outside the lease shim directories")

// lookPathIn finds file in the absolute directories of pathVal, or returns "".
// Windows has no execute bit and names programs by extension. Only .exe is
// accepted there: a batch file would hand the arguments to cmd.exe.
func lookPathIn(goos, file, pathVal string) string {
	if goos == "windows" {
		file += ".exe"
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if !filepath.IsAbs(dir) {
			continue
		}
		cand := filepath.Join(dir, file)
		info, err := os.Stat(cand)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if goos == "windows" || info.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

// envWithCleanPATH returns baseEnv with the shim directories taken off PATH, and
// that PATH. Windows usually spells the variable "Path" and ignores its case.
func envWithCleanPATH(goos string, baseEnv []string, shimDirs ...string) ([]string, string) {
	isPATH := func(kv string) (string, bool) {
		name, val, ok := strings.Cut(kv, "=")
		return val, ok && (name == "PATH" || goos == "windows" && strings.EqualFold(name, "PATH"))
	}
	cleanPATH, found := "", false
	out := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		val, ok := isPATH(kv)
		if !ok {
			out = append(out, kv)
			continue
		}
		if !found {
			cleanPATH, found = stripLeaseShimDirs(goos, val, shimDirs...), true
			out = append(out, "PATH="+cleanPATH)
		}
	}
	return out, cleanPATH
}
