package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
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

// finalizeLappiMissRate populates the miss-rate comparison signal on fp after
// the full multi-persona review completes.
func finalizeLappiMissRate(fp *PRLappiFirstPass, findingCount int, deterministicBlockers bool) {
	if fp == nil {
		return
	}
	fp.FullReviewFindings = findingCount
	if fp.Status == PRLappiStatusSkipped || fp.Status == PRLappiStatusNotRun {
		return
	}
	missed := fp.Decision == lappi.PRTriageDecisionPass && (findingCount > 0 || deterministicBlockers)
	fp.MissedFinding = &missed
}
