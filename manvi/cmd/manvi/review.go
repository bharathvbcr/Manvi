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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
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
  --allow-egress             Set egress_consent.approved=true for non-local LLM providers
  --json                     Emit serve.PRReviewResult as JSON on stdout
  -h, --help                 Show this help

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

func reviewCommandWithModule(ctx context.Context, out, notes io.Writer, reg *flags.Registry, args []string, mod *serve.PRReviewModule) error {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(notes)

	var (
		checkoutPath   string
		baseRef        string
		headRef        string
		repository     string
		pullNumber     int
		title          string
		description    string
		taskID         string
		storeDB        string
		coveragePath   string
		affectedTests  bool
		requiredChecks reviewCheckList
		rubricPath     string
		rubricSHA      string
		maxSpendUSD    float64
		maxSpendNano   int64
		ledgerPath     string
		timeout        time.Duration
		allowEgress    bool
		asJSON         bool
		showHelp       bool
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
	fs.BoolVar(&allowEgress, "allow-egress", false, "set egress_consent.approved=true for non-local LLM providers")
	fs.BoolVar(&asJSON, "json", false, "emit PRReviewResult as JSON")
	fs.BoolVar(&showHelp, "help", false, "show help")
	fs.BoolVar(&showHelp, "h", false, "show help")

	if err := fs.Parse(args); err != nil {
		return err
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
	if strings.TrimSpace(baseRef) == "" {
		return errors.New("review: --base SHA is required")
	}
	baseSHA, err := resolveGitCommitSHA(ctx, absCheckout, baseRef)
	if err != nil {
		return fmt.Errorf("review: resolve --base %q: %w", baseRef, err)
	}
	headSHA, err := resolveGitCommitSHA(ctx, absCheckout, headRef)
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

	var egressConsent *serve.PRReviewEgressConsent
	if allowEgress {
		egressConsent = &serve.PRReviewEgressConsent{Approved: true}
	}

	if mod == nil {
		allowExec := affectedTests || len(requiredChecks) > 0
		built, cleanup, buildErr := buildCLIReviewModule(reg, storeDB, allowExec)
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

	params := serve.PRReviewParams{
		CheckoutPath:     absCheckout,
		BaseSHA:          baseSHA,
		HeadSHA:          headSHA,
		Repository:       strings.TrimSpace(repository),
		PullNumber:       pullNumber,
		Title:            title,
		Description:      description,
		TaskID:           strings.TrimSpace(taskID),
		Rubric:           rubric,
		EgressConsent:    egressConsent,
		CoveragePath:     coveragePath,
		RequiredChecks:   requiredChecks,
		RunAffectedTests: &affectedTests,
		BudgetEnvelope: serve.PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: spendCeiling,
			LedgerPath:      strings.TrimSpace(ledgerPath),
		},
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

func resolveGitCommitSHA(ctx context.Context, repoDir, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("empty git ref")
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", ref+"^{commit}")
	cmd.Env = childenv.Git()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("git rev-parse returned empty SHA for %q", ref)
	}
	return sha, nil
}

func buildCLIReviewModule(reg *flags.Registry, storeDB string, allowVerificationExec bool) (*serve.PRReviewModule, func(), error) {
	devmapPool := serve.NewWarmDevmapPool(toolBinary("MANVI_MAP_BINARY", "devmap"))
	cleanups := []func(){func() { _ = devmapPool.Close() }}
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}

	scrubber := newArmedScrubber(nil)
	redactBin := toolBinary("MANVI_REDACT_BINARY", dcredact.ComponentID)
	if os.Getenv("MANVI_REDACT_BINARY") == "" && !isExecutableFile(redactBin) {
		redactBin = ""
	}
	keyID, privKey, err := loadPRReviewSigningKeyFromEnv()
	if err != nil {
		cleanup()
		return nil, nil, err
	}

	var reviewStore serve.PRReviewStore
	dbPath := strings.TrimSpace(storeDB)
	if dbPath == "" {
		candidate := storeDBPath()
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			dbPath = candidate
		}
	}
	if dbPath != "" {
		sc := store.New(toolBinary("MANVI_STORE_BINARY", "dcstore"), dbPath)
		cleanups = append(cleanups, func() { sc.Close() })
		reviewStore = sc
	}

	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewProvider:           prReviewProviderFactory(reg, scrubber),
			VerifierBinary:        toolBinary("MANVI_VERIFY_BINARY", "dcverify"),
			RedactBinary:          redactBin,
			GrepBinary:            toolBinary("MANVI_GREP_BINARY", "dcgrep"),
			CredentialsScrubber:   scrubber,
			RearmCredentials:      func() { armScrubber(scrubber, nil) },
			Devmap:                func(root string) serve.DevmapClient { return devmapPool.ForRoot(root) },
			NewSessionLog:         newSessionLog,
			SessionStore:          session.NewStore(reviewSessionsDir()),
			Store:                 reviewStore,
			AllowVerificationExec: allowVerificationExec,
			SigningKeyID:          keyID,
			SigningKey:            privKey,
		},
	}
	return mod, cleanup, nil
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
