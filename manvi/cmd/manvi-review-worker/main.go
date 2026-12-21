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
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/relayworker"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type workerCLIConfig struct {
	relayURL       string
	claimPath      string
	completePath   string
	workerID       string
	pollInterval   time.Duration
	reviewTimeout  time.Duration
	dcredactBin    string
	signingKeyFile string
}

func buildWorkerFromEnv(cfg workerCLIConfig, getenv func(string) string) (*relayworker.Worker, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if err := relayworker.CheckCredentialIsolation(getenv); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.relayURL) == "" {
		return nil, errors.New("--relay-url (or MANVI_RELAY_URL) is required")
	}
	workerSecret := strings.TrimSpace(getenv("MANVI_RELAY_WORKER_SECRET"))
	if workerSecret == "" {
		return nil, errors.New("MANVI_RELAY_WORKER_SECRET environment variable must be set (fail-closed)")
	}
	redactBin := strings.TrimSpace(cfg.dcredactBin)
	if redactBin == "" {
		return nil, errors.New("--dcredact-bin (or MANVI_REDACT_BINARY) is required (fail-closed)")
	}
	if info, err := os.Stat(redactBin); err != nil || info.IsDir() {
		return nil, fmt.Errorf("resolve --dcredact-bin %q: executable not found", redactBin)
	}

	var (
		keyID   string
		privKey ed25519.PrivateKey
	)
	if keyPath := strings.TrimSpace(cfg.signingKeyFile); keyPath != "" {
		var err error
		keyID, privKey, err = dc.LoadSigningKey(keyPath)
		if err != nil {
			return nil, fmt.Errorf("load --signing-key-file %q: %w", keyPath, err)
		}
	}

	client := &relayworker.HTTPRelayClient{
		BaseURL:      strings.TrimSpace(cfg.relayURL),
		ClaimPath:    strings.TrimSpace(cfg.claimPath),
		CompletePath: strings.TrimSpace(cfg.completePath),
		WorkerSecret: workerSecret,
		WorkerID:     strings.TrimSpace(cfg.workerID),
	}

	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			RedactBinary:          redactBin,
			RequireRedactBinary:   true,
			AllowBuiltinRedaction: false,
			AllowVerificationExec: false,
			SigningKeyID:          keyID,
			SigningKey:            privKey,
			Timeout:               cfg.reviewTimeout,
		},
	}

	return relayworker.NewWorker(relayworker.WorkerConfig{
		Queue:         client,
		Module:        mod,
		PollInterval:  cfg.pollInterval,
		ReviewTimeout: cfg.reviewTimeout,
	})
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
	fs.StringVar(&cfg.dcredactBin, "dcredact-bin", os.Getenv("MANVI_REDACT_BINARY"), "Path to pinned dcredact binary (required, fail-closed)")
	fs.StringVar(&cfg.signingKeyFile, "signing-key-file", os.Getenv("MANVI_PR_REVIEW_SIGNING_KEY_FILE"), "Path to 0600 JSON Ed25519 signing key file for dc.ReviewRecord attestation")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 64
	}

	worker, err := buildWorkerFromEnv(cfg, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "manvi-review-worker: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
