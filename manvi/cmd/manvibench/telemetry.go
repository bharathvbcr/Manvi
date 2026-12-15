package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// BusTelemetry records counts observed directly from agent.Loop's event bus
// listeners (PreStep, ToolsDispatching, TurnStopping).
type BusTelemetry struct {
	preSteps        atomic.Int64
	toolsDispatch   atomic.Int64
	dispatchedCalls atomic.Int64
	turnStopping    atomic.Int64
}

// BusSnapshot is the JSON-serializable snapshot of BusTelemetry.
type BusSnapshot struct {
	PreStepCount          int64 `json:"pre_step_count"`
	ToolsDispatchingCount int64 `json:"tools_dispatching_count"`
	DispatchedCalls       int64 `json:"dispatched_calls"`
	TurnStoppingCount     int64 `json:"turn_stopping_count"`
}

// CompactionTelemetry records compaction and context-budget activity from
// session.Log.
type CompactionTelemetry struct {
	ToolResultsCompacted int `json:"tool_results_compacted"`
	HistoriesEvicted     int `json:"histories_evicted"`
	ContextOverflows     int `json:"context_overflows"`
}

// EffortTelemetry records reasoning effort-ladder transitions from
// agent.Outcome.
type EffortTelemetry struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Raised int    `json:"raised"`
}

// SubAgentTelemetry records aggregated sub-agent token and step totals.
type SubAgentTelemetry struct {
	Invocations  int   `json:"invocations"`
	Steps        int   `json:"steps"`
	PromptTokens int   `json:"prompt_tokens"`
	OutputTokens int   `json:"output_tokens"`
	CostNanoUSD  int64 `json:"cost_nano_usd"`
}

// LoopTelemetry captures internal agent.Outcome diagnostic counters.
type LoopTelemetry struct {
	Denied                   int                `json:"denied"`
	Qualified                int                `json:"qualified"`
	Repeated                 int                `json:"repeated"`
	Stalled                  int                `json:"stalled"`
	NoProgressSteps          int                `json:"no_progress_steps"`
	BudgetSpent              int                `json:"budget_spent"`
	TruncatedBySteps         bool               `json:"truncated_by_steps"`
	TruncatedByTokens        bool               `json:"truncated_by_tokens"`
	FinalTruncated           bool               `json:"final_truncated"`
	FinalEmpty               bool               `json:"final_empty"`
	ContextOverflowed        bool               `json:"context_overflowed"`
	Malformed                int                `json:"malformed"`
	MalformedExhausted       bool               `json:"malformed_exhausted"`
	MalformedExhaustedReason string             `json:"malformed_exhausted_reason,omitempty"`
	ToolSurfaceNarrowed      bool               `json:"tool_surface_narrowed"`
	Panicked                 int                `json:"panicked"`
	Decoding                 llm.DecodingReport `json:"decoding,omitempty"`
	Mutated                  bool               `json:"mutated"`
	WroteCount               int                `json:"wrote_count"`
	Bounces                  int                `json:"bounces"`
	BouncesExhausted         bool               `json:"bounces_exhausted"`
	SensorVerdict            string             `json:"sensor_verdict"`
	GateFindings             map[string]int     `json:"gate_findings,omitempty"`
	ToolActivations          int                `json:"tool_activations"`
	ToolDeactivations        int                `json:"tool_deactivations"`
}

// ToolCallTelemetry is the shared cross-harness tool-call decoding and
// execution taxonomy written onto every episode row alongside legacy flat
// tool_errors.
type ToolCallTelemetry struct {
	MalformedCalls           int            `json:"malformed_calls"`
	MalformedExhausted       bool           `json:"malformed_exhausted"`
	MalformedExhaustedReason string         `json:"malformed_exhausted_reason,omitempty"`
	ToolSurfaceNarrowed      bool           `json:"tool_surface_narrowed"`
	FallbackParses           int            `json:"fallback_parses"`
	FallbackFormats          map[string]int `json:"fallback_formats,omitempty"`
	ArgumentsRepaired        int            `json:"arguments_repaired"`
	DuplicateIDsRefused      int            `json:"duplicate_ids_refused"`
	ReasoningReclassified    int            `json:"reasoning_reclassified"`
	PrefillDisproved         int            `json:"prefill_disproved"`
	UnknownKinds             int            `json:"unknown_kinds"`
	UnknownToolErrors        int            `json:"unknown_tool_errors"`
	DisabledToolErrors       int            `json:"disabled_tool_errors"`
	InvalidArgErrors         int            `json:"invalid_arg_errors"`
	ExecutionErrors          int            `json:"execution_errors"`
	Panicked                 int            `json:"panicked"`
	MalformedReasons         map[string]int `json:"malformed_reasons,omitempty"`
}

// ManviTelemetry is the complete white-box Go telemetry block recorded in
// every episode alongside the standard bench/results/ row fields.
type ManviTelemetry struct {
	Compactions CompactionTelemetry `json:"compactions"`
	PolicyRungs map[string]int      `json:"policy_rungs"`
	PolicyRules map[string]int      `json:"policy_rules"`
	Effort      EffortTelemetry     `json:"effort"`
	SubAgents   SubAgentTelemetry   `json:"sub_agents"`
	Bus         BusSnapshot         `json:"bus"`
	Loop        LoopTelemetry       `json:"loop"`
	ToolCalls   ToolCallTelemetry   `json:"tool_calls"`
}

// SubAgentMeter accumulates usage from sub-agent dispatches within an episode.
type SubAgentMeter struct {
	mu          sync.Mutex
	invocations int
	steps       int
	total       devcouncil.SubAgentUsage
}

// Add records one sub-agent usage sample.
func (m *SubAgentMeter) Add(u devcouncil.SubAgentUsage) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invocations++
	m.total.Add(u)
}

// Record records one sub-agent result, capturing both steps and token/cost usage.
func (m *SubAgentMeter) Record(res devcouncil.SubAgentResult) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invocations++
	m.steps += res.Steps
	m.total.Add(res.Usage)
}

// Snapshot returns the accumulated sub-agent telemetry.
func (m *SubAgentMeter) Snapshot() SubAgentTelemetry {
	if m == nil {
		return SubAgentTelemetry{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return SubAgentTelemetry{
		Invocations:  m.invocations,
		Steps:        m.steps,
		PromptTokens: m.total.InputTokens,
		OutputTokens: m.total.OutputTokens,
		CostNanoUSD:  m.total.CostNanoUSD,
	}
}

// Attach registers passive bus listeners for PreStep, ToolsDispatching, and
// TurnStopping onto loopBus without altering loop control flow.
func (b *BusTelemetry) Attach(loopBus *bus.Bus) error {
	if b == nil || loopBus == nil {
		return nil
	}
	if _, err := bus.OnWaterfall(loopBus, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
		b.preSteps.Add(1)
		return next(e)
	}); err != nil {
		return err
	}
	if _, err := bus.OnSerial(loopBus, func(_ context.Context, e *agent.ToolsDispatching) error {
		b.toolsDispatch.Add(1)
		if e != nil {
			b.dispatchedCalls.Add(int64(e.Calls))
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := bus.OnSerial(loopBus, func(_ context.Context, _ *agent.TurnStopping) error {
		b.turnStopping.Add(1)
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// Snapshot returns the current bus listener counts.
func (b *BusTelemetry) Snapshot() BusSnapshot {
	if b == nil {
		return BusSnapshot{}
	}
	return BusSnapshot{
		PreStepCount:          b.preSteps.Load(),
		ToolsDispatchingCount: b.toolsDispatch.Load(),
		DispatchedCalls:       b.dispatchedCalls.Load(),
		TurnStoppingCount:     b.turnStopping.Load(),
	}
}

// CollectTelemetry extracts Go-internal metrics from agent.Outcome,
// session.Log, BusTelemetry, and SubAgentMeter. It also returns the tool
// error count and first 8 error snippets for the standard row fields.
func CollectTelemetry(
	outcome agent.Outcome,
	log *session.Log,
	busStats *BusTelemetry,
	subMeter *SubAgentMeter,
) (ManviTelemetry, int, []string) {
	tel := ManviTelemetry{
		PolicyRungs: map[string]int{},
		PolicyRules: map[string]int{},
		Effort: EffortTelemetry{
			From:   outcome.EffortFrom,
			To:     outcome.EffortTo,
			Raised: outcome.EffortRaised,
		},
		SubAgents: subMeter.Snapshot(),
		Bus:       busStats.Snapshot(),
		Loop: LoopTelemetry{
			Denied:                   outcome.Denied,
			Qualified:                outcome.Qualified,
			Repeated:                 outcome.Repeated,
			Stalled:                  outcome.Stalled,
			NoProgressSteps:          outcome.NoProgressSteps,
			BudgetSpent:              outcome.BudgetSpent,
			TruncatedBySteps:         outcome.TruncatedBySteps,
			TruncatedByTokens:        outcome.TruncatedByTokens,
			FinalTruncated:           outcome.FinalTruncated,
			FinalEmpty:               outcome.FinalEmpty,
			ContextOverflowed:        outcome.ContextOverflowed,
			Malformed:                outcome.Malformed,
			MalformedExhausted:       outcome.MalformedExhausted,
			MalformedExhaustedReason: outcome.MalformedExhaustedReason,
			ToolSurfaceNarrowed:      outcome.ToolSurfaceNarrowed,
			Panicked:                 outcome.Panicked,
			Decoding:                 outcome.Decoding,
			Mutated:                  outcome.Mutated,
			WroteCount:               len(outcome.Wrote),
			Bounces:                  outcome.Bounces,
			BouncesExhausted:         outcome.BouncesExhausted,
			SensorVerdict:            string(outcome.Sensor),
		},
		ToolCalls: ToolCallTelemetry{
			MalformedCalls:           outcome.Malformed,
			MalformedExhausted:       outcome.MalformedExhausted,
			MalformedExhaustedReason: outcome.MalformedExhaustedReason,
			ToolSurfaceNarrowed:      outcome.ToolSurfaceNarrowed,
			Panicked:                 outcome.Panicked,
		},
	}

	var (
		toolErrors          int
		errSamples          []string
		malformedEvents     int
		decodingEventsFound bool
		unknownKindSet      = map[string]struct{}{}
		unknownKindsMore    int
	)
	if log != nil {
		for _, ev := range log.Events() {
			switch ev.Type {
			case session.ToolResultCompacted:
				tel.Compactions.ToolResultsCompacted++
			case session.HistoryEvicted:
				tel.Compactions.HistoriesEvicted++
			case session.ContextOverflow:
				tel.Compactions.ContextOverflows++
			case session.PolicyDenied:
				var d session.DenialData
				if err := json.Unmarshal(ev.Data, &d); err == nil {
					rung := normalizeRung(d.Severity, "denied")
					tel.PolicyRungs[rung]++
					if d.Rule != "" {
						tel.PolicyRules[d.Rule]++
					}
				} else {
					tel.PolicyRungs["denied"]++
				}
			case session.PolicyQualified:
				var q session.QualificationData
				if err := json.Unmarshal(ev.Data, &q); err == nil {
					rung := normalizeRung(q.Severity, "qualified")
					tel.PolicyRungs[rung]++
					if q.Rule != "" {
						tel.PolicyRules[q.Rule]++
					}
				} else {
					tel.PolicyRungs["qualified"]++
				}
			case session.GrantApplied:
				tel.PolicyRungs["grant_applied"]++
			case session.ToolActivated:
				tel.Loop.ToolActivations++
			case session.ToolDeactivated:
				tel.Loop.ToolDeactivations++
			case session.MalformedToolCall:
				malformedEvents++
				var m session.MalformedCallData
				reason := "malformed"
				if err := json.Unmarshal(ev.Data, &m); err == nil && strings.TrimSpace(m.Reason) != "" {
					reason = strings.TrimSpace(m.Reason)
				}
				if tel.ToolCalls.MalformedReasons == nil {
					tel.ToolCalls.MalformedReasons = map[string]int{}
				}
				tel.ToolCalls.MalformedReasons[reason]++
			case session.MalformedRecovery:
				var r session.MalformedRecoveryData
				if err := json.Unmarshal(ev.Data, &r); err == nil {
					switch strings.TrimSpace(strings.ToLower(r.Action)) {
					case "narrow_surface", "narrowed", "narrow_tool_surface":
						tel.ToolCalls.ToolSurfaceNarrowed = true
						tel.Loop.ToolSurfaceNarrowed = true
					case "exhausted", "abort":
						tel.ToolCalls.MalformedExhausted = true
						tel.Loop.MalformedExhausted = true
						if tel.ToolCalls.MalformedExhaustedReason == "" && r.Reason != "" {
							tel.ToolCalls.MalformedExhaustedReason = r.Reason
							tel.Loop.MalformedExhaustedReason = r.Reason
						}
					}
				}
			case session.DecodingCompensated:
				decodingEventsFound = true
				var d session.DecodingData
				if err := json.Unmarshal(ev.Data, &d); err == nil {
					if d.FallbackFormat != "" {
						tel.ToolCalls.FallbackParses++
						if tel.ToolCalls.FallbackFormats == nil {
							tel.ToolCalls.FallbackFormats = map[string]int{}
						}
						tel.ToolCalls.FallbackFormats[d.FallbackFormat]++
					}
					if d.ArgumentsRepaired {
						tel.ToolCalls.ArgumentsRepaired++
					}
					if d.DuplicateIDsRefused {
						tel.ToolCalls.DuplicateIDsRefused++
					}
					if d.ReasoningReclassified {
						tel.ToolCalls.ReasoningReclassified++
					}
					if d.PrefillDisproved {
						tel.ToolCalls.PrefillDisproved++
					}
					for _, k := range d.UnknownKinds {
						if k != "" {
							unknownKindSet[k] = struct{}{}
						}
					}
					unknownKindsMore += d.UnknownKindsMore
				}
			case session.VerifyReport:
				var vr session.VerifyReportData
				if err := json.Unmarshal(ev.Data, &vr); err == nil && len(vr.GateFindings) > 0 {
					if tel.Loop.GateFindings == nil {
						tel.Loop.GateFindings = map[string]int{}
					}
					for gate, count := range vr.GateFindings {
						tel.Loop.GateFindings[gate] += count
					}
				}
			case session.ToolResult:
				var r session.ToolResultData
				if err := json.Unmarshal(ev.Data, &r); err == nil && r.IsError {
					toolErrors++
					tel.ToolCalls.ExecutionErrors++
					if len(errSamples) < 8 {
						msg := strings.TrimSpace(r.Text)
						if len(msg) > 200 {
							msg = msg[:200]
						}
						errSamples = append(errSamples, msg)
					}
				}
			}
		}
	}
	if malformedEvents > tel.ToolCalls.MalformedCalls {
		tel.ToolCalls.MalformedCalls = malformedEvents
	}
	if decodingEventsFound {
		tel.ToolCalls.UnknownKinds = len(unknownKindSet) + unknownKindsMore
	}
	// Backfill from outcome.Decoding when session.Log did not carry
	// DecodingCompensated events (for example, unit tests or synthetic outcomes).
	dec := outcome.Decoding
	if dec.FallbackFormat != "" && tel.ToolCalls.FallbackParses == 0 {
		tel.ToolCalls.FallbackParses = 1
		if tel.ToolCalls.FallbackFormats == nil {
			tel.ToolCalls.FallbackFormats = map[string]int{}
		}
		tel.ToolCalls.FallbackFormats[dec.FallbackFormat] = 1
	}
	if dec.ArgumentsRepaired && tel.ToolCalls.ArgumentsRepaired == 0 {
		tel.ToolCalls.ArgumentsRepaired = 1
	}
	if dec.DuplicateIDsRefused && tel.ToolCalls.DuplicateIDsRefused == 0 {
		tel.ToolCalls.DuplicateIDsRefused = 1
	}
	if dec.ReasoningReclassified && tel.ToolCalls.ReasoningReclassified == 0 {
		tel.ToolCalls.ReasoningReclassified = 1
	}
	if dec.PrefillDisproved && tel.ToolCalls.PrefillDisproved == 0 {
		tel.ToolCalls.PrefillDisproved = 1
	}
	if outcomeUnknown := len(dec.UnknownKinds) + dec.UnknownKindsMore; outcomeUnknown > tel.ToolCalls.UnknownKinds {
		tel.ToolCalls.UnknownKinds = outcomeUnknown
	}
	return tel, toolErrors, errSamples
}

func normalizeRung(severity, fallback string) string {
	s := strings.TrimSpace(strings.ToLower(severity))
	if s == "" {
		return fallback
	}
	return s
}
