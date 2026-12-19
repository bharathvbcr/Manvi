package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// usageEvent is the one usage line both faces emit for a finished turn: what
// the turn's own agent spent plus what every sub-agent it dispatched spent,
// totalled, priced, and split by model.
//
// The split is the point. Once a fan-out's children run on models other than
// the parent's, a single token total cannot be turned into money afterwards —
// the same thousand tokens cost several times more on one model than on
// another — so each model's share travels with its own cost, priced step by
// step from that model's own table as the responses arrived.
func usageEvent(own devcouncil.SubAgentUsage, delegated []devcouncil.SubAgentUsage) ui.Event {
	byModel := map[string]devcouncil.SubAgentUsage{}
	var total devcouncil.SubAgentUsage
	for _, u := range append([]devcouncil.SubAgentUsage{own}, delegated...) {
		if !u.Any() {
			continue
		}
		row := byModel[u.Model]
		row.Model = u.Model
		row.Add(u)
		byModel[u.Model] = row
		total.Add(u)
	}
	rows := make([]devcouncil.SubAgentUsage, 0, len(byModel))
	for _, row := range byModel {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Model < rows[j].Model })

	e := ui.Event{
		Kind: ui.KindUsage, At: time.Now().UTC(),
		InputTokens: total.InputTokens, OutputTokens: total.OutputTokens,
		WebSearchRequests:  total.WebSearchRequests,
		CostNanoUSD:        total.CostNanoUSD,
		SettledCostNanoUSD: total.SettledCostNanoUSD,
		PricingSource:      total.PricingSource,
		TaskID:             total.TaskID,
		UnpricedSteps:      total.UnpricedSteps,
		Text:               usageText(total, rows),
	}
	for _, row := range rows {
		e.ByModel = append(e.ByModel, ui.ModelUsage{
			Model:              row.Model,
			InputTokens:        row.InputTokens,
			OutputTokens:       row.OutputTokens,
			ReasoningTokens:    row.ReasoningTokens,
			CacheReadTokens:    row.CacheReadTokens,
			CacheWriteTokens:   row.CacheWriteTokens,
			WebSearchRequests:  row.WebSearchRequests,
			CostNanoUSD:        row.CostNanoUSD,
			SettledCostNanoUSD: row.SettledCostNanoUSD,
			PricingSource:      row.PricingSource,
			UnpricedSteps:      row.UnpricedSteps,
		})
	}
	return e
}

func emitTurnUsage(sink ui.Sink, notes io.Writer, own devcouncil.SubAgentUsage, meter *subAgentMeter) ui.Event {
	var delegated []devcouncil.SubAgentUsage
	var delegatedTotal devcouncil.SubAgentUsage
	if meter != nil {
		delegated = meter.ByModel()
		delegatedTotal = meter.Total()
	}
	usageEv := usageEvent(own, delegated)
	sink.Emit(usageEv)
	if delegatedTotal.Any() && notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi: of that, %d in / %d out was spent by sub-agents\n",
			delegatedTotal.InputTokens, delegatedTotal.OutputTokens)
	}
	return usageEv
}

// usageText is the human half of the usage line: the cost, and where it was
// spent. One model gets one line; several get a line each, so the split is
// readable without the event's JSON.
func usageText(total devcouncil.SubAgentUsage, rows []devcouncil.SubAgentUsage) string {
	switch len(rows) {
	case 0:
		return ""
	case 1:
		return "cost " + costText(total) + " · " + rowText(rows[0], false)
	}
	lines := []string{fmt.Sprintf("cost %s across %d models:", costText(total), len(rows))}
	for _, row := range rows {
		lines = append(lines, rowText(row, true))
	}
	return strings.Join(lines, "\n")
}

func rowText(row devcouncil.SubAgentUsage, withCost bool) string {
	parts := []string{row.Model}
	if withCost {
		parts = append(parts, fmt.Sprintf("%d in / %d out", row.InputTokens, row.OutputTokens))
	}
	if row.CacheReadTokens > 0 || row.CacheWriteTokens > 0 {
		parts = append(parts, fmt.Sprintf("cache %d read / %d written", row.CacheReadTokens, row.CacheWriteTokens))
	}
	if withCost {
		parts = append(parts, costText(row))
	}
	return strings.Join(parts, " · ")
}

// costText renders a cost so that an incomplete one can never be read as the
// bill: steps no price table covered turn it into a lower bound, and a share
// with no priced step at all says so instead of printing $0.00.
func costText(u devcouncil.SubAgentUsage) string {
	switch {
	case u.UnpricedSteps == 0:
		return budget.USD(u.CostNanoUSD)
	case u.CostNanoUSD > 0:
		return fmt.Sprintf("at least %s (%d step(s) unpriced)", budget.USD(u.CostNanoUSD), u.UnpricedSteps)
	default:
		return fmt.Sprintf("unpriced (%d step(s), no price table)", u.UnpricedSteps)
	}
}

// countTurnToolErrors counts session.ToolResult records marked IsError in the
// given turn's session log slice.
func countTurnToolErrors(events []session.Event) int {
	n := 0
	for _, ev := range events {
		if ev.Type != session.ToolResult {
			continue
		}
		var data session.ToolResultData
		if err := json.Unmarshal(ev.Data, &data); err == nil && data.IsError {
			n++
		}
	}
	return n
}

// turnDecodingSummary holds tool-call decoding telemetry aggregated from
// agent.Outcome and the current turn's session.Log events, matching the
// in-process manvibench CollectTelemetry aggregation rules.
type turnDecodingSummary struct {
	MalformedCalls           int
	MalformedExhausted       bool
	MalformedExhaustedReason string
	ToolSurfaceNarrowed      bool
	MalformedReasons         map[string]int
	FallbackParses           int
	FallbackFormats          map[string]int
	ArgumentsRepaired        int
	DuplicateIDsRefused      int
	ReasoningReclassified    int
	PrefillDisproved         int
	UnknownKinds             int
	Panicked                 int
}

func summarizeTurnDecoding(outcome agent.Outcome, events []session.Event) turnDecodingSummary {
	s := turnDecodingSummary{
		MalformedCalls:           outcome.Malformed,
		MalformedExhausted:       outcome.MalformedExhausted,
		MalformedExhaustedReason: outcome.MalformedExhaustedReason,
		ToolSurfaceNarrowed:      outcome.ToolSurfaceNarrowed,
		Panicked:                 outcome.Panicked,
	}

	var (
		malformedEvents     int
		decodingEventsFound bool
		unknownKindSet      = map[string]struct{}{}
		unknownKindsMore    int
	)
	for _, ev := range events {
		switch ev.Type {
		case session.MalformedToolCall:
			malformedEvents++
			var m session.MalformedCallData
			reason := "malformed"
			if err := json.Unmarshal(ev.Data, &m); err == nil && strings.TrimSpace(m.Reason) != "" {
				reason = strings.TrimSpace(m.Reason)
			}
			if s.MalformedReasons == nil {
				s.MalformedReasons = map[string]int{}
			}
			s.MalformedReasons[reason]++
		case session.MalformedRecovery:
			var r session.MalformedRecoveryData
			if err := json.Unmarshal(ev.Data, &r); err == nil {
				switch strings.TrimSpace(strings.ToLower(r.Action)) {
				case "narrow_surface", "narrowed", "narrow_tool_surface":
					s.ToolSurfaceNarrowed = true
				case "exhausted", "abort":
					s.MalformedExhausted = true
					if s.MalformedExhaustedReason == "" && r.Reason != "" {
						s.MalformedExhaustedReason = r.Reason
					}
				}
			}
		case session.DecodingCompensated:
			decodingEventsFound = true
			var d session.DecodingData
			if err := json.Unmarshal(ev.Data, &d); err == nil {
				if d.FallbackFormat != "" {
					s.FallbackParses++
					if s.FallbackFormats == nil {
						s.FallbackFormats = map[string]int{}
					}
					s.FallbackFormats[d.FallbackFormat]++
				}
				if d.ArgumentsRepaired {
					s.ArgumentsRepaired++
				}
				if d.DuplicateIDsRefused {
					s.DuplicateIDsRefused++
				}
				if d.ReasoningReclassified {
					s.ReasoningReclassified++
				}
				if d.PrefillDisproved {
					s.PrefillDisproved++
				}
				for _, k := range d.UnknownKinds {
					if k != "" {
						unknownKindSet[k] = struct{}{}
					}
				}
				unknownKindsMore += d.UnknownKindsMore
			}
		}
	}
	if malformedEvents > s.MalformedCalls {
		s.MalformedCalls = malformedEvents
	}
	if decodingEventsFound {
		s.UnknownKinds = len(unknownKindSet) + unknownKindsMore
	}
	// Backfill from outcome.Decoding when session.Log did not carry
	// DecodingCompensated events (matching CollectTelemetry).
	dec := outcome.Decoding
	if dec.FallbackFormat != "" && s.FallbackParses == 0 {
		s.FallbackParses = 1
		if s.FallbackFormats == nil {
			s.FallbackFormats = map[string]int{}
		}
		s.FallbackFormats[dec.FallbackFormat] = 1
	}
	if dec.ArgumentsRepaired && s.ArgumentsRepaired == 0 {
		s.ArgumentsRepaired = 1
	}
	if dec.DuplicateIDsRefused && s.DuplicateIDsRefused == 0 {
		s.DuplicateIDsRefused = 1
	}
	if dec.ReasoningReclassified && s.ReasoningReclassified == 0 {
		s.ReasoningReclassified = 1
	}
	if dec.PrefillDisproved && s.PrefillDisproved == 0 {
		s.PrefillDisproved = 1
	}
	if outcomeUnknown := len(dec.UnknownKinds) + dec.UnknownKindsMore; outcomeUnknown > s.UnknownKinds {
		s.UnknownKinds = outcomeUnknown
	}
	return s
}

// runSummaryEvent builds the wire-only versioned run.summary event emitted once
// at headless turn completion (or errored turn end) with authoritative step,
// tool, token, cost, and tool-call decoding totals matching in-process outcome
// accounting.
func runSummaryEvent(outcome agent.Outcome, turnEvents []session.Event, usage ui.Event, model string) ui.Event {
	dec := summarizeTurnDecoding(outcome, turnEvents)
	return ui.Event{
		Kind:                     ui.KindRunSummary,
		At:                       time.Now().UTC(),
		SchemaVersion:            ui.RunSummarySchemaVersion,
		Steps:                    outcome.Steps,
		ToolCalls:                outcome.ToolCalls,
		ToolErrors:               countTurnToolErrors(turnEvents),
		InputTokens:              usage.InputTokens,
		OutputTokens:             usage.OutputTokens,
		CostNanoUSD:              usage.CostNanoUSD,
		UnpricedSteps:            usage.UnpricedSteps,
		Model:                    model,
		MalformedCalls:           dec.MalformedCalls,
		MalformedExhausted:       dec.MalformedExhausted,
		MalformedExhaustedReason: dec.MalformedExhaustedReason,
		ToolSurfaceNarrowed:      dec.ToolSurfaceNarrowed,
		MalformedReasons:         dec.MalformedReasons,
		FallbackParses:           dec.FallbackParses,
		FallbackFormats:          dec.FallbackFormats,
		ArgumentsRepaired:        dec.ArgumentsRepaired,
		DuplicateIDsRefused:      dec.DuplicateIDsRefused,
		ReasoningReclassified:    dec.ReasoningReclassified,
		PrefillDisproved:         dec.PrefillDisproved,
		UnknownKinds:             dec.UnknownKinds,
		Panicked:                 dec.Panicked,
	}
}
