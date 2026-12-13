// Command manvi-pr-app runs the unified Go pull request review GitHub App
// server inside Manvi, importing DevCouncil's `prgateapp`, `prgate`, and `dc`
// packages directly alongside Manvi's AWS Bedrock adapter and budget ledger.
//
// Stage 1 deterministic DevCouncil checks run free and unlimited for base
// subscriptions. Stage 2 multi-persona AWS Bedrock reviews (flex/batch tier)
// and opt-in verified auto-fix commits run strictly for metered repositories
// under hard budget caps.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgateapp"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/prreview"
)

type appConfig struct {
	listenAddr         string
	appID              string
	privateKeyFile     string
	githubAPIBase      string
	relayURL           string
	devcouncilBin      string
	devmapBin          string
	dcverifyBin        string
	dcredactBin        string
	buildIndex         bool
	gateTimeout        time.Duration
	workers            int
	queueCapacity      int
	rateLimitPerMinute int

	// Stage 2 multi-persona Bedrock review & opt-in auto-fix configuration.
	signingKeyFile    string
	ledgerPath        string
	bedrockRegion     string
	bedrockTier       string
	bedrockModel      string
	perPRLimitNanoUSD int64
	dailyLimitNanoUSD int64
	autoFixEnabled    bool
}

func buildServerFromEnv(cfg appConfig) (*prgateapp.Server, error) {
	webhookSecret := strings.TrimSpace(os.Getenv("DEVCOUNCIL_WEBHOOK_SECRET"))
	if webhookSecret == "" {
		return nil, errors.New("DEVCOUNCIL_WEBHOOK_SECRET environment variable must be set (fail-closed)")
	}
	if strings.TrimSpace(cfg.appID) == "" {
		return nil, errors.New("--app-id (or DEVCOUNCIL_APP_ID) is required")
	}
	keyFile := strings.TrimSpace(cfg.privateKeyFile)
	if keyFile == "" {
		return nil, errors.New("--private-key-file (or DEVCOUNCIL_APP_PRIVATE_KEY_FILE) is required")
	}
	keyInfo, err := os.Stat(keyFile)
	if err != nil {
		return nil, fmt.Errorf("stat GitHub App private key file: %w", err)
	}
	if keyInfo.IsDir() {
		return nil, errors.New("GitHub App private key path must be a regular file, not a directory")
	}
	if runtime.GOOS != "windows" && keyInfo.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("GitHub App private key file %q has insecure permissions %04o (must not be group- or world-accessible)", keyFile, keyInfo.Mode().Perm())
	}
	pemBytes, err := os.ReadFile(keyFile) // #nosec G304 -- operator-configured GitHub App private key file validated above
	if err != nil {
		return nil, fmt.Errorf("read GitHub App private key file: %w", err)
	}
	privKey, err := prgateapp.ParseRSAPrivateKeyPEM(pemBytes)
	if err != nil {
		return nil, err
	}

	apiBase := strings.TrimSpace(cfg.githubAPIBase)
	if apiBase != "" {
		if err := validateHTTPSOrLoopbackURL(apiBase); err != nil {
			return nil, fmt.Errorf("invalid --github-api-base: %w", err)
		}
	}

	ghClient := &prgateapp.HTTPGitHubClient{
		AppID:      cfg.appID,
		PrivateKey: privKey,
		APIBase:    apiBase,
	}

	var entChecker prgateapp.EntitlementChecker
	if strings.TrimSpace(cfg.relayURL) != "" {
		relaySecret := strings.TrimSpace(os.Getenv("GITPULSE_PR_GATE_APP_SECRET"))
		if relaySecret == "" {
			relaySecret = strings.TrimSpace(os.Getenv("DEVCOUNCIL_RELAY_TOKEN"))
		}
		entChecker = &prgateapp.RelayEntitlementClient{
			BaseURL:      strings.TrimSpace(cfg.relayURL),
			ServiceToken: relaySecret,
		}
	}

	var scrubber *redact.Scrubber
	if bin := strings.TrimSpace(cfg.dcredactBin); bin != "" {
		info, err := os.Stat(bin)
		if err != nil || info.IsDir() {
			return nil, fmt.Errorf("resolve --dcredact-bin %q: executable not found", bin)
		}
		scrubber = &redact.Scrubber{Client: redact.New(bin), RequireBinary: true}
	}

	stage1Runner := &prgateapp.CLIRunner{
		DevCouncilBin: cfg.devcouncilBin,
		DevMapBin:     cfg.devmapBin,
		DCVerifyBin:   cfg.dcverifyBin,
		DCRedactBin:   cfg.dcredactBin,
		BuildIndex:    cfg.buildIndex,
		Timeout:       cfg.gateTimeout,
	}

	var reviewRunner prgateapp.ReviewRunner
	if strings.TrimSpace(cfg.signingKeyFile) != "" || strings.TrimSpace(cfg.ledgerPath) != "" {
		if strings.TrimSpace(cfg.signingKeyFile) == "" {
			return nil, errors.New("--signing-key-file (or MANVI_PR_SIGNING_KEY_FILE) is required when Stage 2 review is configured")
		}
		keyID, signPriv, err := dc.LoadSigningKey(strings.TrimSpace(cfg.signingKeyFile))
		if err != nil {
			return nil, fmt.Errorf("load Ed25519 review signing key: %w", err)
		}
		rr, err := prreview.NewRunner(prreview.Config{
			BedrockConfig: bedrock.Config{
				Region:      strings.TrimSpace(cfg.bedrockRegion),
				ServiceTier: strings.TrimSpace(cfg.bedrockTier),
			},
			Model:             strings.TrimSpace(cfg.bedrockModel),
			LedgerPath:        strings.TrimSpace(cfg.ledgerPath),
			PerPRLimitNanoUSD: cfg.perPRLimitNanoUSD,
			DailyLimitNanoUSD: cfg.dailyLimitNanoUSD,
			SigningKeyID:      keyID,
			SigningPrivateKey: signPriv,
			DevMapBin:         cfg.devmapBin,
			DCVerifyBin:       cfg.dcverifyBin,
			AutoFixEnabled:    cfg.autoFixEnabled,
			Timeout:           cfg.gateTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("configure Stage 2 review runner: %w", err)
		}
		reviewRunner = rr
	}

	// Touch prgate.SchemaVersion so the binary explicitly binds the deterministic
	// Stage 1 schema contract alongside prgateapp and dc.
	_ = prgate.SchemaVersion

	return prgateapp.NewServer(prgateapp.ServerConfig{
		WebhookSecret:      webhookSecret,
		GitHub:             ghClient,
		Entitlements:       entChecker,
		Runner:             stage1Runner,
		ReviewRunner:       reviewRunner,
		Scrubber:           scrubber,
		WorkerCount:        cfg.workers,
		QueueCapacity:      cfg.queueCapacity,
		JobTimeout:         cfg.gateTimeout,
		RateLimitPerMinute: cfg.rateLimitPerMinute,
	}), nil
}

func run(args []string) int {
	fs := flag.NewFlagSet("manvi-pr-app", flag.ContinueOnError)
	cfg := appConfig{}
	fs.StringVar(&cfg.listenAddr, "listen", envOr("DEVCOUNCIL_APP_LISTEN", "127.0.0.1:8080"), "HTTP listen address")
	fs.StringVar(&cfg.appID, "app-id", os.Getenv("DEVCOUNCIL_APP_ID"), "GitHub App ID")
	fs.StringVar(&cfg.privateKeyFile, "private-key-file", os.Getenv("DEVCOUNCIL_APP_PRIVATE_KEY_FILE"), "Path to GitHub App RSA private key PEM file")
	fs.StringVar(&cfg.githubAPIBase, "github-api-base", envOr("DEVCOUNCIL_GITHUB_API_BASE", prgateapp.DefaultGitHubAPIBase), "GitHub REST API base URL")
	fs.StringVar(&cfg.relayURL, "relay-url", os.Getenv("DEVCOUNCIL_RELAY_URL"), "GitPulse Relay base URL for entitlement enforcement")
	fs.StringVar(&cfg.devcouncilBin, "devcouncil-bin", envOr("DEVCOUNCIL_BIN", "devcouncil"), "Path to pinned devcouncil binary")
	fs.StringVar(&cfg.devmapBin, "devmap-bin", os.Getenv("DEVMAP_BIN"), "Path to pinned devmap binary")
	fs.StringVar(&cfg.dcverifyBin, "dcverify-bin", os.Getenv("DCVERIFY_BIN"), "Path to pinned dcverify binary")
	fs.StringVar(&cfg.dcredactBin, "dcredact-bin", os.Getenv("DCREDACT_BIN"), "Optional path to pinned dcredact binary")
	fs.BoolVar(&cfg.buildIndex, "build-index", true, "Run devmap build before blast")
	fs.DurationVar(&cfg.gateTimeout, "timeout", 5*time.Minute, "Per-PR background verification timeout")
	fs.IntVar(&cfg.workers, "workers", prgateapp.DefaultWorkerCount, "Bounded concurrent worker count")
	fs.IntVar(&cfg.queueCapacity, "queue-capacity", prgateapp.DefaultQueueCapacity, "Bounded pending webhook queue capacity")
	fs.IntVar(&cfg.rateLimitPerMinute, "rate-limit-per-minute", prgateapp.DefaultRateLimitPerMinute, "Per-installation/repo webhook rate limit per minute")

	fs.StringVar(&cfg.signingKeyFile, "signing-key-file", os.Getenv("MANVI_PR_SIGNING_KEY_FILE"), "Path to 0600 Ed25519 review signing key JSON file")
	fs.StringVar(&cfg.ledgerPath, "ledger-path", os.Getenv("MANVI_PR_LEDGER_PATH"), "Absolute path to Manvi budget ledger JSON file")
	fs.StringVar(&cfg.bedrockRegion, "bedrock-region", os.Getenv("AWS_REGION"), "AWS Bedrock region")
	fs.StringVar(&cfg.bedrockTier, "bedrock-tier", envOr("MANVI_PR_BEDROCK_TIER", bedrock.TierFlex), "AWS Bedrock cost-tiered inference mode (flex or batch)")
	fs.StringVar(&cfg.bedrockModel, "bedrock-model", envOr("MANVI_PR_BEDROCK_MODEL", bedrock.DefaultModel), "AWS Bedrock Claude model ID for reviewer personas")
	fs.Int64Var(&cfg.perPRLimitNanoUSD, "per-pr-limit-nano-usd", prreview.DefaultPerPRLimitNanoUSD, "Hard per-PR spend cap in nano-USD")
	fs.Int64Var(&cfg.dailyLimitNanoUSD, "daily-limit-nano-usd", prreview.DefaultDailyLimitNanoUSD, "Hard UTC daily spend cap in nano-USD")
	fs.BoolVar(&cfg.autoFixEnabled, "auto-fix", strings.EqualFold(strings.TrimSpace(os.Getenv("MANVI_PR_AUTOFIX_ENABLED")), "true"), "Enable opt-in verified auto-fix commits for entitled non-fork PRs")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 64
	}

	srv, err := buildServerFromEnv(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "manvi-pr-app: %v\n", err)
		return 2
	}

	httpSrv := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "manvi-pr-app: listening on %s\n", cfg.listenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		_ = srv.Shutdown(shutCtx)
		return 0
	case err := <-errCh:
		_ = srv.Shutdown(context.Background())
		if err != nil {
			fmt.Fprintf(os.Stderr, "manvi-pr-app: server error: %v\n", err)
			return 1
		}
		return 0
	}
}

func validateHTTPSOrLoopbackURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return errors.New("missing host")
		}
		return nil
	case "http":
		h := strings.ToLower(u.Hostname())
		if h == "127.0.0.1" || h == "localhost" || h == "::1" {
			return nil
		}
		return fmt.Errorf("refusing non-loopback cleartext HTTP URL %q", raw)
	default:
		return fmt.Errorf("unsupported URL scheme %q (must be https)", u.Scheme)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	os.Exit(run(os.Args[1:]))
}
