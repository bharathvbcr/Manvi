package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

// PRLappiFirstPass status values.
const (
	PRLappiStatusPassed    = "passed"
	PRLappiStatusEscalated = "escalated"
	PRLappiStatusSkipped   = "skipped"
	PRLappiStatusNotRun    = "not_run"
)

// PRLappiTriager executes one Lappi-PR first-pass triage exchange over a
// redacted pull request request. *lappi.Client satisfies this interface.
type PRLappiTriager interface {
	AskPRTriage(ctx context.Context, req lappi.Request) lappi.PRTriageOutcome
}

// PRLappiFirstPass records Lappi-PR first-pass gating telemetry, fail-closed
// escalation reasons, and shadow miss-rate comparison signals.
type PRLappiFirstPass struct {
	Status             string  `json:"status" contract:"enum=passed|escalated|skipped|not_run"`
	Reading            string  `json:"reading"`
	Decision           string  `json:"decision" contract:"enum=pass|escalate"`
	Escalated          bool    `json:"escalated"`
	EscalationReason   string  `json:"escalation_reason,omitempty"`
	LatencyMS          int64   `json:"latency_ms"`
	Backend            string  `json:"backend,omitempty"`
	Score              float64 `json:"score,omitempty"`
	Shadow             bool    `json:"shadow,omitempty"`
	MissedFinding      *bool   `json:"missed_finding,omitempty"`
	FullReviewFindings int     `json:"full_review_findings,omitempty"`
}

func lappiFirstPassDigest(fp *PRLappiFirstPass) (string, error) {
	if fp == nil {
		return "", nil
	}
	raw, err := json.Marshal(*fp, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode lappi_first_pass telemetry: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func prGateHasBlockers(gate prgate.Report) bool {
	return gate.Outcome == prgate.OutcomeFailure || gate.Summary.BlockingFindings > 0
}

func verificationHasFailedCheck(verification PRReviewVerification) bool {
	for _, chk := range verification.Checks {
		if chk.Status == PRCheckFailed {
			return true
		}
	}
	return false
}

func devmapBlastIncomplete(impact PRDevMapImpact) bool {
	switch impact.Status {
	case PRDevMapImpactFailed:
		return true
	case PRDevMapImpactUsed:
		if impact.CompletenessEnvelope != nil && !impact.CompletenessEnvelope.Complete {
			return true
		}
		if !impact.Complete || impact.Unattributed > 0 || impact.Unavailable > 0 {
			return true
		}
		if len(impact.CoverageGaps) > 0 {
			return true
		}
	}
	return false
}

// lappiFailClosedReason evaluates all deterministic fail-closed preconditions
// that forbid Lappi-PR fast-pass skipping and returns a distinct,
// machine-readable escalation_reason when any precondition triggers.
func lappiFailClosedReason(
	diffScope prDiffScope,
	gate prgate.Report,
	verification PRReviewVerification,
	withheldPaths []string,
) string {
	switch {
	case prGateHasBlockers(gate):
		return "pr_gate_blocking_failure"
	case gate.Outcome == prgate.OutcomeError:
		return "pr_gate_error"
	case len(gate.Degraded) > 0:
		return "pr_gate_degraded"
	case len(gate.SensitivePaths) > 0:
		return "sensitive_paths_touched"
	case len(gate.DependencyPaths) > 0:
		return "dependency_paths_touched"
	case verificationHasFailedCheck(verification):
		return "verification_check_failed"
	case devmapBlastIncomplete(diffScope.Impact.report):
		return "devmap_blast_incomplete"
	case len(diffScope.FilesOmitted) > 0:
		return "files_omitted"
	case len(withheldPaths) > 0:
		return "secret_paths_withheld"
	default:
		return ""
	}
}

func lappiExchangeTimeout(timeoutMS int) time.Duration {
	if timeoutMS <= 0 {
		return lappi.MaxExchangeTimeout
	}
	d := time.Duration(timeoutMS) * time.Millisecond
	if d > lappi.MaxExchangeTimeout {
		return lappi.MaxExchangeTimeout
	}
	return d
}

// runLappiFirstPass runs Lappi-PR first-pass triage with strict egress
// redaction and fail-closed gating. It returns the telemetry record and
// whether the review may safely fast-pass (skipping multi-persona LLMs).
func (m *PRReviewModule) runLappiFirstPass(
	ctx context.Context,
	egress *redact.Provider,
	params PRReviewParams,
	diffScope prDiffScope,
	gate prgate.Report,
	verification PRReviewVerification,
) (PRLappiFirstPass, bool) {
	if params.DisableLappi {
		return PRLappiFirstPass{
			Status:           PRLappiStatusSkipped,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "disabled by caller (--no-lappi)",
			Shadow:           params.LappiShadow,
		}, false
	}
	if m.Deps.LappiTriage == nil {
		return PRLappiFirstPass{
			Status:           PRLappiStatusNotRun,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "lappi client not configured",
			Shadow:           params.LappiShadow,
		}, false
	}

	// Withhold any secret-path sections (defense in depth on top of buildPRDiffScope).
	safeDiff, withheldPaths := policy.WithholdSecretDiff(diffScope.DiffText)

	// Enforce all deterministic fail-closed preconditions before asking Lappi-PR
	// when not running in shadow mode: high-risk paths, degraded/errored gates,
	// failed verification checks, incomplete blast, or omitted/withheld files
	// can never fast-pass.
	if !params.LappiShadow {
		if reason := lappiFailClosedReason(diffScope, gate, verification, withheldPaths); reason != "" {
			return PRLappiFirstPass{
				Status:           PRLappiStatusEscalated,
				Reading:          lappi.NotAsked.String(),
				Decision:         lappi.PRTriageDecisionEscalate,
				Escalated:        true,
				EscalationReason: reason,
			}, false
		}
	}

	lappiTimeout := lappiExchangeTimeout(params.LappiTimeoutMS)
	lappiCtx, lappiCancel := context.WithTimeout(ctx, lappiTimeout)
	defer lappiCancel()

	// Apply full egress redaction (dcredact + CredentialsScrubber) to diff,
	// title, description, and repository metadata before any bytes leave for
	// Lappi-PR. Fail closed on any redaction error without calling Lappi-PR.
	if egress == nil {
		return PRLappiFirstPass{
			Status:           PRLappiStatusEscalated,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "redaction_error: egress scrubber unavailable",
			Shadow:           params.LappiShadow,
		}, false
	}
	if egress.RearmCredentials != nil {
		egress.RearmCredentials()
	}
	scrubbedDiff, err := egress.ScrubText(lappiCtx, safeDiff)
	if err != nil {
		return PRLappiFirstPass{
			Status:           PRLappiStatusEscalated,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "redaction_error: diff scrub failed",
			Shadow:           params.LappiShadow,
		}, false
	}
	scrubbedTitle, err := egress.ScrubText(lappiCtx, params.Title)
	if err != nil {
		return PRLappiFirstPass{
			Status:           PRLappiStatusEscalated,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "redaction_error: title scrub failed",
			Shadow:           params.LappiShadow,
		}, false
	}
	scrubbedDesc, err := egress.ScrubText(lappiCtx, params.Description)
	if err != nil {
		return PRLappiFirstPass{
			Status:           PRLappiStatusEscalated,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "redaction_error: description scrub failed",
			Shadow:           params.LappiShadow,
		}, false
	}
	scrubbedRepo, err := egress.ScrubText(lappiCtx, params.Repository)
	if err != nil {
		return PRLappiFirstPass{
			Status:           PRLappiStatusEscalated,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: "redaction_error: repository scrub failed",
			Shadow:           params.LappiShadow,
		}, false
	}

	recordID, idErr := lappi.NewRecordID()
	if idErr != nil {
		recordID = strings.Repeat("0", 32)
	}
	ctxBytes := lappi.BuildPRTriageContext(lappi.PRTriageInput{
		Repository:  scrubbedRepo,
		PullNumber:  params.PullNumber,
		Title:       scrubbedTitle,
		Description: scrubbedDesc,
		Diff:        []byte(scrubbedDiff),
	})
	req := lappi.NewPRTriageRequest(ctxBytes, recordID)

	started := time.Now()
	outcome := m.Deps.LappiTriage.AskPRTriage(lappiCtx, req)
	latencyMS := outcome.Latency.Milliseconds()
	if latencyMS == 0 {
		latencyMS = time.Since(started).Milliseconds()
	}

	decision := outcome.Decision
	if decision != lappi.PRTriageDecisionPass {
		decision = lappi.PRTriageDecisionEscalate
	}
	fp := PRLappiFirstPass{
		Reading:   outcome.Reading.String(),
		Decision:  decision,
		LatencyMS: latencyMS,
		Backend:   outcome.Backend,
		Score:     outcome.Score,
		Shadow:    params.LappiShadow,
	}

	if outcome.Pass {
		if params.LappiShadow {
			fp.Status = PRLappiStatusPassed
			fp.Escalated = true
			fp.EscalationReason = "shadow_mode"
			return fp, false
		}
		if reason := lappiFailClosedReason(diffScope, gate, verification, withheldPaths); reason != "" {
			fp.Status = PRLappiStatusEscalated
			fp.Escalated = true
			fp.EscalationReason = reason
			return fp, false
		}
		fp.Status = PRLappiStatusPassed
		fp.Escalated = false
		return fp, true
	}

	fp.Status = PRLappiStatusEscalated
	fp.Decision = lappi.PRTriageDecisionEscalate
	fp.Escalated = true
	fp.EscalationReason = outcome.Reason
	if fp.EscalationReason == "" {
		fp.EscalationReason = "lappi_escalated"
	}
	return fp, false
}

// finalizeLappiMissRate populates the miss-rate comparison signal on fp after
// the full multi-persona review completes.
func finalizeLappiMissRate(fp *PRLappiFirstPass, findingCount int) {
	if fp == nil {
		return
	}
	fp.FullReviewFindings = findingCount
	if fp.Status == PRLappiStatusSkipped || fp.Status == PRLappiStatusNotRun {
		return
	}
	missed := fp.Decision == lappi.PRTriageDecisionPass && findingCount > 0
	fp.MissedFinding = &missed
}
