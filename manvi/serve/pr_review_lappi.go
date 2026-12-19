package serve

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

// Manvi-local PR-triage wire contract constants sent over DevCouncil's
// lappi.Client.Ask transport. Kept Manvi-local until upstreamed to DevCouncil
// if prgate later needs them.
const (
	LappiPRTask     = "pr.triage"
	LappiPRQuestion = "Does this pull request diff need full multi-persona review, or is it a clean pass?"
	LappiPRSlot     = "triage_decision"
	LappiPRApp      = "manvi"

	LappiPRDecisionPass     = "pass"
	LappiPRDecisionEscalate = "escalate"
	LappiPRDecisionSkipped  = "skipped"

	// DefaultLappiTimeout is the default bounded exchange timeout for Lappi-PR
	// first-pass triage, within lappi.MaxExchangeTimeout (10s).
	DefaultLappiTimeout = 5 * time.Second
)

// LappiPROptions are the closed choice options for the PR-triage slot.
var LappiPROptions = []string{LappiPRDecisionPass, LappiPRDecisionEscalate}

// PRLappiFirstPass is the dependency interface for Lappi-PR first-pass triage.
// Both *lappi.Client and *LappiPRAdapter implement it directly.
type PRLappiFirstPass interface {
	Ask(ctx context.Context, req lappi.Request) lappi.Result
}

// LappiPRAdapter wraps DevCouncil's lappi.Client.Ask transport for Manvi's
// PR-level triage without introducing a separate socket client.
type LappiPRAdapter struct {
	socketPath string
	getenv     func(string) string
	timeout    time.Duration
}

// NewLappiPRAdapter returns an adapter targeting an explicit Unix socket path
// using DevCouncil's lappi.Client.
func NewLappiPRAdapter(socketPath string, timeout time.Duration) *LappiPRAdapter {
	return &LappiPRAdapter{
		socketPath: strings.TrimSpace(socketPath),
		timeout:    timeout,
	}
}

// NewDefaultLappiPRAdapter returns an adapter that resolves the Lappi socket
// path via lappi.SocketPath(getenv) on each exchange and delegates to
// lappi.Client.Ask.
func NewDefaultLappiPRAdapter(getenv func(string) string) *LappiPRAdapter {
	if getenv == nil {
		getenv = os.Getenv
	}
	return &LappiPRAdapter{
		getenv:  getenv,
		timeout: DefaultLappiTimeout,
	}
}

// Ask sends req through DevCouncil's lappi.Client.Ask transport.
func (a *LappiPRAdapter) Ask(ctx context.Context, req lappi.Request) lappi.Result {
	if a == nil {
		return lappi.Result{Reading: lappi.NotAsked, NotAskedReason: "lappi_not_configured"}
	}
	sock := a.socketPath
	if sock == "" {
		getenv := a.getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		resolved, err := lappi.SocketPath(getenv)
		if err != nil {
			return lappi.Result{Reading: lappi.NotAsked, NotAskedReason: "socket_path_error"}
		}
		sock = resolved
	}
	timeout := a.timeout
	if timeout <= 0 {
		timeout = DefaultLappiTimeout
	}
	if timeout > lappi.MaxExchangeTimeout {
		timeout = lappi.MaxExchangeTimeout
	}
	client, err := lappi.NewClient(sock, timeout)
	if err != nil {
		return lappi.Result{Reading: lappi.NotAsked, NotAskedReason: "invalid_socket_config"}
	}
	return client.Ask(ctx, req)
}

// LappiPRSlots returns fresh copies of the PR-triage slot specs.
func LappiPRSlots() []lappi.SlotSpec {
	return []lappi.SlotSpec{
		{
			Name:    LappiPRSlot,
			Type:    lappi.SlotChoice,
			Options: append([]string(nil), LappiPROptions...),
		},
	}
}

// NewLappiPRRequest builds a PR-level triage lappi.Request from already
// redacted, secret-path-filtered context bytes.
func NewLappiPRRequest(contextBytes []byte, recordID string) lappi.Request {
	return lappi.Request{
		SchemaVersion: 1,
		Task:          LappiPRTask,
		ContextB64:    base64.StdEncoding.EncodeToString(contextBytes),
		ContextLen:    len(contextBytes),
		Question:      LappiPRQuestion,
		Slots:         LappiPRSlots(),
		Route:         "generic",
		ExampleID:     LappiPRApp + ":" + LappiPRTask + ":" + recordID,
	}
}

// PRLappiFirstPassResult records the outcome, fail-closed escalation decision,
// latency, and shadow miss-rate telemetry of Lappi-PR first-pass triage.
type PRLappiFirstPassResult struct {
	Enabled          bool                     `json:"enabled"`
	Shadow           bool                     `json:"shadow,omitempty"`
	Reading          string                   `json:"reading" contract:"enum=model_answered|model_abstained|request_refused|backend_failed|unavailable|not_asked"`
	Kind             string                   `json:"kind,omitempty"`
	Backend          string                   `json:"backend,omitempty"`
	Decision         string                   `json:"decision" contract:"enum=pass|escalate|skipped"`
	Score            *float64                 `json:"score,omitempty"`
	Escalated        bool                     `json:"escalated"`
	EscalationReason string                   `json:"escalation_reason,omitempty"`
	LatencyMS        int64                    `json:"latency_ms,omitempty"`
	ShadowComparison *PRLappiShadowComparison `json:"shadow_comparison,omitempty"`
}

// PRLappiShadowComparison records miss-rate telemetry in shadow mode by
// comparing Lappi-PR's would-be decision against full multi-persona findings.
type PRLappiShadowComparison struct {
	WouldHaveSkippedReviewers      bool   `json:"would_have_skipped_reviewers"`
	FullReviewFindingsCount        int    `json:"full_review_findings_count"`
	FullReviewBlockingOrMajorCount int    `json:"full_review_blocking_or_major_count"`
	FullReviewRecommendation       string `json:"full_review_recommendation,omitempty" contract:"enum=no_concerns_found|needs_review|changes_required"`
	MissedFinding                  bool   `json:"missed_finding"`
	MissedBlockingOrMajor          bool   `json:"missed_blocking_or_major"`
}

type lappiFirstPassOutcome struct {
	result           PRLappiFirstPassResult
	wouldHaveSkipped bool
}

func resolveLappiTimeout(timeoutMS int) time.Duration {
	if timeoutMS <= 0 {
		return DefaultLappiTimeout
	}
	d := time.Duration(timeoutMS) * time.Millisecond
	if d > lappi.MaxExchangeTimeout {
		return lappi.MaxExchangeTimeout
	}
	return d
}

// buildLappiPRContext constructs the outbound PR-triage payload after applying
// defense-in-depth secret-path filtering on the diff.
func buildLappiPRContext(params PRReviewParams, diffText, prIntent string) (string, int) {
	kept, withheld := prWithholdSecretSections(splitPRDiff(diffText))
	var b strings.Builder
	if repo := strings.TrimSpace(params.Repository); repo != "" {
		fmt.Fprintf(&b, "repository: %s\n", repo)
	}
	if params.PullNumber > 0 {
		fmt.Fprintf(&b, "pull_number: %d\n", params.PullNumber)
	}
	fmt.Fprintf(&b, "base_sha: %s\nhead_sha: %s\n", params.BaseSHA, params.HeadSHA)
	if strings.TrimSpace(prIntent) != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(prIntent))
		b.WriteString("\n")
	}
	if len(kept) > 0 {
		b.WriteString("\n")
		for _, f := range kept {
			b.WriteString(f.text)
			if !strings.HasSuffix(f.text, "\n") {
				b.WriteByte('\n')
			}
		}
	}
	return b.String(), len(withheld)
}

func (m *PRReviewModule) runLappiFirstPass(
	ctx context.Context,
	egress *redact.Provider,
	params PRReviewParams,
	taskID string,
	diffScope prDiffScope,
	gate prgate.Report,
	verification PRReviewVerification,
	prIntent string,
) lappiFirstPassOutcome {
	if params.DisableLappi {
		return lappiFirstPassOutcome{
			result: PRLappiFirstPassResult{
				Enabled:          false,
				Shadow:           params.LappiShadow,
				Reading:          lappi.NotAsked.String(),
				Decision:         LappiPRDecisionSkipped,
				Escalated:        true,
				EscalationReason: "disabled by caller (--no-lappi)",
			},
		}
	}
	if m.Deps.LappiFirstPass == nil {
		return lappiFirstPassOutcome{
			result: PRLappiFirstPassResult{
				Enabled:          true,
				Shadow:           params.LappiShadow,
				Reading:          lappi.NotAsked.String(),
				Decision:         LappiPRDecisionEscalate,
				Escalated:        true,
				EscalationReason: "lappi_not_configured",
			},
		}
	}

	rawContext, withheldCount := buildLappiPRContext(params, diffScope.DiffText, prIntent)

	// Mandatory fail-closed egress redaction (CredentialsScrubber + dcredact)
	// before any bytes are encoded into lappi.Request.
	if egress == nil {
		return lappiFirstPassOutcome{
			result: PRLappiFirstPassResult{
				Enabled:          true,
				Shadow:           params.LappiShadow,
				Reading:          lappi.NotAsked.String(),
				Decision:         LappiPRDecisionEscalate,
				Escalated:        true,
				EscalationReason: "redaction_failed: egress scrubber missing",
			},
		}
	}
	if egress.RearmCredentials != nil {
		egress.RearmCredentials()
	}
	scrubCtx, scrubCancel := context.WithTimeout(ctx, prReviewLedgerReadTimeout)
	scrubbedContext, scrubErr := egress.ScrubText(scrubCtx, rawContext)
	scrubCancel()
	if scrubErr != nil {
		return lappiFirstPassOutcome{
			result: PRLappiFirstPassResult{
				Enabled:          true,
				Shadow:           params.LappiShadow,
				Reading:          lappi.NotAsked.String(),
				Decision:         LappiPRDecisionEscalate,
				Escalated:        true,
				EscalationReason: "redaction_failed",
			},
		}
	}

	req := NewLappiPRRequest([]byte(scrubbedContext), taskID)
	lappiTimeout := resolveLappiTimeout(params.LappiTimeoutMS)
	askCtx, askCancel := context.WithTimeout(ctx, lappiTimeout)
	started := time.Now()
	askRes := m.Deps.LappiFirstPass.Ask(askCtx, req)
	elapsedMS := time.Since(started).Milliseconds()
	askCancel()

	latencyMS := askRes.Latency.Milliseconds()
	if latencyMS <= 0 && elapsedMS > 0 {
		latencyMS = elapsedMS
	}

	reading := askRes.Reading
	if !reading.Valid() {
		reading = lappi.Unavailable
	}

	out := PRLappiFirstPassResult{
		Enabled:   true,
		Shadow:    params.LappiShadow,
		Reading:   reading.String(),
		Kind:      askRes.Kind,
		Backend:   askRes.Backend,
		Decision:  LappiPRDecisionEscalate,
		LatencyMS: latencyMS,
	}

	// Determine fail-closed escalation reason.
	var escalationReason string
	if reading != lappi.ModelAnswered {
		escalationReason = reading.String()
		if askRes.Kind != "" {
			escalationReason += ":" + askRes.Kind
		} else if askRes.NotAskedReason != "" {
			escalationReason += ":" + askRes.NotAskedReason
		}
	} else {
		slot, ok := askRes.Slots[LappiPRSlot]
		if !ok || slot.Noul || slot.Degraded {
			escalationReason = "lappi_slot_abstained"
		} else {
			score := slot.Score
			out.Score = &score
			choice, hasChoice := slot.Choice()
			if !hasChoice {
				escalationReason = "lappi_slot_unparseable"
			} else if choice == LappiPRDecisionPass {
				out.Decision = LappiPRDecisionPass
			} else {
				out.Decision = LappiPRDecisionEscalate
				escalationReason = "lappi_decision_" + choice
			}
		}
	}

	// Honesty and deterministic gate invariants: even if Lappi-PR answered
	// "pass", never skip full multi-persona review when any file was omitted,
	// skipped, or when PRGate / verification checks are not clean.
	if escalationReason == "" {
		switch {
		case withheldCount > 0 || len(diffScope.FilesOmitted) > 0:
			escalationReason = "files_omitted"
		case diffScope.IncrementalFromSHA != "" || len(diffScope.FilesSkipped) > 0:
			escalationReason = "incremental_scope"
		case gate.Outcome == prgate.OutcomeFailure || gate.Summary.BlockingFindings > 0:
			escalationReason = "pr_gate_blocker"
		case gate.Outcome != prgate.OutcomeSuccess:
			escalationReason = "pr_gate_not_success:" + gate.Outcome
		case gate.Summary.AdvisoryFindings > 0:
			escalationReason = "pr_gate_advisory_findings"
		case len(gate.Degraded) > 0:
			escalationReason = "pr_gate_degraded"
		case len(gate.SensitivePaths) > 0 || len(gate.DependencyPaths) > 0:
			escalationReason = "pr_gate_sensitive_or_dependency_paths"
		default:
			for _, chk := range verification.Checks {
				if chk.Status == PRCheckFailed {
					escalationReason = "verification_check_failed:" + chk.Name
					break
				}
			}
		}
	}

	wouldHaveSkipped := escalationReason == ""
	if params.LappiShadow {
		out.Escalated = true
		if escalationReason == "" {
			out.EscalationReason = "shadow_mode"
		} else {
			out.EscalationReason = escalationReason
		}
	} else if escalationReason != "" {
		out.Escalated = true
		out.EscalationReason = escalationReason
	} else {
		out.Escalated = false
	}

	return lappiFirstPassOutcome{
		result:           out,
		wouldHaveSkipped: wouldHaveSkipped,
	}
}

func populateLappiShadowComparison(outcome *lappiFirstPassOutcome, findings []dc.ReviewFinding, verdict PRReviewVerdict) {
	if outcome == nil || !outcome.result.Shadow || !outcome.result.Enabled {
		return
	}
	blockingOrMajor := 0
	for _, f := range findings {
		if f.Severity == dc.SeverityBlocker || f.Severity == dc.SeverityMajor {
			blockingOrMajor++
		}
	}
	outcome.result.ShadowComparison = &PRLappiShadowComparison{
		WouldHaveSkippedReviewers:      outcome.wouldHaveSkipped,
		FullReviewFindingsCount:        len(findings),
		FullReviewBlockingOrMajorCount: blockingOrMajor,
		FullReviewRecommendation:       verdict.Recommendation,
		MissedFinding:                  outcome.wouldHaveSkipped && len(findings) > 0,
		MissedBlockingOrMajor:          outcome.wouldHaveSkipped && blockingOrMajor > 0,
	}
}
