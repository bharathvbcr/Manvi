package prreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/gitrev"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

const subprocessWaitDelay = 5 * time.Second

// subprocessEnvAllowlist names the only host environment variables forwarded to
// untrusted git/analysis child processes. Host secrets (GitHub App keys,
// webhook secrets, relay tokens, AWS Bedrock credentials) are strictly excluded.
var subprocessEnvAllowlist = []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TZ"}

// AllowlistedSubprocessEnv constructs a strict minimal environment for child
// processes that inspect untrusted repository checkouts.
func AllowlistedSubprocessEnv(homeDir, tmpDir string) []string {
	env := []string{
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
	}
	for _, key := range subprocessEnvAllowlist {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func isAllowedCloneURL(raw string) bool {
	if strings.HasPrefix(raw, "https://") {
		return true
	}
	rest, ok := strings.CutPrefix(raw, "http://")
	if !ok {
		return false
	}
	host := strings.SplitN(rest, "/", 2)[0]
	return host == "127.0.0.1" || strings.HasPrefix(host, "127.0.0.1:") ||
		host == "localhost" || strings.HasPrefix(host, "localhost:") ||
		host == "[::1]" || strings.HasPrefix(host, "[::1]:")
}

func resolveTrustedBinary(root, candidate string) (string, error) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", errors.New("empty binary path")
	}
	var resolved string
	var err error
	if !strings.ContainsAny(candidate, `/\`) {
		resolved, err = exec.LookPath(candidate)
		if err != nil {
			return "", fmt.Errorf("resolve binary %q on PATH: %w", candidate, err)
		}
	} else {
		resolved, err = filepath.Abs(candidate)
		if err != nil {
			return "", fmt.Errorf("resolve absolute binary path %q: %w", candidate, err)
		}
	}
	resolvedBin, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", fmt.Errorf("canonicalize binary path %q: %w", candidate, err)
	}
	info, err := os.Stat(resolvedBin)
	if err != nil {
		return "", fmt.Errorf("stat binary %q: %w", candidate, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("binary path %q is a directory", candidate)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("canonicalize repository root %q: %w", root, err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedBin)
	if err != nil {
		return "", fmt.Errorf("verify binary %q is outside repository checkout: %w", candidate, err)
	}
	if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return "", fmt.Errorf("refusing binary %q inside untrusted repository checkout", candidate)
	}
	return resolvedBin, nil
}

func runTrustedBinary(ctx context.Context, repoDir, rawBin string, env []string, args ...string) ([]byte, error) {
	bin, err := resolveTrustedBinary(repoDir, rawBin)
	if err != nil {
		return nil, err
	}
	// nosemgrep: go.lang.security.audit.dangerous-exec-command
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- bin is canonicalized by resolveTrustedBinary as an operator-configured executable outside the untrusted checkout
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = subprocessWaitDelay
	cmd.Dir = repoDir
	cmd.Env = env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err, timedOut := proc.RunBounded(ctx, cmd.Run)
	if timedOut {
		return nil, fmt.Errorf("%s timed out", filepath.Base(bin))
	}
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func runHardenedGit(ctx context.Context, repoDir string, env []string, args ...string) (string, error) {
	hardened := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "protocol.file.allow=never",
		"-c", "submodule.recurse=false",
	}, args...)
	cmd := exec.CommandContext(ctx, "git", hardened...)
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = subprocessWaitDelay
	cmd.Dir = repoDir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err, timedOut := proc.RunBounded(ctx, cmd.Run)
	if timedOut {
		return "", fmt.Errorf("git %s timed out", args[0])
	}
	if err != nil {
		return "", fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

type isolatedCheckout struct {
	workDir string
	repoDir string
	baseEnv []string
	gitEnv  []string
}

func (c *isolatedCheckout) cleanup() {
	if c != nil && c.workDir != "" {
		_ = os.RemoveAll(c.workDir)
	}
}

// prepareIsolatedCheckout fetches baseSHA, headSHA (and optionally prevHeadSHA)
// into a fresh ephemeral directory with strict allowlisted env, purges the
// installation token and askpass script BEFORE checking out untrusted files,
// and verifies rev-parse HEAD == headSHA.
func prepareIsolatedCheckout(ctx context.Context, cloneURL, installToken, baseSHA, headSHA, prevHeadSHA string) (*isolatedCheckout, error) {
	if !gitrev.IsSHA40(baseSHA) || !gitrev.IsSHA40(headSHA) {
		return nil, errors.New("invalid base or head commit SHA")
	}
	cloneURL = strings.TrimSpace(cloneURL)
	if !isAllowedCloneURL(cloneURL) {
		return nil, errors.New("refusing non-HTTPS repository clone URL")
	}

	workDir, err := os.MkdirTemp("", "manvi-pr-review-*")
	if err != nil {
		return nil, fmt.Errorf("create ephemeral workdir: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(workDir)
		}
	}()

	repoDir := filepath.Join(workDir, "repo")
	homeDir := filepath.Join(workDir, "home")
	tmpSubDir := filepath.Join(workDir, "tmp")
	for _, d := range []string{repoDir, homeDir, tmpSubDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}

	baseEnv := AllowlistedSubprocessEnv(homeDir, tmpSubDir)
	noAuthGitEnv := append(append([]string(nil), baseEnv...),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
	fetchEnv := append([]string(nil), noAuthGitEnv...)

	var askpassPath, tokenPath string
	if strings.TrimSpace(installToken) != "" {
		askpassPath = filepath.Join(workDir, "askpass.sh")
		tokenPath = filepath.Join(workDir, "token")
		if err := os.WriteFile(tokenPath, []byte(installToken), 0o600); err != nil {
			return nil, err
		}
		script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  *Username*) printf 'x-access-token\\n' ;;\n  *) cat %q ;;\nesac\n", tokenPath)
		if err := os.WriteFile(askpassPath, []byte(script), 0o700); err != nil {
			_ = os.Remove(tokenPath)
			return nil, err
		}
		fetchEnv = append(fetchEnv, "GIT_ASKPASS="+askpassPath)
	}
	purgeAuth := func() {
		if tokenPath != "" {
			_ = os.Remove(tokenPath)
			tokenPath = ""
		}
		if askpassPath != "" {
			_ = os.Remove(askpassPath)
			askpassPath = ""
		}
	}
	defer purgeAuth()

	if _, err := runHardenedGit(ctx, repoDir, fetchEnv, "init", "--quiet"); err != nil {
		return nil, err
	}
	if _, err := runHardenedGit(ctx, repoDir, fetchEnv, "remote", "add", "origin", cloneURL); err != nil {
		return nil, err
	}

	fetchRefs := []string{"fetch", "--no-tags", "--depth=1", "origin", baseSHA, headSHA}
	if gitrev.IsSHA40(prevHeadSHA) && prevHeadSHA != headSHA && prevHeadSHA != baseSHA {
		fetchRefs = append(fetchRefs, prevHeadSHA)
	}
	if _, err := runHardenedGit(ctx, repoDir, fetchEnv, fetchRefs...); err != nil {
		// If prevHeadSHA was garbage-collected or unreachable on force-push, retry with base+head only.
		if len(fetchRefs) > 6 {
			if _, err2 := runHardenedGit(ctx, repoDir, fetchEnv, "fetch", "--no-tags", "--depth=1", "origin", baseSHA, headSHA); err2 != nil {
				return nil, err2
			}
		} else {
			return nil, err
		}
	}

	// SECURITY INVARIANT: destroy installation token and askpass script BEFORE
	// checking out untrusted repository files.
	purgeAuth()

	if _, err := runHardenedGit(ctx, repoDir, noAuthGitEnv, "checkout", "--detach", "--force", headSHA); err != nil {
		return nil, err
	}
	actualHead, err := runHardenedGit(ctx, repoDir, noAuthGitEnv, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if actualHead != headSHA {
		return nil, fmt.Errorf("checkout HEAD mismatch: got %s, expected %s", actualHead, headSHA)
	}

	ok = true
	return &isolatedCheckout{
		workDir: workDir,
		repoDir: repoDir,
		baseEnv: baseEnv,
		gitEnv:  noAuthGitEnv,
	}, nil
}
