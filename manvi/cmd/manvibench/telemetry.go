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
	Denied              int    `json:"denied"`
	Qualified           int    `json:"qualified"`
	Repeated            int    `json:"repeated"`
	Stalled             int    `json:"stalled"`
	NoProgressSteps     int    `json:"no_progress_steps"`
	BudgetSpent         int    `json:"budget_spent"`
	TruncatedBySteps    bool   `json:"truncated_by_steps"`
	TruncatedByTokens   bool   `json:"truncated_by_tokens"`
	FinalTruncated      bool   `json:"final_truncated"`
	FinalEmpty          bool   `json:"final_empty"`
	ContextOverflowed   bool   `json:"context_overflowed"`
	Malformed           int    `json:"malformed"`
	MalformedExhausted  bool   `json:"malformed_exhausted"`
	ToolSurfaceNarrowed bool   `json:"tool_surface_narrowed"`
	Mutated             bool   `json:"mutated"`
	WroteCount          int    `json:"wrote_count"`
	Bounces             int    `json:"bounces"`
	BouncesExhausted    bool   `json:"bounces_exhausted"`
	SensorVerdict       string `json:"sensor_verdict"`
	ToolActivations     int    `json:"tool_activations"`
	ToolDeactivations   int    `json:"tool_deactivations"`
}

// retrievalTelemetry records per-tool and per-arm retrieval dispatch counts
// observed in the episode so paired comparisons can verify that each arm
// exercised its assigned retrieval surface.
type retrievalTelemetry struct {
	Arm            string         `json:"arm,omitempty"`
	DispatchCounts map[string]int `json:"dispatch_counts,omitempty"`
	ArmDispatches  int            `json:"arm_dispatches"`
	GrepDispatches int            `json:"grep_dispatches"`
	AskDispatches  int            `json:"ask_dispatches"`
	PackDispatches int            `json:"pack_dispatches"`
	NavDispatches  int            `json:"nav_dispatches"`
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
	Retrieval   retrievalTelemetry  `json:"retrieval"`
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
			Denied:              outcome.Denied,
			Qualified:           outcome.Qualified,
			Repeated:            outcome.Repeated,
			Stalled:             outcome.Stalled,
			NoProgressSteps:     outcome.NoProgressSteps,
			BudgetSpent:         outcome.BudgetSpent,
			TruncatedBySteps:    outcome.TruncatedBySteps,
			TruncatedByTokens:   outcome.TruncatedByTokens,
			FinalTruncated:      outcome.FinalTruncated,
			FinalEmpty:          outcome.FinalEmpty,
			ContextOverflowed:   outcome.ContextOverflowed,
			Malformed:           outcome.Malformed,
			MalformedExhausted:  outcome.MalformedExhausted,
			ToolSurfaceNarrowed: outcome.ToolSurfaceNarrowed,
			Mutated:             outcome.Mutated,
			WroteCount:          len(outcome.Wrote),
			Bounces:             outcome.Bounces,
			BouncesExhausted:    outcome.BouncesExhausted,
			SensorVerdict:       string(outcome.Sensor),
		},
	}

	var (
		toolErrors int
		errSamples []string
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
			case session.ToolCall:
				var tc session.ToolCallData
				if err := json.Unmarshal(ev.Data, &tc); err == nil {
					recordRetrievalCall(&tel.Retrieval, tc.Name, tc.Arguments)
				}
			case session.ToolResult:
				var r session.ToolResultData
				if err := json.Unmarshal(ev.Data, &r); err == nil && r.IsError {
					toolErrors++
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
	return tel, toolErrors, errSamples
}

func normalizeRung(severity, fallback string) string {
	s := strings.TrimSpace(strings.ToLower(severity))
	if s == "" {
		return fallback
	}
	return s
}

func recordRetrievalCall(r *retrievalTelemetry, name string, rawArgs json.RawMessage) {
	if r == nil || name == "" {
		return
	}
	if r.DispatchCounts == nil {
		r.DispatchCounts = map[string]int{}
	}
	r.DispatchCounts[name]++
	switch name {
	case "devcouncil_grep":
		r.GrepDispatches++
	case "devcouncil_code":
		r.NavDispatches++
		var args struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(rawArgs, &args); err == nil && args.Kind == "ask_evidence" {
			r.AskDispatches++
			r.DispatchCounts["devcouncil_code:ask_evidence"]++
		}
	case "devcouncil_code_extended", "devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context":
		r.NavDispatches++
	case "devmap_ask":
		r.AskDispatches++
		r.NavDispatches++
	case "devmap_context_pack":
		r.PackDispatches++
		r.NavDispatches++
	case "devcouncil_batch":
		var batch struct {
			Calls []struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"calls"`
		}
		if err := json.Unmarshal(rawArgs, &batch); err == nil {
			for _, sub := range batch.Calls {
				if sub.Name != "" && sub.Name != "devcouncil_batch" {
					recordRetrievalCall(r, sub.Name, sub.Arguments)
				}
			}
		}
	}
}

func setRetrievalArmTelemetry(r *retrievalTelemetry, arm string) {
	if r == nil {
		return
	}
	r.Arm = arm
	switch arm {
	case retrievalArmGrep:
		r.ArmDispatches = r.GrepDispatches
	case retrievalArmAsk:
		r.ArmDispatches = r.NavDispatches
	case retrievalArmContextPack:
		r.ArmDispatches = r.PackDispatches
	default:
		r.ArmDispatches = r.GrepDispatches + r.NavDispatches
	}
}
