// Command manvi-review-worker runs the dedicated Manvi PR review worker that
// polls `gitpulse-relay` for metered `work.review.pr` jobs, runs
// `serve.PRReviewModule` with pinned `dcredact` redaction and signed
// `budget_envelope`, and posts Ed25519-signed `dc.ReviewRecord` completions.
//
// Credential isolation:
//   - Holds LLM provider credentials (e.g. AWS Bedrock / Anthropic API) and
//     the Manvi Ed25519 signing key.
//   - Holds ZERO GitHub installation tokens (refuses to start if GITHUB_TOKEN,
//     GH_TOKEN, or DEVCOUNCIL_APP_PRIVATE_KEY_FILE is set).
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/repocache"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/internal/prreview"
	"github.com/bharathvbcr/Manvi/manvi/relayworker"
)

type workerCLIConfig struct {
	relayURL            string
	claimPath           string
	completePath        string
	workerID            string
	pollInterval        time.Duration
	reviewTimeout       time.Duration
	dcredactBin         string
	signingKeyFile      string
	mirrorRoot          string
	cloneBaseURL        string
	repoCacheURL        string
	repoCacheRedeemPath string
	devmapBin           string
	dcverifyBin         string
	dcgrepBin           string
}

// codebaseProgram is one of the programs a review reads the codebase with: the
// flag's, the setting's, or the one on PATH. Without it a review still runs and
// knows less, which nobody watching the worker would see, so it is said here.
func codebaseProgram(flagValue string, getenv func(string) string, env, name string) hostprogram.Component {
	c := hostprogram.Component{Path: name}
	if value := cmp.Or(strings.TrimSpace(flagValue), strings.TrimSpace(getenv(env))); value != "" {
		c = hostprogram.Setting(env, name, value)
	}
	why := c.Refused
	if why == "" {
		_, err := exec.LookPath(c.Path)
		if home, homeErr := os.UserHomeDir(); err != nil && !c.Chosen && name == "dcverify" && homeErr == nil {
			// The gate looks where DevCouncil installs it too.
			_, err = exec.LookPath(filepath.Join(home, ".local", "bin", name))
		}
		if err != nil {
			why = name + ": not found"
		}
	}
	if why != "" {
		fmt.Fprintf(os.Stderr, "manvi-review-worker: %s; reviews will run without it and say so\n", why)
	}
	return c
}

func buildWorkerFromEnv(cfg workerCLIConfig, getenv func(string) string) (*relayworker.Worker, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if err := relayworker.CheckCredentialIsolation(getenv); err != nil {
		return nil, err
	}
	relayURL := strings.TrimSpace(cfg.relayURL)
	if relayURL == "" {
		relayURL = strings.TrimSpace(getenv("MANVI_RELAY_URL"))
	}
	if relayURL == "" {
		return nil, errors.New("--relay-url (or MANVI_RELAY_URL) is required")
	}
	workerSecret := strings.TrimSpace(getenv("MANVI_RELAY_WORKER_SECRET"))
	if workerSecret == "" {
		return nil, errors.New("MANVI_RELAY_WORKER_SECRET environment variable must be set (fail-closed)")
	}
	redactBin := strings.TrimSpace(cfg.dcredactBin)
	if redactBin == "" {
		redactBin = strings.TrimSpace(getenv("MANVI_REDACT_BINARY"))
	}
	if redactBin == "" {
		return nil, errors.New("--dcredact-bin (or MANVI_REDACT_BINARY) is required (fail-closed)")
	}
	// A setting is a path or nothing: a bare name would be a file of the folder
	// the worker was started in.
	redact := hostprogram.Setting("MANVI_REDACT_BINARY", "dcredact", redactBin)
	if redact.Refused != "" {
		return nil, errors.New(redact.Refused)
	}
	if info, err := os.Stat(redactBin); err != nil || info.IsDir() {
		return nil, fmt.Errorf("resolve --dcredact-bin %q: executable not found", redactBin)
	}

	keyPath := strings.TrimSpace(cfg.signingKeyFile)
	if keyPath == "" {
		keyPath = strings.TrimSpace(getenv(prreview.SigningKeyFileEnv))
	}
	keyID, privKey, err := prreview.LoadSigningKey(keyPath, true)
	if err != nil {
		return nil, err
	}

	mirrorRoot := strings.TrimSpace(cfg.mirrorRoot)
	if mirrorRoot == "" {
		mirrorRoot = strings.TrimSpace(getenv("MANVI_MIRROR_ROOT"))
	}
	cloneBaseURL := strings.TrimSpace(cfg.cloneBaseURL)
	if cloneBaseURL == "" {
		cloneBaseURL = strings.TrimSpace(getenv("MANVI_GIT_CLONE_BASE_URL"))
	}
	repoCacheURL := strings.TrimSpace(cfg.repoCacheURL)
	if repoCacheURL == "" {
		repoCacheURL = strings.TrimSpace(getenv("MANVI_REPO_CACHE_URL"))
	}
	repoCacheRedeemPath := strings.TrimSpace(cfg.repoCacheRedeemPath)
	if repoCacheRedeemPath == "" {
		repoCacheRedeemPath = strings.TrimSpace(getenv("MANVI_REPO_CACHE_REDEEM_PATH"))
	}
	repoCacheWorkerSecret := strings.TrimSpace(getenv("MANVI_REPO_CACHE_WORKER_SECRET"))
	prepareCheckout, err := relayworker.NewCheckoutPreparer(relayworker.CheckoutConfig{
		MirrorRoot:            mirrorRoot,
		CloneBaseURL:          cloneBaseURL,
		RepoCacheURL:          repoCacheURL,
		RepoCacheRedeemPath:   repoCacheRedeemPath,
		RepoCacheWorkerSecret: repoCacheWorkerSecret,
	})
	if err != nil {
		return nil, fmt.Errorf("configure checkout preparer: %w", err)
	}

	devmap := codebaseProgram(cfg.devmapBin, getenv, "MANVI_MAP_BINARY", "devmap")
	dcverify := codebaseProgram(cfg.dcverifyBin, getenv, "MANVI_VERIFY_BINARY", "dcverify")
	dcgrep := codebaseProgram(cfg.dcgrepBin, getenv, "MANVI_GREP_BINARY", "dcgrep")

	mod, cleanup, err := prreview.NewModule(prreview.ModuleConfig{
		Getenv:                getenv,
		MapBinary:             devmap.Path,
		MapChosen:             devmap.Chosen,
		MapRefused:            devmap.Refused,
		VerifierBinary:        dcverify.Path,
		VerifierChosen:        dcverify.Chosen,
		VerifierRefused:       dcverify.Refused,
		GrepBinary:            dcgrep.Path,
		GrepChosen:            dcgrep.Chosen,
		GrepRefused:           dcgrep.Refused,
		RedactBinary:          redactBin,
		RequireRedactBinary:   true,
		AllowBuiltinRedaction: false,
		AllowVerificationExec: false,
		SigningKeyID:          keyID,
		SigningKey:            privKey,
		Timeout:               cfg.reviewTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("build PRReviewModule: %w", err)
	}

	client := &relayworker.HTTPRelayClient{
		BaseURL:      relayURL,
		ClaimPath:    strings.TrimSpace(cfg.claimPath),
		CompletePath: strings.TrimSpace(cfg.completePath),
		WorkerSecret: workerSecret,
		WorkerID:     strings.TrimSpace(cfg.workerID),
	}

	worker, err := relayworker.NewWorker(relayworker.WorkerConfig{
		Queue:           client,
		Module:          mod,
		PrepareCheckout: prepareCheckout,
		PollInterval:    cfg.pollInterval,
		ReviewTimeout:   cfg.reviewTimeout,
		Cleanup:         cleanup,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "manvi-review-worker: "+format+"\n", args...)
		},
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	return worker, nil
}

func run(args []string) int {
	fs := flag.NewFlagSet("manvi-review-worker", flag.ContinueOnError)
	cfg := workerCLIConfig{}
	fs.StringVar(&cfg.relayURL, "relay-url", os.Getenv("MANVI_RELAY_URL"), "GitPulse Relay base URL")
	fs.StringVar(&cfg.claimPath, "claim-path", envOr("MANVI_RELAY_CLAIM_PATH", relayworker.DefaultClaimPath), "Relay review queue claim endpoint path")
	fs.StringVar(&cfg.completePath, "complete-path", envOr("MANVI_RELAY_COMPLETE_PATH", relayworker.DefaultCompletePath), "Relay review queue completion endpoint path")
	fs.StringVar(&cfg.workerID, "worker-id", envOr("MANVI_WORKER_ID", "manvi-review-worker"), "Worker instance identifier")
	fs.DurationVar(&cfg.pollInterval, "poll-interval", envDurationOr("MANVI_WORKER_POLL_INTERVAL", relayworker.DefaultPollInterval), "Idle poll interval for gitpulse-relay")
	fs.DurationVar(&cfg.reviewTimeout, "review-timeout", envDurationOr("MANVI_REVIEW_TIMEOUT", relayworker.DefaultReviewTimeout), "Per-review execution timeout (default 20m)")
	fs.StringVar(&cfg.dcredactBin, "dcredact-bin", os.Getenv("MANVI_REDACT_BINARY"), "Path to pinned dcredact binary (required, fail-closed; a value needs a path, not a bare name)")
	fs.StringVar(&cfg.signingKeyFile, "signing-key-file", os.Getenv(prreview.SigningKeyFileEnv), "Path to 0600 JSON Ed25519 signing key file for dc.ReviewRecord attestation (required, fail-closed)")
	fs.StringVar(&cfg.mirrorRoot, "mirror-root", os.Getenv("MANVI_MIRROR_ROOT"), "Optional read-only mirror root for ephemeral git checkouts")
	fs.StringVar(&cfg.cloneBaseURL, "git-clone-base-url", os.Getenv("MANVI_GIT_CLONE_BASE_URL"), "Unauthenticated HTTPS base URL for read-only git checkouts (default https://github.com)")
	fs.StringVar(&cfg.repoCacheURL, "repo-cache-url", os.Getenv("MANVI_REPO_CACHE_URL"), "Optional devcouncil-repocache base URL for redeeming checkout leases (https:// or loopback http://)")
	fs.StringVar(&cfg.repoCacheRedeemPath, "repo-cache-redeem-path", envOr("MANVI_REPO_CACHE_REDEEM_PATH", repocache.DefaultRedeemPath), "Repo-cache lease redeem endpoint path")
	fs.StringVar(&cfg.devmapBin, "devmap-bin", os.Getenv("MANVI_MAP_BINARY"), "Path to devmap binary for WarmDevmapPool (default: devmap on PATH; a value needs a path, not a bare name)")
	fs.StringVar(&cfg.dcverifyBin, "dcverify-bin", os.Getenv("MANVI_VERIFY_BINARY"), "Path to dcverify binary for DevCouncil's gate (default: dcverify on PATH, then in ~/.local/bin; a value needs a path, not a bare name)")
	fs.StringVar(&cfg.dcgrepBin, "dcgrep-bin", os.Getenv("MANVI_GREP_BINARY"), "Path to dcgrep binary for read-only review_grep tool (default: dcgrep on PATH; a value needs a path, not a bare name)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 64
	}

	// DevCouncil's gate finds dcverify by this setting alone, so the flag has to
	// become it.
	if bin := strings.TrimSpace(cfg.dcverifyBin); bin != "" {
		_ = os.Setenv("MANVI_VERIFY_BINARY", bin)
	}

	worker, err := buildWorkerFromEnv(cfg, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "manvi-review-worker: %v\n", err)
		return 2
	}
	defer func() { _ = worker.Close() }()

	// Withhold the signing key path and HMAC worker secrets from child processes (git, devmap, dcverify, dcgrep, dcredact).
	_ = os.Unsetenv(prreview.SigningKeyFileEnv)
	_ = os.Unsetenv("MANVI_REPO_CACHE_WORKER_SECRET")
	_ = os.Unsetenv("MANVI_RELAY_WORKER_SECRET")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The first signal lets a finished review be delivered, which can take
	// minutes while the relay is down. A second one ends the process at once.
	context.AfterFunc(ctx, stop)

	fmt.Fprintf(os.Stderr, "manvi-review-worker: polling %s\n", cfg.relayURL)
	if err := worker.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "manvi-review-worker: %v\n", err)
		return 1
	}
	return 0
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envDurationOr(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func main() {
	os.Exit(run(os.Args[1:]))
}
