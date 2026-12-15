package devcouncil

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// Canonical completeness reason codes emitted across code-graph and navigation
// tool envelopes.
const (
	completenessReasonTruncated       = "truncated"
	completenessReasonWalkIncomplete  = "walk_incomplete"
	completenessReasonUnrecordedSites = "unrecorded_sites"
	completenessReasonStaleIndex      = "stale_index"
	completenessReasonIndexDegraded   = "index_degraded"
	completenessReasonSourceWithheld  = "source_withheld"
)

const staleIndexDegradedNote = "the index is older than the working tree; these answers describe code as it was at the last build"

// graphCompleteness is the structured completeness summary attached to partial
// code-graph and navigation envelopes. It is nil (and omitted from JSON) on
// clean, complete answers.
type graphCompleteness struct {
	Reasons             []string `json:"reasons,omitempty"`
	IndexDegradedReason string   `json:"index_degraded_reason,omitempty"`
}

// graphCompletenessReport is the finalized completeness verdict for a single
// graph or navigation tool answer.
type graphCompletenessReport struct {
	// Partial is true whenever any completeness gap or redaction occurred.
	Partial bool
	// Stale is true when the index is behind the working tree.
	Stale bool
	// Summary is nil on clean answers so "completeness" is omitted from JSON.
	Summary *graphCompleteness
	// Notes carries full sanitized detail for the JSON envelope's "degraded" key.
	Notes []string
	// ResultDegraded carries short canonical summaries for tools.Result.Degraded
	// so the TUI inspector and session log stay concise and readable.
	ResultDegraded []string
}

// graphCompletenessCollector accumulates completeness signals from a DevMap
// JSON tree walk, index status, read-gate redactions, and legacy navigation
// qualification notes.
type graphCompletenessCollector struct {
	truncated           bool
	walkIncomplete      bool
	walkNotes           []string
	unrecordedSites     int
	stale               bool
	hasStaleNote        bool
	indexDegraded       bool
	indexDegradedReason string
	withheld            graphWithheld
	sourceWithheldNote  bool
	extraNotes          []string
	extraResultNotes    []string
}

// observeNode inspects a decoded DevMap JSON object for completeness fields
// during the single walkGraphTree pass.
func (c *graphCompletenessCollector) observeNode(node map[string]any) {
	if v, ok := node["truncated"].(bool); ok && v {
		c.truncated = true
	}
	if v, ok := node["walk_incomplete"]; ok && completenessValueTruthy(v) {
		c.walkIncomplete = true
		if note := completenessNoteText(v); note != "" {
			c.walkNotes = append(c.walkNotes, note)
		}
	}
	if v, ok := node["coverage_gap"]; ok && completenessValueTruthy(v) {
		c.walkIncomplete = true
		if note := completenessNoteText(v); note != "" {
			c.walkNotes = append(c.walkNotes, note)
		}
	}
	if v, ok := node["unrecorded_sites"]; ok {
		if n := countCompletenessItems(v); n > 0 {
			c.unrecordedSites += n
		}
	}
}

// observeIndex records staleness and index-level degradation from devmap.Status.
func (c *graphCompletenessCollector) observeIndex(status *devmap.Status) {
	if status == nil {
		return
	}
	if !status.IsFresh {
		c.stale = true
	}
	if status.DegradedReason != nil {
		if reason := strings.TrimSpace(*status.DegradedReason); reason != "" {
			c.indexDegraded = true
			c.indexDegradedReason = WithholdCallSiteSamples(reason)
		}
	}
}

// observeWithheld records read-gate source excerpt and call-site sample
// withholdings.
func (c *graphCompletenessCollector) observeWithheld(w graphWithheld) {
	c.withheld.excerpts += w.excerpts
	c.withheld.samples += w.samples
}

// observeNotes ingests DevMap and navigation qualification notes (used by
// payload() in navigate.go), mapping recognized clauses onto canonical reason
// codes and concise tools.Result.Degraded summaries while preserving the full
// sanitized notes for the JSON envelope.
func (c *graphCompletenessCollector) observeNotes(notes []string, stale bool) {
	if stale {
		c.stale = true
	}
	for _, raw := range notes {
		clean := strings.TrimSpace(WithholdCallSiteSamples(raw))
		if clean == "" {
			continue
		}
		lower := strings.ToLower(clean)
		switch {
		case strings.HasPrefix(clean, partialAnswerPrefix) || strings.Contains(lower, "walk incomplete") || strings.Contains(lower, "walk_incomplete"):
			c.walkIncomplete = true
			c.walkNotes = append(c.walkNotes, clean)
		case strings.Contains(lower, "suppressed by the budget") || strings.Contains(lower, "beyond the first") || strings.Contains(lower, "truncated"):
			c.truncated = true
			c.extraNotes = append(c.extraNotes, clean)
		case strings.Contains(lower, "older than the working tree") || strings.Contains(lower, "index is stale"):
			c.stale = true
			c.hasStaleNote = true
			c.extraNotes = append(c.extraNotes, clean)
		case strings.Contains(lower, "unrecorded"):
			c.unrecordedSites = max(c.unrecordedSites, 1)
			c.extraNotes = append(c.extraNotes, clean)
		case strings.Contains(lower, "repo map degraded") || strings.Contains(lower, "index is degraded"):
			c.indexDegraded = true
			if c.indexDegradedReason == "" {
				c.indexDegradedReason = clean
			}
			c.extraNotes = append(c.extraNotes, clean)
		case strings.Contains(lower, "withheld"):
			c.sourceWithheldNote = true
			c.extraNotes = append(c.extraNotes, clean)
			c.extraResultNotes = append(c.extraResultNotes, clipLine(clean, 100))
		default:
			c.extraNotes = append(c.extraNotes, clean)
			c.extraResultNotes = append(c.extraResultNotes, clipLine(clean, 100))
		}
	}
}

// report finalizes canonical reasons, full sanitized envelope notes, and short
// canonical tools.Result.Degraded summaries.
func (c *graphCompletenessCollector) report() graphCompletenessReport {
	var reasons []string
	var notes []string
	var resultDegraded []string

	if c.truncated {
		reasons = append(reasons, completenessReasonTruncated)
		if !hasTruncationExtraNote(c.extraNotes) {
			notes = append(notes, "code graph answer was truncated")
		}
		resultDegraded = append(resultDegraded, "code graph answer truncated")
	}
	if c.walkIncomplete {
		reasons = append(reasons, completenessReasonWalkIncomplete)
		if len(c.walkNotes) > 0 {
			notes = append(notes, c.walkNotes...)
		} else {
			notes = append(notes, "code graph walk did not complete")
		}
		resultDegraded = append(resultDegraded, "code graph walk incomplete")
	}
	if c.unrecordedSites > 0 {
		reasons = append(reasons, completenessReasonUnrecordedSites)
		if !hasUnrecordedExtraNote(c.extraNotes) {
			notes = append(notes, fmt.Sprintf("%d unrecorded site(s) omitted from code graph answer", c.unrecordedSites))
		}
		resultDegraded = append(resultDegraded, fmt.Sprintf("%d unrecorded site(s) in code graph", c.unrecordedSites))
	}
	if c.stale {
		reasons = append(reasons, completenessReasonStaleIndex)
		if !c.hasStaleNote {
			notes = append(notes, staleIndexDegradedNote)
		}
		resultDegraded = append(resultDegraded, "code graph index is stale")
	}
	if c.indexDegraded || c.indexDegradedReason != "" {
		reasons = append(reasons, completenessReasonIndexDegraded)
		if c.indexDegradedReason != "" && !hasDegradedExtraNote(c.extraNotes) {
			notes = append(notes, "index is degraded: "+c.indexDegradedReason)
		} else if c.indexDegradedReason == "" && !hasDegradedExtraNote(c.extraNotes) {
			notes = append(notes, "index is degraded")
		}
		resultDegraded = append(resultDegraded, "code graph index is degraded")
	}
	if c.withheld.total() > 0 || c.sourceWithheldNote {
		reasons = append(reasons, completenessReasonSourceWithheld)
		wNotes := c.withheld.notes()
		notes = append(notes, wNotes...)
		resultDegraded = append(resultDegraded, wNotes...)
	}

	notes = append(notes, c.extraNotes...)
	resultDegraded = append(resultDegraded, c.extraResultNotes...)

	notes = cleanDegradedNotes(notes)
	resultDegraded = cleanDegradedNotes(resultDegraded)
	if len(resultDegraded) == 0 && len(notes) > 0 {
		for _, n := range notes {
			resultDegraded = append(resultDegraded, clipLine(n, 100))
		}
		resultDegraded = cleanDegradedNotes(resultDegraded)
	}

	partial := len(reasons) > 0 || len(notes) > 0
	var summary *graphCompleteness
	if len(reasons) > 0 || c.indexDegradedReason != "" {
		summary = &graphCompleteness{
			Reasons:             reasons,
			IndexDegradedReason: c.indexDegradedReason,
		}
	}
	return graphCompletenessReport{
		Partial:        partial,
		Stale:          c.stale,
		Summary:        summary,
		Notes:          notes,
		ResultDegraded: resultDegraded,
	}
}

func hasTruncationExtraNote(notes []string) bool {
	for _, n := range notes {
		lower := strings.ToLower(n)
		if strings.Contains(lower, "suppressed by the budget") || strings.Contains(lower, "beyond the first") || strings.Contains(lower, "truncated") {
			return true
		}
	}
	return false
}

func hasUnrecordedExtraNote(notes []string) bool {
	for _, n := range notes {
		if strings.Contains(strings.ToLower(n), "unrecorded") {
			return true
		}
	}
	return false
}

func hasDegradedExtraNote(notes []string) bool {
	for _, n := range notes {
		lower := strings.ToLower(n)
		if strings.Contains(lower, "repo map degraded") || strings.Contains(lower, "index is degraded") {
			return true
		}
	}
	return false
}

// countJSONValueItems parses a polymorphic JSON value (array or non-negative
// integer) and returns the number of items it represents. Shared by
// writeimpact.go and graph_completeness.go.
func countJSONValueItems(raw jsontext.Value) int {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0
	}
	return countCompletenessItems(v)
}

// countCompletenessItems counts items in a decoded polymorphic JSON value
// (array length or positive integer count).
func countCompletenessItems(v any) int {
	switch val := v.(type) {
	case []any:
		return len(val)
	case float64:
		if val > 0 {
			return int(val)
		}
	case int:
		if val > 0 {
			return val
		}
	case int64:
		if val > 0 {
			return int(val)
		}
	}
	return 0
}

// jsonValueTruthy reports whether a polymorphic JSON completeness flag (bool,
// non-empty string, or non-empty collection) indicates incompleteness. Shared
// by writeimpact.go and graph_completeness.go.
func jsonValueTruthy(raw jsontext.Value) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	return completenessValueTruthy(v)
}

// completenessValueTruthy reports whether a decoded JSON value represents a
// truthy completeness gap.
func completenessValueTruthy(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return strings.TrimSpace(val) != ""
	case []any:
		for _, elem := range val {
			if completenessValueTruthy(elem) {
				return true
			}
		}
		return false
	case map[string]any:
		for _, elem := range val {
			if completenessValueTruthy(elem) {
				return true
			}
		}
		return false
	}
	return false
}

// completenessNoteText extracts a sanitized human-readable note from a decoded
// walk_incomplete or coverage_gap value. Boolean flags return "" because they
// carry no prose detail beyond the reason code.
func completenessNoteText(v any) string {
	switch val := v.(type) {
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return ""
		}
		return WithholdCallSiteSamples(trimmed)
	case []any, map[string]any:
		if !completenessValueTruthy(val) {
			return ""
		}
		return WithholdCallSiteSamples(sanitizeNoteValue(val))
	}
	return ""
}
