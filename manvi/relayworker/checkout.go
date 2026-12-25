package relayworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/repocache"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	// DefaultCloneBaseURL is the unauthenticated public HTTPS git host used
	// when no local read-only mirror root is configured.
	DefaultCloneBaseURL = "https://github.com"

	// DefaultInitialFetchDepth is large enough to resolve merge-base in one
	// shallow fetch for typical PRs without cloning full repository history.
	DefaultInitialFetchDepth = 50
	// DefaultMaxFetchDepth bounds cumulative shallow history fetched across
	// deepen retries.
	DefaultMaxFetchDepth = 2000
	// DefaultMaxDeepenAttempts bounds how many --deepen retries are attempted
	// when resolving merge-base.
	DefaultMaxDeepenAttempts = 8
)

// CheckoutConfig configures the worker's credential-isolated ephemeral git
// checkout preparer.
type CheckoutConfig struct {
	// MirrorRoot is an optional pre-mounted read-only directory containing
	// per-repository mirrors at <MirrorRoot>/<owner>/<repo>.git,
	// <MirrorRoot>/<owner>/<repo>, or <MirrorRoot>/<owner>/<repo>/mirror.git.
	MirrorRoot string
	// CloneBaseURL is an optional unauthenticated read-only remote base URL
	// (must be https:// or loopback http:// in tests). When both MirrorRoot and
	// CloneBaseURL are empty, DefaultCloneBaseURL is used.
	CloneBaseURL string
	// RepoCacheURL is an optional base URL for `devcouncil-repocache`
	// (must be https:// or loopback http:// in tests, without embedded
	// credentials). Required whenever a claimed job carries a
	// `checkout_lease_token`.
	RepoCacheURL string
	// RepoCacheRedeemPath overrides `repocache.DefaultRedeemPath` when non-empty.
	RepoCacheRedeemPath string
	// RepoCacheWorkerSecret is the HMAC secret shared with `devcouncil-repocache`
	// for authenticating `/v1/repo-cache/redeem` requests.
	RepoCacheWorkerSecret string
	// RepoCacheHTTPClient optionally overrides the HTTP client used to redeem
	// checkout leases.
	RepoCacheHTTPClient *http.Client
	// RepoCacheNow optionally overrides the clock used for HMAC timestamps.
	RepoCacheNow func() time.Time
	// RepoCacheDevMapVersion optionally requests a matching BaseSHA DevMap
	// snapshot when redeeming a checkout lease.
	RepoCacheDevMapVersion string
	// RepoCacheSchemaVersion optionally requests a matching BaseSHA DevMap
	// snapshot schema version when redeeming a checkout lease.
	RepoCacheSchemaVersion int
	// TempDir is an optional parent directory for ephemeral checkouts.
	// Defaults to os.TempDir().
	TempDir string
	// InitialFetchDepth overrides DefaultInitialFetchDepth when > 0.
	InitialFetchDepth int
	// MaxFetchDepth overrides DefaultMaxFetchDepth when > 0.
	MaxFetchDepth int
	// MaxDeepenAttempts overrides DefaultMaxDeepenAttempts when > 0.
	MaxDeepenAttempts int
}

// NewCheckoutPreparer returns a CheckoutPreparer that creates an ephemeral
// read-only git checkout at job.HeadSHA with job.BaseSHA reachable. When
// `job.CheckoutLeaseToken` is present, it redeems a read-only checkout archive
// from `devcouncil-repocache` fail-closed (never falling back to MirrorRoot or
// unauthenticated CloneBaseURL). Otherwise it prepares a shallow checkout from
// a configured read-only mirror root or unauthenticated remote source.
//
// Security invariants:
//   - Never uses GitHub installation tokens or interactive credential helpers.
//   - Invokes git with `-c core.hooksPath=/dev/null`, `-c core.fsmonitor=false`,
//     `-c submodule.recurse=false`, `-c protocol.file.allow=user`,
//     `-c protocol.ext.allow=never`, `-c credential.helper=`, and
//     `-c core.symlinks=false`.
//   - Always removes the temporary checkout directory on error or via cleanup.
func NewCheckoutPreparer(cfg CheckoutConfig) (CheckoutPreparer, error) {
	mirrorRoot := strings.TrimSpace(cfg.MirrorRoot)
	if mirrorRoot != "" {
		if strings.ContainsRune(mirrorRoot, '\x00') {
			return nil, errors.New("mirror root path contains NUL byte")
		}
		absMirror, err := filepath.Abs(mirrorRoot)
		if err != nil {
			return nil, fmt.Errorf("resolve mirror root: %w", err)
		}
		mirrorRoot = filepath.Clean(absMirror)
	}

	cloneBase := strings.TrimSpace(cfg.CloneBaseURL)
	if mirrorRoot == "" && cloneBase == "" {
		cloneBase = DefaultCloneBaseURL
	}
	if cloneBase != "" {
		u, err := url.Parse(cloneBase)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid git clone base URL %q", cloneBase)
		}
		if u.User != nil {
			return nil, fmt.Errorf("git clone base URL %q must not contain embedded credentials", cloneBase)
		}
		if u.Scheme != "https" && !prgate.IsLoopbackHTTPURL(cloneBase) {
			return nil, fmt.Errorf("git clone base URL %q must use https://", cloneBase)
		}
		cloneBase = strings.TrimRight(cloneBase, "/")
	}

	repoCacheURL := strings.TrimSpace(cfg.RepoCacheURL)
	if repoCacheURL != "" {
		u, err := url.Parse(repoCacheURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid repo-cache URL %q", repoCacheURL)
		}
		if u.User != nil {
			return nil, fmt.Errorf("repo-cache URL %q must not contain embedded credentials", repoCacheURL)
		}
		if u.Scheme != "https" && !prgate.IsLoopbackHTTPURL(repoCacheURL) {
			return nil, fmt.Errorf("repo-cache URL %q must use https://", repoCacheURL)
		}
		repoCacheURL = strings.TrimRight(repoCacheURL, "/")
	}
	repoCacheRedeemPath := strings.TrimSpace(cfg.RepoCacheRedeemPath)
	repoCacheWorkerSecret := strings.TrimSpace(cfg.RepoCacheWorkerSecret)
	repoCacheDevMapVersion := strings.TrimSpace(cfg.RepoCacheDevMapVersion)
	repoCacheSchemaVersion := cfg.RepoCacheSchemaVersion

	var redeemClient *repocache.WorkerClient
	if repoCacheURL != "" && repoCacheWorkerSecret != "" {
		redeemClient = &repocache.WorkerClient{
			BaseURL:      repoCacheURL,
			RedeemPath:   repoCacheRedeemPath,
			WorkerSecret: repoCacheWorkerSecret,
			HTTPClient:   cfg.RepoCacheHTTPClient,
			Now:          cfg.RepoCacheNow,
		}
	}

	tempDir := strings.TrimSpace(cfg.TempDir)
	initialDepth := cfg.InitialFetchDepth
	if initialDepth <= 0 {
		initialDepth = DefaultInitialFetchDepth
	}
	maxDepth := cfg.MaxFetchDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxFetchDepth
	}
	maxDeepen := cfg.MaxDeepenAttempts
	if maxDeepen <= 0 {
		maxDeepen = DefaultMaxDeepenAttempts
	}

	return func(ctx context.Context, job ReviewJob) (string, func(), error) {
		owner := strings.TrimSpace(job.Owner)
		repo := strings.TrimSpace(job.Repo)
		if !validRepoSegment(owner) || !validRepoSegment(repo) {
			return "", nil, fmt.Errorf("invalid repository coordinates %q/%q", job.Owner, job.Repo)
		}
		if !isSHA40(job.BaseSHA) || !isSHA40(job.HeadSHA) {
			return "", nil, errors.New("checkout requires 40-hex base_sha and head_sha")
		}

		leaseToken := strings.TrimSpace(job.CheckoutLeaseToken)
		if leaseToken != "" {
			if redeemClient == nil {
				return "", nil, errors.New("job includes checkout_lease_token but repo-cache URL or MANVI_REPO_CACHE_WORKER_SECRET is not configured (fail-closed)")
			}
			checkoutDir, cleanup, err := createTempCheckoutDir(tempDir)
			if err != nil {
				return "", nil, err
			}
			if _, err := redeemClient.RedeemCheckout(ctx, repocache.RedeemCheckoutRequest{
				LeaseToken:      leaseToken,
				InstallationID:  job.InstallationID,
				Owner:           owner,
				Repo:            repo,
				BaseSHA:         job.BaseSHA,
				HeadSHA:         job.HeadSHA,
				IncludeSnapshot: true,
				DevMapVersion:   repoCacheDevMapVersion,
				SchemaVersion:   repoCacheSchemaVersion,
			}, checkoutDir); err != nil {
				cleanup()
				return "", nil, fmt.Errorf("redeem checkout lease: %w", err)
			}
			if err := verifyRedeemedCheckout(ctx, checkoutDir, job.BaseSHA, job.HeadSHA); err != nil {
				cleanup()
				return "", nil, err
			}
			return checkoutDir, cleanup, nil
		}

		source, err := resolveCheckoutSource(mirrorRoot, cloneBase, owner, repo)
		if err != nil {
			return "", nil, err
		}

		checkoutDir, cleanup, err := createTempCheckoutDir(tempDir)
		if err != nil {
			return "", nil, err
		}

		if err := prepareShallowCheckout(ctx, checkoutDir, source, job.BaseSHA, job.HeadSHA, initialDepth, maxDepth, maxDeepen); err != nil {
			cleanup()
			return "", nil, err
		}
		return checkoutDir, cleanup, nil
	}, nil
}

func createTempCheckoutDir(tempDir string) (string, func(), error) {
	checkoutDir, err := os.MkdirTemp(tempDir, "manvi-pr-checkout-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temporary checkout dir: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(checkoutDir)
	}
	// The review refuses a checkout_path that is or passes through a
	// symlink, and the system temp dir often does (/var -> /private/var on
	// macOS). Resolve the directory this function just created; the
	// repository content inside it is never resolved.
	resolved, err := filepath.EvalSymlinks(checkoutDir)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("resolve temporary checkout dir: %w", err)
	}
	return resolved, cleanup, nil
}

func verifyRedeemedCheckout(ctx context.Context, checkoutDir, baseSHA, headSHA string) error {
	gotHead, err := runSafeGit(ctx, checkoutDir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("verify redeemed checkout HEAD: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(gotHead), strings.TrimSpace(headSHA)) {
		return fmt.Errorf("redeemed checkout HEAD %q does not match expected head_sha %q", gotHead, headSHA)
	}
	if _, err := runSafeGit(ctx, checkoutDir, "cat-file", "-e", baseSHA+"^{commit}"); err != nil {
		return fmt.Errorf("redeemed checkout missing base_sha %s: %w", baseSHA, err)
	}
	if _, err := runSafeGit(ctx, checkoutDir, "merge-base", "--end-of-options", baseSHA, headSHA); err != nil {
		return fmt.Errorf("redeemed checkout cannot resolve merge-base for %s..%s: %w", baseSHA, headSHA, err)
	}
	return nil
}

func resolveCheckoutSource(mirrorRoot, cloneBase, owner, repo string) (string, error) {
	if mirrorRoot != "" {
		candidates := []string{
			filepath.Join(mirrorRoot, owner, repo+".git"),
			filepath.Join(mirrorRoot, owner, repo),
			filepath.Join(mirrorRoot, owner, repo, "mirror.git"),
		}
		for _, cand := range candidates {
			clean := filepath.Clean(cand)
			rel, err := filepath.Rel(mirrorRoot, clean)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			info, err := os.Stat(clean)
			if err == nil && info.IsDir() {
				return "file://" + filepath.ToSlash(clean), nil
			}
		}
	}
	if cloneBase != "" {
		return fmt.Sprintf("%s/%s/%s.git", cloneBase, owner, repo), nil
	}
	return "", fmt.Errorf("repository %s/%s not found under mirror root %q and no remote clone base URL is configured", owner, repo, mirrorRoot)
}

func prepareShallowCheckout(
	ctx context.Context,
	checkoutDir, source, baseSHA, headSHA string,
	initialDepth, maxDepth, maxDeepen int,
) error {
	if _, err := runSafeGit(ctx, checkoutDir, "init", "--quiet"); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if _, err := runSafeGit(ctx, checkoutDir, "remote", "add", "origin", "--", source); err != nil {
		return fmt.Errorf("git remote add: %w", err)
	}

	fetchSHAs := []string{baseSHA}
	if headSHA != baseSHA {
		fetchSHAs = append(fetchSHAs, headSHA)
	}

	fetchArgs := append([]string{"fetch", "--no-tags", fmt.Sprintf("--depth=%d", initialDepth), "origin"}, fetchSHAs...)
	if _, err := runSafeGit(ctx, checkoutDir, fetchArgs...); err != nil {
		return fmt.Errorf("git fetch %s..%s: %w", baseSHA, headSHA, err)
	}

	fetchedDepth := initialDepth
	deepenStep := initialDepth
	for attempt := 0; ; attempt++ {
		if _, err := runSafeGit(ctx, checkoutDir, "merge-base", "--end-of-options", baseSHA, headSHA); err == nil {
			break
		}
		if attempt >= maxDeepen || fetchedDepth >= maxDepth {
			return fmt.Errorf("resolve merge-base for %s..%s within shallow depth limit (%d)", baseSHA, headSHA, fetchedDepth)
		}
		step := deepenStep
		if fetchedDepth+step > maxDepth {
			step = maxDepth - fetchedDepth
		}
		deepenArgs := append([]string{"fetch", "--no-tags", fmt.Sprintf("--deepen=%d", step), "origin"}, fetchSHAs...)
		if _, err := runSafeGit(ctx, checkoutDir, deepenArgs...); err != nil {
			return fmt.Errorf("git fetch --deepen=%d: %w", step, err)
		}
		fetchedDepth += step
		deepenStep *= 2
	}

	if _, err := runSafeGit(ctx, checkoutDir, "checkout", "--detach", "--quiet", headSHA); err != nil {
		return fmt.Errorf("git checkout %s: %w", headSHA, err)
	}
	if _, err := runSafeGit(ctx, checkoutDir, "remote", "remove", "origin"); err != nil {
		return fmt.Errorf("git remote remove origin: %w", err)
	}
	return nil
}

func runSafeGit(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false",
		"-c", "protocol.file.allow=user",
		"-c", "protocol.ext.allow=never",
		"-c", "protocol.version=2",
		"-c", "credential.helper=",
		// A symlink in an untrusted PR is checked out as a plain file holding
		// its target, so reading the checkout can never follow it off-tree
		// (to ~/.aws/credentials, say) and send what it finds to the model.
		"-c", "core.symlinks=false",
	}, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = sanitizedGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

// sanitizedGitEnv is the environment for git against an untrusted
// repository: the shared git allowlist (childenv.Git), so no provider key,
// cloud credential, GitHub token or GIT_DIR/GIT_CONFIG_* steering from this
// process reaches git or anything git starts, with prompts and askpass
// helpers off and system and global config unread.
func sanitizedGitEnv() []string {
	return childenv.Git(
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
	)
}

func validRepoSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}
