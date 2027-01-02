package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/internal/prreview"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const reviewUsage = `manvi review — run the unified Manvi PR review agent over a git commit range

Usage:
  manvi review --base SHA [--head SHA] [flags]

Flags:
  --checkout PATH            Git checkout to review (default: current directory)
  --base SHA                 Base commit SHA or ref (required)
  --head SHA                 Head commit SHA or ref (default: HEAD)
  --repo OWNER/NAME          Repository identifier (e.g. owner/repo)
  --pr N                     Pull request number
  --title TEXT               Pull request title
  --description TEXT         Pull request description
  --task ID                  Task ID for dcstore lease and ReviewRecord persistence
  --store-db PATH            Path to dcstore SQLite database (optional)
  --coverage PATH            Coverage profile for dcverify diff coverage (default: $MANVI_COVERAGE)
  --affected-tests           Opt in to running DevMap-selected affected tests inside OS containment
  --required-check NAME=CMD  Opt in to running a required verification check inside OS containment (repeatable)
  --rubric PATH              Trusted review rubric file outside the checkout
  --rubric-sha256 HEX        Expected SHA-256 of the rubric file
  --max-spend-usd FLOAT      Spend ceiling in USD (default: 2.0)
  --max-spend-nano-usd INT   Spend ceiling in nano-USD (overrides --max-spend-usd)
  --ledger PATH              Budget ledger path (optional)
  --timeout D                Overall review timeout (default: 10m)
  --allow-egress CLASS       Consent to send the redacted review to the named endpoint
                             class: aws_bedrock or anthropic_api. It must be the class
                             the configured provider uses; a loopback provider needs
                             no consent (default: $MANVI_PR_REVIEW_ALLOW_EGRESS)
  --no-devmap                Disable DevMap blast, context, and tools (ablation mode)
  --no-devcouncil            Disable DevCouncil pr-gate, dcverify, and dcgrep (ablation mode)
  --no-lappi                 Disable Lappi-PR first-pass triage (ablation mode; alias for --lappi-mode=off)
  --lappi-mode MODE          Lappi-PR triage router policy profile: off, shadow, enforce (default), or local-only
  --lappi-shadow             Run Lappi-PR first-pass triage in shadow mode alongside full review (alias for --lappi-mode=shadow)
  --lappi-timeout D          Per-exchange Lappi-PR timeout (default: 10s, max: 10s)
  --refresh-devmap-index     Opt in to building a missing or refreshing a stale per-worktree DevMap index before blast
  --verify-findings          Opt in to one more model request, after the reviewers, that checks their
                             blocker and major findings against the diff and the code around it that
                             DevMap finds, up to 32 KB of it, including files the pull request does
                             not touch. It spends from the same
                             ceiling and can lower a finding's confidence and add a note, never
                             change its severity or the verdict
  --prior-review FILE        Earlier --json output of a review of this pull request, outside the checkout
                             and at most 2 MiB. Files it read in full that have not changed since are
                             not read again, and the findings it left open are carried. It has to be
                             signed with this host's key ($MANVI_PR_REVIEW_SIGNING_KEY_FILE) and match
                             --repo and --pr. When it cannot be relied on, nothing is left to it and
                             the result says why; that is a full review only when reviewers run.
                             Pass the newest review there is
  --json                     Emit serve.PRReviewResult as JSON on stdout
  -h, --help                 Show this help

Environment:
  MANVI_REVIEW_PROGRESS_FILE  Absolute path of a file outside the checkout to append
                              progress to, one JSON object per line (phase and counts)

Exit codes:
  0   no_concerns_found
  10  changes_required
  11  needs_review (including degraded or unrun checks)
  1   invocation, consent, or runtime error
`

const defaultReviewMaxSpendNanoUSD int64 = 2_000_000_000

type reviewCheckList []serve.PRRequiredCheck

func (l *reviewCheckList) String() string { return "" }

func (l *reviewCheckList) Set(val string) error {
	name, cmdStr, ok := strings.Cut(val, "=")
	name = strings.TrimSpace(name)
	cmdStr = strings.TrimSpace(cmdStr)
	if !ok || name == "" || cmdStr == "" {
		return fmt.Errorf("required-check %q must be NAME=COMMAND", val)
	}
	parts, err := splitCheckArgs(cmdStr)
	if err != nil {
		return fmt.Errorf("required-check %q: %w", val, err)
	}
	if len(parts) == 0 {
		return fmt.Errorf("required-check %q has empty command", val)
	}
	*l = append(*l, serve.PRRequiredCheck{
		Name:    name,
		Command: parts,
	})
	return nil
}

// splitCheckArgs splits a command string into argv tokens respecting single
// quotes, double quotes, and backslash escapes without invoking a shell.
func splitCheckArgs(s string) ([]string, error) {
	var (
		args    []string
		cur     strings.Builder
		inToken bool
		quote   byte
		escaped bool
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			inToken = true
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			inToken = true
			continue
		}
		if quote == '"' {
			switch c {
			case '\\':
				escaped = true
			case '"':
				quote = 0
			default:
				cur.WriteByte(c)
			}
			inToken = true
			continue
		}
		switch c {
		case '\\':
			escaped = true
			inToken = true
		case '\'', '"':
			quote = c
			inToken = true
		case ' ', '\t', '\n', '\r':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if escaped {
		return nil, errors.New("trailing backslash in command")
	}
	if quote != 0 {
		return nil, fmt.Errorf("unclosed %c quote in command", quote)
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// reviewSessionsDir returns a trusted user state directory strictly outside
// any reviewed checkout so read-only reviews never create `.devcouncil/sessions`
// inside the target repository.
func reviewSessionsDir() string {
	if runtime.GOOS == "windows" {
		if dir := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); dir != "" {
			return filepath.Join(dir, "Manvi", "review-sessions")
		}
	}
	if dir := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); dir != "" && filepath.IsAbs(dir) {
		return filepath.Join(dir, "manvi", "review-sessions")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "manvi", "review-sessions")
	}
	return filepath.Join(os.TempDir(), "manvi-review-sessions")
}

// reviewCommand runs `manvi review` using the shared serve.PRReviewModule
// engine so CLI, `manvi serve`, and DevCouncil prgateapp all execute the same
// review pipeline.
func reviewCommand(ctx context.Context, out, notes io.Writer, reg *flags.Registry, args []string) error {
	return reviewCommandWithModule(ctx, out, notes, reg, args, nil)
}

func reviewCommandWithEnv(env *dispatchEnv, args []string) error {
	return reviewCommandWithLoader(env.ctx, env.out, env.notes, env.LoadRegistry, args, nil)
}

func reviewCommandWithModule(ctx context.Context, out, notes io.Writer, reg *flags.Registry, args []string, mod *serve.PRReviewModule) error {
	return reviewCommandWithLoader(ctx, out, notes, func() (*flags.Registry, error) { return reg, nil }, args, mod)
}

func reviewCommandWithLoader(ctx context.Context, out, notes io.Writer, loadReg func() (*flags.Registry, error), args []string, mod *serve.PRReviewModule) error {
	if helpRequested(args) || (len(args) > 0 && args[0] == "help") {
		_, err := io.WriteString(out, reviewUsage)
		return err
	}
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		checkoutPath       string
		baseRef            string
		headRef            string
		repository         string
		pullNumber         int
		title              string
		description        string
		taskID             string
		storeDB            string
		coveragePath       string
		affectedTests      bool
		requiredChecks     reviewCheckList
		rubricPath         string
		rubricSHA          string
		maxSpendUSD        float64
		maxSpendNano       int64
		ledgerPath         string
		timeout            time.Duration
		allowEgress        string
		noDevMap           bool
		noDevCouncil       bool
		noLappi            bool
		lappiMode          string
		lappiShadow        bool
		lappiTimeout       time.Duration
		refreshDevMapIndex bool
		verifyFindings     bool
		priorReviewPath    string
		asJSON             bool
		showHelp           bool
	)

	fs.StringVar(&checkoutPath, "checkout", "", "git checkout path")
	fs.StringVar(&baseRef, "base", "", "base commit SHA or ref")
	fs.StringVar(&headRef, "head", "HEAD", "head commit SHA or ref")
	fs.StringVar(&repository, "repo", "", "repository name (owner/repo)")
	fs.IntVar(&pullNumber, "pr", 0, "pull request number")
	fs.StringVar(&title, "title", "", "pull request title")
	fs.StringVar(&description, "description", "", "pull request description")
	fs.StringVar(&taskID, "task", "", "task ID for dcstore lease and review persistence")
	fs.StringVar(&storeDB, "store-db", "", "dcstore SQLite database path")
	fs.StringVar(&coveragePath, "coverage", "", "coverage profile path")
	fs.BoolVar(&affectedTests, "affected-tests", false, "opt in to running DevMap-selected affected tests inside OS containment")
	fs.Var(&requiredChecks, "required-check", "opt in to running a required check in NAME=COMMAND format inside OS containment")
	fs.StringVar(&rubricPath, "rubric", "", "trusted rubric file path")
	fs.StringVar(&rubricSHA, "rubric-sha256", "", "expected rubric SHA-256")
	fs.Float64Var(&maxSpendUSD, "max-spend-usd", 2.0, "max spend in USD")
	fs.Int64Var(&maxSpendNano, "max-spend-nano-usd", 0, "max spend in nano-USD")
	fs.StringVar(&ledgerPath, "ledger", "", "budget ledger path")
	fs.DurationVar(&timeout, "timeout", 10*time.Minute, "review timeout")
	fs.StringVar(&allowEgress, "allow-egress", "", "consent to send the redacted review to this endpoint class (aws_bedrock or anthropic_api)")
	fs.BoolVar(&noDevMap, "no-devmap", false, "disable DevMap blast, context, and tools (ablation mode)")
	fs.BoolVar(&noDevCouncil, "no-devcouncil", false, "disable DevCouncil pr-gate, dcverify, and dcgrep (ablation mode)")
	fs.BoolVar(&noLappi, "no-lappi", false, "disable Lappi-PR first-pass triage (ablation mode; alias for --lappi-mode=off)")
	fs.StringVar(&lappiMode, "lappi-mode", "", "Lappi-PR triage router policy profile: off, shadow, enforce, or local-only")
	fs.BoolVar(&lappiShadow, "lappi-shadow", false, "run Lappi-PR triage in shadow mode alongside full multi-persona review (alias for --lappi-mode=shadow)")
	fs.DurationVar(&lappiTimeout, "lappi-timeout", 0, "per-exchange Lappi-PR timeout (e.g. 5s)")
	fs.BoolVar(&refreshDevMapIndex, "refresh-devmap-index", false, "opt in to building a missing or refreshing a stale per-worktree DevMap index before blast")
	fs.BoolVar(&verifyFindings, "verify-findings", false, "opt in to one advisory model request that checks the reviewers' blocker and major findings")
	fs.StringVar(&priorReviewPath, "prior-review", "", "earlier --json output of a review of this pull request to build on")
	fs.BoolVar(&asJSON, "json", false, "emit PRReviewResult as JSON")
	fs.BoolVar(&showHelp, "help", false, "show help")
	fs.BoolVar(&showHelp, "h", false, "show help")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(out, reviewUsage)
			return werr
		}
		return fmt.Errorf("manvi review: %w\n\n%s", err, reviewUsage)
	}
	if showHelp {
		_, _ = io.WriteString(out, reviewUsage)
		return nil
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("review: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	var maxSpendUSDSet, maxSpendNanoSet bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-spend-usd":
			maxSpendUSDSet = true
		case "max-spend-nano-usd":
			maxSpendNanoSet = true
		}
	})

	var spendCeiling int64
	switch {
	case maxSpendNanoSet:
		if maxSpendNano <= 0 {
			return fmt.Errorf("review: --max-spend-nano-usd must be positive (got %d)", maxSpendNano)
		}
		spendCeiling = maxSpendNano
	case maxSpendUSDSet:
		if math.IsNaN(maxSpendUSD) || math.IsInf(maxSpendUSD, 0) || maxSpendUSD <= 0 {
			return fmt.Errorf("review: --max-spend-usd must be positive (got %v)", maxSpendUSD)
		}
		spendCeiling = int64(maxSpendUSD * 1e9)
		if spendCeiling <= 0 {
			return fmt.Errorf("review: --max-spend-usd (%v) rounds to non-positive nano-USD", maxSpendUSD)
		}
	default:
		spendCeiling = defaultReviewMaxSpendNanoUSD
	}

	if strings.TrimSpace(checkoutPath) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("review: resolve working directory: %w", err)
		}
		checkoutPath = wd
	}
	absCheckout, err := filepath.Abs(checkoutPath)
	if err != nil {
		return fmt.Errorf("review: resolve checkout path: %w", err)
	}
	// work.review.pr refuses a checkout_path that is or passes through a
	// symlink, so a host names the directory it means. The operator running
	// manvi review names a directory the same way a shell does, through any
	// symlink on the way (macOS's /var and /tmp are both one), and the CLI
	// passes on the directory that names.
	absCheckout, err = filepath.EvalSymlinks(absCheckout)
	if err != nil {
		return fmt.Errorf("review: resolve checkout path: %w", err)
	}
	if strings.TrimSpace(baseRef) == "" {
		return errors.New("review: --base SHA is required")
	}
	baseSHA, err := serve.ResolveCommit(ctx, absCheckout, baseRef)
	if err != nil {
		return fmt.Errorf("review: resolve --base %q: %w", baseRef, err)
	}
	headSHA, err := serve.ResolveCommit(ctx, absCheckout, headRef)
	if err != nil {
		return fmt.Errorf("review: resolve --head %q: %w", headRef, err)
	}

	if coveragePath == "" {
		coveragePath = strings.TrimSpace(os.Getenv("MANVI_COVERAGE"))
	}

	var rubric *dc.ReviewRubric
	if rubricPath != "" || rubricSHA != "" {
		rubric = &dc.ReviewRubric{Path: rubricPath, SHA256: rubricSHA}
	}

	egressConsent, err := reviewEgressConsent(allowEgress, os.Getenv("MANVI_PR_REVIEW_ALLOW_EGRESS"))
	if err != nil {
		return err
	}

	if mod == nil {
		reg, regErr := loadReg()
		if regErr != nil {
			return regErr
		}
		allowExec := affectedTests || len(requiredChecks) > 0
		built, cleanup, buildErr := buildCLIReviewModule(ctx, reg, storeDB, allowExec, notes)
		if buildErr != nil {
			return buildErr
		}
		defer cleanup()
		mod = built
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if _, err := serve.ResolvePRTriagePolicy(serve.PRReviewParams{
		LappiMode:    strings.TrimSpace(lappiMode),
		DisableLappi: noLappi,
		LappiShadow:  lappiShadow,
	}); err != nil {
		return fmt.Errorf("review: %w", err)
	}

	if lappiTimeout < 0 {
		return fmt.Errorf("review: --lappi-timeout must not be negative (got %v)", lappiTimeout)
	}
	var lappiTimeoutMS int
	if lappiTimeout > 0 {
		lappiTimeoutMS = int(lappiTimeout.Milliseconds())
		if lappiTimeoutMS == 0 {
			lappiTimeoutMS = 1
		}
	}

	params := serve.PRReviewParams{
		CheckoutPath:       absCheckout,
		BaseSHA:            baseSHA,
		HeadSHA:            headSHA,
		Repository:         strings.TrimSpace(repository),
		PullNumber:         pullNumber,
		Title:              title,
		Description:        description,
		TaskID:             strings.TrimSpace(taskID),
		Rubric:             rubric,
		EgressConsent:      egressConsent,
		CoveragePath:       coveragePath,
		RequiredChecks:     requiredChecks,
		RunAffectedTests:   &affectedTests,
		RefreshDevMapIndex: refreshDevMapIndex,
		DisableDevMap:      noDevMap,
		DisableDevCouncil:  noDevCouncil,
		LappiMode:          strings.TrimSpace(lappiMode),
		DisableLappi:       noLappi,
		LappiShadow:        lappiShadow,
		LappiTimeoutMS:     lappiTimeoutMS,
		VerifyFindings:     verifyFindings,
		BudgetEnvelope: serve.PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: spendCeiling,
			LedgerPath:      strings.TrimSpace(ledgerPath),
		},
	}

	if priorReviewPath != "" {
		prior, err := readPriorReview(absCheckout, priorReviewPath)
		if err != nil {
			_, _ = fmt.Fprintf(notes, "review: --prior-review was not used: %v\n", err)
			params.PriorReviewError = err.Error()
		}
		params.PriorReview = prior
	}

	if progress := openReviewProgressFromEnv(absCheckout, notes); progress != nil {
		defer progress.close()
		mod.Deps.OnProgress = progress.write
	}

	// A store opened above also records the reviewed checkout, so that one
	// judges it too.
	if mod.Deps.Store != nil {
		runCtx = hostprogram.WithHost(runCtx, component("MANVI_STORE_BINARY", "dcstore"))
	}
	res, rpcErr := mod.RunPRReview(runCtx, params)
	if rpcErr != nil {
		return fmt.Errorf("review [%s]: %s", rpcErr.Code, rpcErr.Message)
	}

	if asJSON {
		raw, err := json.Marshal(res, jsontext.WithIndent("  "), jsontext.EscapeForHTML(false))
		if err != nil {
			return fmt.Errorf("review: encode JSON output: %w", err)
		}
		if _, err := out.Write(append(raw, '\n')); err != nil {
			return fmt.Errorf("review: write JSON output: %w", err)
		}
	} else {
		writeReviewProse(out, res)
	}

	return reviewExitError(res)
}

// reviewEgressConsent maps --allow-egress (or, when the flag is not given,
// MANVI_PR_REVIEW_ALLOW_EGRESS) onto work.review.pr's egress_consent, the one
// egress-consent check the CLI and manvi serve share. The value names the
// endpoint class consented to, and serve refuses the review unless it is
// exactly the class the configured provider's requests go to; a loopback
// provider needs no consent, so neither is set for one. A bare yes (1, true)
// names no class and is refused rather than read as consent to any.
func reviewEgressConsent(flagValue, envValue string) (*serve.PRReviewEgressConsent, error) {
	value, source := strings.TrimSpace(flagValue), "--allow-egress"
	if value == "" {
		value, source = strings.TrimSpace(envValue), "MANVI_PR_REVIEW_ALLOW_EGRESS"
	}
	switch value {
	case "":
		return nil, nil
	case serve.PRReviewEndpointAWSBedrock, serve.PRReviewEndpointAnthropicAPI:
		return &serve.PRReviewEgressConsent{Approved: true, Provider: value}, nil
	default:
		return nil, fmt.Errorf("review: %s %q must name the endpoint class consented to: %s or %s", source, value, serve.PRReviewEndpointAWSBedrock, serve.PRReviewEndpointAnthropicAPI)
	}
}

func buildCLIReviewModule(ctx context.Context, reg *flags.Registry, storeDB string, allowVerificationExec bool, notes io.Writer) (*serve.PRReviewModule, func(), error) {
	scrubber := newArmedScrubber(nil)
	redactBin := toolBinary("MANVI_REDACT_BINARY", dcredact.ComponentID)
	if os.Getenv("MANVI_REDACT_BINARY") == "" && !isExecutableFile(redactBin) {
		redactBin = ""
	}
	requireRedactBinary, allowBuiltinRedaction := prReviewRedactionConfig(
		os.Getenv("MANVI_PR_REVIEW_PROVIDER"),
		os.Getenv("MANVI_LLM_PROVIDER_DEFAULT"),
		os.Getenv("MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION"),
	)
	if allowBuiltinRedaction && notes != nil {
		_, _ = fmt.Fprintf(notes,
			"manvi review: WEAKENED — MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION is set; "+
				"manvi review may fall back to the narrower built-in scrubber when dcredact is unavailable.\n")
	}
	keyID, privKey, err := loadPRReviewSigningKeyFromEnv()
	if err != nil {
		return nil, nil, err
	}

	var (
		reviewStore   serve.PRReviewStore
		extraCleanups []func()
	)
	dbPath := strings.TrimSpace(storeDB)
	if dbPath == "" {
		candidate := storeDBPath()
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			dbPath = candidate
		}
	}
	if dbPath != "" {
		storeCtx, slowLookup := hostprogram.WatchLookups(ctx)
		sc := store.New(toolBinaryFor(storeCtx, projectRoot(), "MANVI_STORE_BINARY", "dcstore"), dbPath)
		if err := slowLookup(); err != nil {
			sc.Close()
			return nil, nil, err
		}
		extraCleanups = append(extraCleanups, func() { sc.Close() })
		reviewStore = sc
	}

	build := currentBuild()
	mapProgram := component("MANVI_MAP_BINARY", "devmap")
	verifierProgram := component("MANVI_VERIFY_BINARY", "dcverify")
	grepProgram := component("MANVI_GREP_BINARY", "dcgrep")
	return prreview.NewModule(prreview.ModuleConfig{
		NewProvider:           prReviewProviderFactory(reg, scrubber),
		MapBinary:             mapProgram.Path,
		MapChosen:             mapProgram.Chosen,
		MapRefused:            mapProgram.Refused,
		VerifierBinary:        verifierProgram.Path,
		VerifierChosen:        verifierProgram.Chosen,
		VerifierRejected:      verifierProgram.Rejected,
		VerifierRefused:       verifierProgram.Refused,
		RedactBinary:          redactBin,
		RequireRedactBinary:   requireRedactBinary,
		AllowBuiltinRedaction: allowBuiltinRedaction,
		GrepBinary:            grepProgram.Path,
		GrepChosen:            grepProgram.Chosen,
		GrepRefused:           grepProgram.Refused,
		Scrubber:              scrubber,
		ArmScrubber:           armScrubber,
		NewSessionLog:         newSessionLog,
		SessionStore:          session.NewStore(reviewSessionsDir()),
		Store:                 reviewStore,
		AllowVerificationExec: allowVerificationExec,
		SigningKeyID:          keyID,
		SigningKey:            privKey,
		BuildVersion:          build.Version,
		BuildCommit:           build.Revision,
		ExtraCleanups:         extraCleanups,
	})
}

func writeReviewProse(out io.Writer, res serve.PRReviewResult) {
	verdict := "needs_review"
	if res.Verdict != nil && res.Verdict.Recommendation != "" {
		verdict = res.Verdict.Recommendation
	}
	_, _ = fmt.Fprintf(out, "Verdict: %s\n", verdict)
	if res.Verdict != nil && len(res.Verdict.DecidedBy) > 0 {
		for _, reason := range res.Verdict.DecidedBy {
			_, _ = fmt.Fprintf(out, "  - %s\n", reason)
		}
	}
	if res.LappiFirstPass != nil {
		fp := res.LappiFirstPass
		_, _ = fmt.Fprintf(out, "Lappi-PR: status=%s decision=%s reading=%s escalated=%v latency_ms=%d",
			fp.Status, fp.Decision, fp.Reading, fp.Escalated, fp.LatencyMS)
		if fp.Shadow {
			_, _ = fmt.Fprintf(out, " shadow=true")
		}
		if fp.EscalationReason != "" {
			_, _ = fmt.Fprintf(out, " reason=%s", fp.EscalationReason)
		}
		if fp.MissedFinding != nil {
			_, _ = fmt.Fprintf(out, " missed_finding=%v", *fp.MissedFinding)
		}
		_, _ = fmt.Fprintln(out)
	}
	if res.Summary != "" {
		_, _ = fmt.Fprintf(out, "\nSummary:\n%s\n", res.Summary)
	}
	if len(res.ReviewRecord.Findings) > 0 {
		_, _ = fmt.Fprintf(out, "\nFindings (%d):\n", len(res.ReviewRecord.Findings))
		for _, f := range res.ReviewRecord.Findings {
			if f.Location != "" {
				_, _ = fmt.Fprintf(out, "  [%s] %s — %s\n", f.Severity, f.Location, f.Summary)
			} else {
				_, _ = fmt.Fprintf(out, "  [%s] %s\n", f.Severity, f.Summary)
			}
			if f.Note != "" {
				_, _ = fmt.Fprintf(out, "    note: %s\n", f.Note)
			}
		}
	}
	if v := res.FindingVerification; v != nil {
		_, _ = fmt.Fprintf(out, "\nSecond check of blocker and major findings (advice only): %s", v.Status)
		if v.Skipped != "" {
			_, _ = fmt.Fprintf(out, " (%s)", v.Skipped)
		}
		_, _ = fmt.Fprintln(out)
		at := make(map[string]string, len(res.ReviewRecord.Findings))
		for _, f := range res.ReviewRecord.Findings {
			at[f.ID] = f.Location
		}
		for _, c := range v.Checks {
			_, _ = fmt.Fprintf(out, "  - %s %s: %s", c.ID, at[c.ID], c.Outcome)
			if c.Reason != "" {
				_, _ = fmt.Fprintf(out, " (%s)", c.Reason)
			}
			_, _ = fmt.Fprintln(out)
		}
	}
	if res.Verification != nil && len(res.Verification.Checks) > 0 {
		_, _ = fmt.Fprintf(out, "\nVerification checks:\n")
		for _, chk := range res.Verification.Checks {
			_, _ = fmt.Fprintf(out, "  - %s: %s", chk.Name, chk.Status)
			if chk.Reason != "" {
				_, _ = fmt.Fprintf(out, " (%s)", chk.Reason)
			}
			_, _ = fmt.Fprintln(out)
		}
	}
}

func reviewExitError(res serve.PRReviewResult) error {
	if res.Verdict == nil {
		return fmt.Errorf("%w: PR review produced no verdict", errVerifyNotRun)
	}
	switch res.Verdict.Recommendation {
	case serve.PRVerdictNoConcerns:
		return nil
	case serve.PRVerdictChangesRequired:
		return fmt.Errorf("%w: PR review verdict %s", errVerifyFailed, res.Verdict.Recommendation)
	default:
		return fmt.Errorf("%w: PR review verdict %s", errVerifyNotRun, res.Verdict.Recommendation)
	}
}
