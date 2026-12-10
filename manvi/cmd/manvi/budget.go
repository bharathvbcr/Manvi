package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

// Spend caps are opt-in and shared across every hosted provider (Anthropic,
// Gemini, xAI) and every concurrent session sharing one ledger file.
//
// MANVI_BUDGET_DAILY_USD, MANVI_BUDGET_RUN_USD, and MANVI_BUDGET_LEDGER are
// the primary controls (injected by GitPulse when spend breakers are enabled).
// MANVI_ANTHROPIC_BUDGET_USD and MANVI_ANTHROPIC_BUDGET_LEDGER remain
// supported as backward-compatible aliases for standalone CLI users.
const (
	envBudgetDaily     = "MANVI_BUDGET_DAILY_USD"
	envBudgetRun       = "MANVI_BUDGET_RUN_USD"
	envBudgetLedger    = "MANVI_BUDGET_LEDGER"
	envAnthropicBudget = "MANVI_ANTHROPIC_BUDGET_USD"
	envAnthropicLedger = "MANVI_ANTHROPIC_BUDGET_LEDGER"
	envBedrockBudget   = "MANVI_BEDROCK_BUDGET_USD"
	envBedrockLedger   = "MANVI_BEDROCK_BUDGET_LEDGER"
)

// usdPattern is a plain dollar amount. Exponents, signs and the float
// spellings ParseFloat would accept ("1e2", "Inf") are refused: a cap is the
// one setting where a misread value spends real money.
var usdPattern = regexp.MustCompile(`^([0-9]{1,7})(?:\.([0-9]{1,9}))?$`)

// parseUSD converts a dollar amount to nano-USD exactly, without floats.
func parseUSD(raw string) (int64, error) {
	m := usdPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return 0, fmt.Errorf("%q is not a plain dollar amount such as 200 or 49.50", raw)
	}
	whole, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	frac := int64(0)
	if m[2] != "" {
		if frac, err = strconv.ParseInt(m[2]+strings.Repeat("0", 9-len(m[2])), 10, 64); err != nil {
			return 0, err
		}
	}
	nano := whole*1_000_000_000 + frac
	if nano <= 0 || nano > 1_000_000*1_000_000_000 {
		return 0, fmt.Errorf("%q is outside ($0, $1,000,000]", raw)
	}
	return nano, nil
}

// budgetConfigured reports whether any spend cap environment variable is set.
func budgetConfigured() bool {
	return strings.TrimSpace(os.Getenv(envBudgetDaily)) != "" ||
		strings.TrimSpace(os.Getenv(envBudgetRun)) != "" ||
		strings.TrimSpace(os.Getenv(envAnthropicBudget)) != ""
}

// budgetLedgerPath resolves the shared spend ledger path, preferring
// MANVI_BUDGET_LEDGER and falling back to the legacy
// MANVI_ANTHROPIC_BUDGET_LEDGER alias or the user config directory.
func budgetLedgerPath() (string, error) {
	for _, key := range []string{envBudgetLedger, envAnthropicLedger} {
		if p := strings.TrimSpace(os.Getenv(key)); p != "" {
			if !filepath.IsAbs(p) {
				return "", fmt.Errorf("%s=%q must be an absolute path", key, p)
			}
			return filepath.Clean(p), nil
		}
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locating the budget ledger: %w (set %s)", err, envBudgetLedger)
	}
	return filepath.Join(dir, "manvi", "budget", "anthropic.json"), nil
}

// resolveBudgetLimits parses all configured spend cap environment variables.
// Any malformed value fails closed rather than silently disabling metering.
func resolveBudgetLimits() (budget.Limits, bool, error) {
	var limits budget.Limits
	configured := false
	if raw := strings.TrimSpace(os.Getenv(envBudgetDaily)); raw != "" {
		v, err := parseUSD(raw)
		if err != nil {
			return budget.Limits{}, false, fmt.Errorf("%s: %w", envBudgetDaily, err)
		}
		limits.DailyNanoUSD = v
		configured = true
	}
	if raw := strings.TrimSpace(os.Getenv(envBudgetRun)); raw != "" {
		v, err := parseUSD(raw)
		if err != nil {
			return budget.Limits{}, false, fmt.Errorf("%s: %w", envBudgetRun, err)
		}
		limits.RunNanoUSD = v
		configured = true
	}
	if raw := strings.TrimSpace(os.Getenv(envAnthropicBudget)); raw != "" {
		v, err := parseUSD(raw)
		if err != nil {
			return budget.Limits{}, false, fmt.Errorf("%s: %w", envAnthropicBudget, err)
		}
		limits.LifetimeNanoUSD = v
		configured = true
	}
	return limits, configured, nil
}

// meterProvider wraps a hosted adapter in the spend cap when any cap is
// configured. A cap that is set but unusable fails construction: silently
// running unmetered is the one outcome an operator who set a cap did not ask
// for. Local models are explicitly zero-cost and stay unblocked when USD caps
// are active.
func meterProvider(ctx context.Context, p llm.Provider) (llm.Provider, error) {
	if p.Name() == local.Name {
		return p, nil
	}
	limits, configured, err := resolveBudgetLimits()
	if err != nil {
		return nil, err
	}
	if !configured {
		return p, nil
	}
	path, err := budgetLedgerPath()
	if err != nil {
		return nil, err
	}
	ledger, err := budget.OpenWithLimits(ctx, path, limits)
	if err != nil {
		return nil, fmt.Errorf("budget: %w", err)
	}
	return &budget.Provider{Inner: p, Ledger: ledger}, nil
}

// bedrockLedgerPath is where the optional local Bedrock ledger lives.
func bedrockLedgerPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv(envBedrockLedger)); p != "" {
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("%s=%q must be an absolute path", envBedrockLedger, p)
		}
		return filepath.Clean(p), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locating the bedrock budget ledger: %w (set %s)", err, envBedrockLedger)
	}
	return filepath.Join(dir, "manvi", "budget", "bedrock.json"), nil
}

// meterBedrock enforces a per-lease spend cap whenever brokered STS credentials
// carry a lease or remaining balance, and optionally attaches a local ledger
// when MANVI_BEDROCK_BUDGET_USD is configured for BYOK runs.
func meterBedrock(ctx context.Context, p llm.Provider, leaseLimitNanoUSD int64, brokered bool) (llm.Provider, error) {
	var leaseCap *budget.LeaseCap
	if brokered {
		leaseCap = budget.NewLeaseCap(leaseLimitNanoUSD)
	}

	var ledger *budget.Ledger
	if raw := strings.TrimSpace(os.Getenv(envBedrockBudget)); raw != "" {
		limit, err := parseUSD(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", envBedrockBudget, err)
		}
		path, err := bedrockLedgerPath()
		if err != nil {
			return nil, err
		}
		ledger, err = budget.Open(ctx, path, limit)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", envBedrockBudget, err)
		}
	} else {
		// Without a Bedrock-specific cap, the shared multi-provider caps
		// (MANVI_BUDGET_*) meter Bedrock like every other hosted provider.
		limits, configured, err := resolveBudgetLimits()
		if err != nil {
			return nil, err
		}
		if configured {
			path, err := budgetLedgerPath()
			if err != nil {
				return nil, err
			}
			ledger, err = budget.OpenWithLimits(ctx, path, limits)
			if err != nil {
				return nil, fmt.Errorf("budget: %w", err)
			}
		}
	}

	if leaseCap == nil && ledger == nil {
		return p, nil
	}
	return &budget.Provider{Inner: p, Ledger: ledger, LeaseCap: leaseCap}, nil
}

// budgetCommand is `manvi budget [reconcile]`.
func budgetCommand(ctx context.Context, out io.Writer, args []string) error {
	var b strings.Builder
	var err error
	switch {
	case len(args) == 0:
		err = showBudget(ctx, &b)
	case len(args) == 1 && args[0] == "reconcile":
		err = reconcileBudget(ctx, &b)
	default:
		return fmt.Errorf("usage: budget [reconcile]")
	}
	// Rendered whole and written once, so a write that does not land is this
	// command's error rather than a line silently missing from its answer.
	// What was rendered before a failure is still written, as it was when
	// each line went straight out.
	_, werr := io.WriteString(out, b.String())
	return errors.Join(err, werr)
}

// reconcileBudget retains the reservations of attempts whose process exited
// before resolving them. They stay counted against the limit — they may have
// been billed — but they stop occupying in-flight slots.
func reconcileBudget(ctx context.Context, out *strings.Builder) error {
	path, err := budgetLedgerPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintf(out, "no ledger at %s; nothing to reconcile\n", path)
		return nil
	}
	reclaimed, err := budget.ReconcileAt(ctx, path)
	if err != nil {
		return err
	}
	if len(reclaimed) == 0 {
		_, _ = fmt.Fprintln(out, "every in-flight attempt belongs to a running process; nothing reclaimed")
		return nil
	}
	var total int64
	for _, a := range reclaimed {
		total += a.ReservedNanoUSD
		_, _ = fmt.Fprintf(out, "retained #%d %s %s (pid %d exited)\n", a.ID, a.Model, budget.USD(a.ReservedNanoUSD), a.PID)
	}
	_, _ = fmt.Fprintf(out, "%d attempts, %s, moved from in flight to retained; still counted against the limit\n", len(reclaimed), budget.USD(total))
	return nil
}

// showBudget reports the multi-provider spend ledger.
func showBudget(ctx context.Context, out *strings.Builder) error {
	path, err := budgetLedgerPath()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "budget")
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintf(out, "  ledger     %s\n", path)
	limits, configured, err := resolveBudgetLimits()
	if err != nil {
		return err
	}
	if !configured {
		_, _ = fmt.Fprintf(out, "  limit      none — set %s, %s, or %s to cap spend\n",
			envBudgetDaily, envBudgetRun, envAnthropicBudget)
		// Metering is what writes the ledger, and it runs only under a cap
		// (meterProvider). Without this line "spent $0.00" after paid runs
		// reads as a measurement when it is the absence of one.
		_, _ = fmt.Fprintf(out, "  note       metering is off: no request is recorded until %s, %s, or %s is set, so the figures below are not what has been spent\n",
			envBudgetDaily, envBudgetRun, envAnthropicBudget)
	} else {
		if limits.LifetimeNanoUSD > 0 {
			_, _ = fmt.Fprintf(out, "  limit      %s\n", budget.USD(limits.LifetimeNanoUSD))
		}
		if limits.DailyNanoUSD > 0 {
			_, _ = fmt.Fprintf(out, "  daily cap  %s (UTC)\n", budget.USD(limits.DailyNanoUSD))
		}
		if limits.RunNanoUSD > 0 {
			_, _ = fmt.Fprintf(out, "  run cap    %s\n", budget.USD(limits.RunNanoUSD))
		}
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintln(out, "  spent      $0.00 — no metered request yet")
		return nil
	}
	s, err := budget.Inspect(ctx, path)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  spent      %s over %d requests, priced from reported usage\n", budget.USD(s.SpentNanoUSD), s.Settled)
	_, _ = fmt.Fprintf(out, "  retained   %s over %d attempts whose charge could not be confirmed (counted as spent)\n",
		budget.USD(s.RetainedNanoUSD), s.RetainedAttempts)
	if s.RefusedAttempts > 0 {
		_, _ = fmt.Fprintf(out, "  refused    %d attempts rejected before processing (rate limited, overloaded, invalid); not counted\n", s.RefusedAttempts)
	}
	_, _ = fmt.Fprintf(out, "  in flight  %s over %d attempts\n", budget.USD(s.InFlightNanoUSD()), len(s.InFlight))
	for _, a := range s.InFlight {
		label := a.Model
		if a.Provider != "" {
			label = a.Provider + "/" + a.Model
		}
		_, _ = fmt.Fprintf(out, "               #%d %s %s pid %d since %s\n", a.ID, label, budget.USD(a.ReservedNanoUSD), a.PID,
			time.Unix(a.StartedUnix, 0).Format(time.RFC3339))
	}
	today := time.Now().UTC().Format("2006-01-02")
	if len(s.Daily) > 0 || limits.DailyNanoUSD > 0 {
		todayCommitted := s.DayCommittedNanoUSD(today)
		_, _ = fmt.Fprintf(out, "  daily      %s (%s UTC)\n", budget.USD(todayCommitted), today)
		days := make([]string, 0, len(s.Daily))
		for day := range s.Daily {
			days = append(days, day)
		}
		slices.Sort(days)
		for _, day := range days {
			b := s.Daily[day]
			_, _ = fmt.Fprintf(out, "               %s  %s (%d settled, %d retained)\n",
				day, budget.USD(b.CommittedNanoUSD()), b.Settled, b.RetainedAttempts)
		}
		if limits.DailyNanoUSD > 0 {
			_, _ = fmt.Fprintf(out, "  daily rem  %s\n", budget.USD(max(limits.DailyNanoUSD-todayCommitted, 0)))
		}
	}
	if len(s.Runs) > 0 || limits.RunNanoUSD > 0 {
		_, _ = fmt.Fprintf(out, "  runs       %d recorded\n", len(s.Runs))
		runIDs := make([]string, 0, len(s.Runs))
		for id := range s.Runs {
			runIDs = append(runIDs, id)
		}
		slices.Sort(runIDs)
		for _, id := range runIDs {
			b := s.Runs[id]
			_, _ = fmt.Fprintf(out, "               %s  %s (%d settled, %d retained)\n",
				id, budget.USD(b.CommittedNanoUSD()), b.Settled, b.RetainedAttempts)
		}
		if limits.RunNanoUSD > 0 {
			runCommitted := s.RunCommittedNanoUSD(budget.ProcessRunID())
			_, _ = fmt.Fprintf(out, "  run rem    %s\n", budget.USD(max(limits.RunNanoUSD-runCommitted, 0)))
		}
	}
	if len(s.Providers) > 0 {
		_, _ = fmt.Fprintf(out, "  providers  %d metered\n", len(s.Providers))
		names := make([]string, 0, len(s.Providers))
		for name := range s.Providers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			b := s.Providers[name]
			_, _ = fmt.Fprintf(out, "               %-10s %s (%d settled, %d retained)\n",
				name, budget.USD(b.CommittedNanoUSD()), b.Settled, b.RetainedAttempts)
		}
	}
	if limits.LifetimeNanoUSD > 0 {
		_, _ = fmt.Fprintf(out, "  remaining  %s\n", budget.USD(max(limits.LifetimeNanoUSD-s.CommittedNanoUSD(), 0)))
	}
	if s.Overruns > 0 {
		_, _ = fmt.Fprintf(out, "  warning    %d requests cost more than their reservation; the limit can be passed by that difference\n", s.Overruns)
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "  This ledger counts only requests Manvi metered; each provider's console shows the account balance.")
	return nil
}
