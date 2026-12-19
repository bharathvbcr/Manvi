package main

import (
	"encoding/json"
	"fmt"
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

type turnDecodingCounters struct {
	malformedCalls           int
	malformedExhausted       bool
	malformedExhaustedReason string
	toolSurfaceNarrowed      bool
	fallbackParses           int
	fallbackFormats          map[string]int
	argumentsRepaired        int
	duplicateIDsRefused      int
	reasoningReclassified    int
	prefillDisproved         int
	unknownKinds             int
	panicked                 int
	malformedReasons         map[string]int
}

func collectTurnDecodingCounters(outcome agent.Outcome, events []session.Event) turnDecodingCounters {
	c := turnDecodingCounters{
		malformedCalls:           outcome.Malformed,
		malformedExhausted:       outcome.MalformedExhausted,
		malformedExhaustedReason: outcome.MalformedExhaustedReason,
		toolSurfaceNarrowed:      outcome.ToolSurfaceNarrowed,
		panicked:                 outcome.Panicked,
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
			if c.malformedReasons == nil {
				c.malformedReasons = map[string]int{}
			}
			c.malformedReasons[reason]++
		case session.MalformedRecovery:
			var r session.MalformedRecoveryData
			if err := json.Unmarshal(ev.Data, &r); err == nil {
				switch strings.TrimSpace(strings.ToLower(r.Action)) {
				case "narrow_surface", "narrowed", "narrow_tool_surface":
					c.toolSurfaceNarrowed = true
				case "exhausted", "abort":
					c.malformedExhausted = true
					if c.malformedExhaustedReason == "" && r.Reason != "" {
						c.malformedExhaustedReason = r.Reason
					}
				}
			}
		case session.DecodingCompensated:
			decodingEventsFound = true
			var d session.DecodingData
			if err := json.Unmarshal(ev.Data, &d); err == nil {
				if d.FallbackFormat != "" {
					c.fallbackParses++
					if c.fallbackFormats == nil {
						c.fallbackFormats = map[string]int{}
					}
					c.fallbackFormats[d.FallbackFormat]++
				}
				if d.ArgumentsRepaired {
					c.argumentsRepaired++
				}
				if d.DuplicateIDsRefused {
					c.duplicateIDsRefused++
				}
				if d.ReasoningReclassified {
					c.reasoningReclassified++
				}
				if d.PrefillDisproved {
					c.prefillDisproved++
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
	if malformedEvents > c.malformedCalls {
		c.malformedCalls = malformedEvents
	}
	if decodingEventsFound {
		c.unknownKinds = len(unknownKindSet) + unknownKindsMore
	}
	dec := outcome.Decoding
	if dec.FallbackFormat != "" && c.fallbackParses == 0 {
		c.fallbackParses = 1
		if c.fallbackFormats == nil {
			c.fallbackFormats = map[string]int{}
		}
		c.fallbackFormats[dec.FallbackFormat] = 1
	}
	if dec.ArgumentsRepaired && c.argumentsRepaired == 0 {
		c.argumentsRepaired = 1
	}
	if dec.DuplicateIDsRefused && c.duplicateIDsRefused == 0 {
		c.duplicateIDsRefused = 1
	}
	if dec.ReasoningReclassified && c.reasoningReclassified == 0 {
		c.reasoningReclassified = 1
	}
	if dec.PrefillDisproved && c.prefillDisproved == 0 {
		c.prefillDisproved = 1
	}
	if outcomeUnknown := len(dec.UnknownKinds) + dec.UnknownKindsMore; outcomeUnknown > c.unknownKinds {
		c.unknownKinds = outcomeUnknown
	}
	return c
}

// runSummaryEvent builds the wire-only versioned run.summary event emitted once
// at headless turn completion (including errored turns) with authoritative step,
// tool, decoding, token, and cost totals matching in-process outcome accounting.
func runSummaryEvent(outcome agent.Outcome, turnEvents []session.Event, usage ui.Event, model string) ui.Event {
	dec := collectTurnDecodingCounters(outcome, turnEvents)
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
		MalformedCalls:           dec.malformedCalls,
		MalformedExhausted:       dec.malformedExhausted,
		MalformedExhaustedReason: dec.malformedExhaustedReason,
		ToolSurfaceNarrowed:      dec.toolSurfaceNarrowed,
		FallbackParses:           dec.fallbackParses,
		FallbackFormats:          dec.fallbackFormats,
		ArgumentsRepaired:        dec.argumentsRepaired,
		DuplicateIDsRefused:      dec.duplicateIDsRefused,
		ReasoningReclassified:    dec.reasoningReclassified,
		PrefillDisproved:         dec.prefillDisproved,
		UnknownKinds:             dec.unknownKinds,
		Panicked:                 dec.panicked,
		MalformedReasons:         dec.malformedReasons,
	}
}
