package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The repo-navigation tools.
//
// Every code-graph operation is exposed as its own single-purpose
// devcouncil_code_<op> tool (see codegraph.go for the 14 devmap query/CLI
// operations and devcouncil_code_dead below). Only explore and impact stay
// core when a navigator is attached; all other operations stay Extended in
// tools.GroupNav for per-tool lazy activation.

func (r *Registry) navigationTools() []tools.Tool {
	return append(r.codeGraphTools(), tools.Tool{
		ReadOnly:  true,
		Extended:  true,
		Group:     tools.GroupNav,
		Schema:    schema("devcouncil_code_dead", "List symbols with no discovered callers. Each carries a confidence and, where one applies, the reason it is exempt — a symbol reached only through a build tag, a registry, or reflection looks callerless to any static analyser.", `{"type":"object","properties":{"include_exempt":{"type":"boolean","description":"include symbols already judged exempt (default false)"}}}`),
		Handler:   r.codeDead,
		Batchable: true,
	})
}

// CodeMapConfigured reports whether a navigator is attached at all.
//
// Asked by the prompt assembler, which has to decide whether to tell the model
// to navigate by the code graph. The alternative was for the assembler to reach
// into these dependencies itself, which would have put a second reader of
// "is there a map" outside the package that owns the answer — and the two would
// have disagreed the first time either changed.
func (r *Registry) CodeMapConfigured() bool { return r.deps.Map != nil }

// navigator returns the client, or an error phrased as the unavailability it is.
func (r *Registry) navigator() (*devmap.Client, error) {
	if r.deps.Map == nil {
		return nil, fmt.Errorf("the code index is not configured; run `manvi map build` and set MANVI_MAP_BINARY")
	}
	return r.deps.Map, nil
}

// graphReady scopes the call's status reads and refuses an index that cannot
// answer, returning the context the query must run under.
//
// Both halves are one function so no call site can have one without the other:
// Available and the freshness check inside the query are then a single
// `devmap status` process rather than two or three, and the verdict is a
// call's own — never one taken before an edit and served after it.
func graphReady(ctx context.Context, client *devmap.Client) (context.Context, error) {
	ctx = devmap.WithCall(ctx)
	if _, err := client.Available(ctx); err != nil {
		return ctx, err
	}
	return ctx, nil
}

func (r *Registry) codeDead(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		IncludeExempt bool `json:"include_exempt"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	client, err := r.navigator()
	if err != nil {
		return unavailable("dead-code analysis", err)
	}
	// Availability is checked before the query, not after an empty result. An
	// unbuilt index returns an empty list, and "no dead code" is a conclusion
	// somebody would act on.
	ctx, err = graphReady(ctx, client)
	if err != nil {
		return unavailable("dead-code analysis", err)
	}

	result, err := client.Dead(ctx)
	if err != nil {
		return unavailable("dead-code analysis", err)
	}

	type candidate struct {
		Path       string  `json:"path"`
		Symbol     string  `json:"symbol"`
		Confidence float64 `json:"confidence"`
		Exempt     bool    `json:"exempt,omitempty"`
		Reason     string  `json:"exemption_reason,omitempty"`
	}
	var out []candidate
	exempt := 0
	for _, item := range result.Items {
		reason := ""
		if item.ExemptionReason != nil {
			reason = *item.ExemptionReason
		}
		if item.IsExempt || reason != "" {
			exempt++
			if !args.IncludeExempt {
				continue
			}
		}
		out = append(out, candidate{
			Path: item.FilePath, Symbol: item.Name,
			Confidence: item.Confidence, Exempt: item.IsExempt, Reason: reason,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Confidence > out[j].Confidence })

	degraded := append([]string(nil), result.Degraded...)
	if !args.IncludeExempt && exempt > 0 {
		degraded = append(degraded, fmt.Sprintf(
			"%d candidate(s) with an exemption reason were omitted; pass include_exempt to see them", exempt))
	}
	return payload(map[string]any{
		"candidates": out,
		"count":      len(out),
		"guidance": "A candidate is not a deletion. Reflection, build tags, registries, " +
			"route tables, and generated code all look callerless to a static analyser — " +
			"confirm with a second independent signal before removing anything.",
	}, degraded, result.Stale)
}

// payload renders a navigation answer, always carrying its qualifications.
//
// The qualifications are devmap's own sentences, and a walk_incomplete note
// quotes receiver text from source. Every one passes through
// WithholdCallSiteSamples here, the single exit of this file's answers, so no
// navigation tool can carry a sample to the model by way of "degraded". (Other
// readers of devmap prose, the verify record and the test-selection caveat,
// use DevmapNoteText, which ends in the same function.)
func payload(body map[string]any, degraded []string, stale bool) tools.Result {
	clean := make([]string, len(degraded))
	for i, note := range degraded {
		clean[i] = WithholdCallSiteSamples(note)
	}
	degraded = dedupe(clean)
	if stale {
		body["stale"] = true
	}
	if len(degraded) > 0 {
		body["degraded"] = degraded
	}
	// Stated in the body as well as in the fields, because the model reads the
	// text. A shorter answer that reads as a complete one is the failure mode
	// these tools exist to avoid.
	if len(degraded) > 0 {
		body["answer_is_partial"] = true
	}
	raw, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		return tools.Errorf("rendering the answer: %v", err)
	}
	return tools.Result{Text: string(raw), Degraded: degraded}
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
