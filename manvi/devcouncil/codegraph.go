package devcouncil

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// devcouncil_code is the one graph tool every session with a code map holds.
//
// One tool with a kind rather than fourteen: every schema is paid for on every
// request and selection accuracy falls as the offered set grows (see
// tools.Tool.Extended), so the graph's questions share a single entry point.
// It answers through DevCouncil's devmap.Client.Advanced — the same bounded,
// generation-qualified warm MCP query manvi serve already uses — so the agent
// and the workbench ask one owner, not two.

const (
	// codeDefaultBudget is the token budget devmap spends on one answer when
	// the model names none. Large enough for an explore with its blast radius,
	// small enough that one call cannot fill a local model's window.
	codeDefaultBudget = 3000
	// codeMaxBudget is the most one call may ask for.
	codeMaxBudget = 20000
	// codeMaxDepth bounds the walk; Advanced accepts up to 64, which is a
	// whole-repository answer no turn should pay for unasked.
	codeMaxDepth = 8
	// maxCodeAnswerBytes bounds what reaches the model after redaction.
	maxCodeAnswerBytes = 256 << 10
)

func (r *Registry) codeTool() tools.Tool {
	return tools.Tool{
		Schema: schema("devcouncil_code",
			"Ask the code graph. Supports all 14 devmap operations: "+
				"explore (definitions+source+callers+callees+blast), impact (inbound callers), "+
				"trace (how query reaches to), affected (tests reachable from targets), "+
				"ask_evidence (ranked files+edges+tests for a behavior question), "+
				"blast (downstream symbols/tests from --since or --at), "+
				"suspects (commits since --since that could cause symptom query), "+
				"skeleton (signatures+spans for file), literals (string constant sites), "+
				"doc_drift (stale markdown refs), routes (HTTP routes+callers), "+
				"api_impact (callers+risk for route), cypher (bounded openCypher query), "+
				"and preview (unsaved edit impact for file+content). "+
				"Every answer says what it left out (truncated, walk_incomplete, completeness, unresolved namesakes): "+
				"an empty list on a truncated answer is not 'nothing exists'. The source in an answer can "+
				"be older than the file; when they disagree, the file wins.",
			`{"type":"object","properties":{`+
				`"kind":{"type":"string","enum":["explore","impact","trace","affected","ask_evidence","blast","suspects","skeleton","literals","doc_drift","routes","api_impact","cypher","preview"]},`+
				`"query":{"type":"string","description":"symbol, file, question, symptom, literal, or Cypher query"},`+
				`"to":{"type":"string","description":"trace destination"},`+
				`"targets":{"type":"array","items":{"type":"string"},"description":"files or symbols (affected, doc_drift)"},`+
				`"since":{"type":"string","description":"base revision for blast or suspects"},`+
				`"at":{"type":"string","description":"path:line or path:start-end for blast"},`+
				`"file":{"type":"string","description":"repo-relative file path (skeleton, preview)"},`+
				`"content":{"type":"string","description":"candidate unsaved file content (preview)"},`+
				`"route":{"type":"string","description":"HTTP route path or VERB /path (api_impact)"},`+
				`"filter":{"type":"string","description":"optional route filter (routes)"},`+
				`"exact":{"type":"boolean","description":"exact match flag (literals)"},`+
				`"limit":{"type":"integer","minimum":1,"maximum":500,"description":"row limit (cypher)"},`+
				`"min_confidence":{"type":"number","minimum":0,"maximum":1,"description":"minimum edge confidence (preview)"},`+
				`"depth":{"type":"integer","minimum":1,"maximum":8,"description":"walk depth, default 2"},`+
				`"budget":{"type":"integer","minimum":1,"maximum":20000,"description":"token budget, default 3000"}`+
				`},"required":["kind"]}`),
		ReadOnly: true,
		// Core whenever a navigator is attached: the graph is the first thing
		// an agent should ask, so it is not something to discover and activate.
		// With no navigator it stays Extended and the profiles drop it, which is
		// the rule for a tool that cannot answer.
		Extended: r.deps.Map == nil,
		Group:    tools.GroupNav,
		Handler:  r.codeQuery,
		// Admitted inside devcouncil_batch: a lookup, safe to run concurrently.
		Batchable: true,
	}
}

type codeQueryArgs struct {
	Kind          string   `json:"kind"`
	Query         string   `json:"query"`
	To            string   `json:"to"`
	Targets       []string `json:"targets"`
	Since         string   `json:"since"`
	At            string   `json:"at"`
	File          string   `json:"file"`
	Content       string   `json:"content"`
	Route         string   `json:"route"`
	Filter        string   `json:"filter"`
	Exact         bool     `json:"exact"`
	Limit         int      `json:"limit"`
	MinConfidence float64  `json:"min_confidence"`
	Depth         int      `json:"depth"`
	Budget        int      `json:"budget"`
}

// codeQueryPayload serializes devcouncil_code results with index_notice first
// so a stale-index warning is always read before the graph answer.
type codeQueryPayload struct {
	IndexNotice     string         `json:"index_notice,omitempty"`
	Answer          jsontext.Value `json:"answer"`
	AnswerIsPartial bool           `json:"answer_is_partial,omitempty"`
	Degraded        []string       `json:"degraded,omitempty"`
	IndexGeneration *int           `json:"index_generation,omitempty"`
	Kind            string         `json:"kind"`
	Stale           bool           `json:"stale,omitempty"`
}

func (r *Registry) codeQuery(ctx context.Context, call tools.Call) tools.Result {
	var args codeQueryArgs
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	client, err := r.navigator()
	if err != nil {
		return unavailable("code graph", err)
	}
	q, valErr := codeQueryForArgs(args)
	if valErr != nil {
		return tools.Errorf("%v", valErr)
	}
	res, err := client.Advanced(devmap.WithCall(ctx), q)
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	if res.Index != nil && res.Index.GenerationID > 0 {
		r.lastIndexGen.Store(int64(res.Index.GenerationID))
	}
	data, withheld, err := withholdGraphSources(res.Data, func(path string) string { return r.readRefusal(path) })
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	if len(data) > maxCodeAnswerBytes {
		return tools.Errorf("the %s answer is %d bytes after redaction, past the %d-byte bound; "+
			"ask again with a smaller budget or depth", args.Kind, len(data), maxCodeAnswerBytes)
	}
	out := codeQueryPayload{
		IndexNotice: r.staleIndexNotice(res.Index),
		Kind:        args.Kind,
		Answer:      jsontext.Value(data),
	}
	if res.Index != nil {
		gen := res.Index.GenerationID
		out.IndexGeneration = &gen
		out.Stale = !res.Index.IsFresh
	}
	notes := dedupe(withheld.notes())
	if len(notes) > 0 {
		out.Degraded = notes
		out.AnswerIsPartial = true
	}
	raw, err := json.Marshal(out, jsontext.WithIndent("  "))
	if err != nil {
		return tools.Errorf("rendering the answer: %v", err)
	}
	return tools.Result{Text: string(raw), Degraded: notes}
}

// codeQueryForArgs validates the model's arguments into a bounded
// devmap.AdvancedQuery across all 14 DevMap operations, applying this tool's
// defaults before devmap's own validation runs.
func codeQueryForArgs(args codeQueryArgs) (devmap.AdvancedQuery, error) {
	kind := devmap.QueryKind(args.Kind)
	depth := args.Depth
	switch kind {
	case devmap.QueryExplore, devmap.QueryImpact, devmap.QueryTrace, devmap.QueryAffected:
		if depth == 0 {
			depth = 2
		}
		if depth < 1 || depth > codeMaxDepth {
			return devmap.AdvancedQuery{}, fmt.Errorf("depth must be in 1..%d, got %d", codeMaxDepth, depth)
		}
	case devmap.QueryAskEvidence:
		// ask_evidence takes no depth; ValidateAdvancedQuery enforces depth == 0.
	case devmap.QueryBlast, devmap.QuerySuspects, devmap.QuerySkeleton, devmap.QueryLiterals,
		devmap.QueryDocDrift, devmap.QueryRoutes, devmap.QueryAPIImpact, devmap.QueryCypher, devmap.QueryPreview:
		if depth < 0 || depth > codeMaxDepth {
			return devmap.AdvancedQuery{}, fmt.Errorf("depth must be in 1..%d, got %d", codeMaxDepth, depth)
		}
	default:
		return devmap.AdvancedQuery{}, fmt.Errorf(
			"kind must be one of explore, impact, trace, affected, ask_evidence, blast, suspects, skeleton, literals, doc_drift, routes, api_impact, cypher, or preview; got %q", args.Kind)
	}

	budget := args.Budget
	if budget == 0 {
		budget = codeDefaultBudget
	}
	if budget < 1 || budget > codeMaxBudget {
		return devmap.AdvancedQuery{}, fmt.Errorf("budget must be in 1..%d, got %d", codeMaxBudget, budget)
	}

	q := devmap.AdvancedQuery{
		Kind:          kind,
		Query:         strings.TrimSpace(args.Query),
		To:            strings.TrimSpace(args.To),
		Targets:       args.Targets,
		Depth:         depth,
		Budget:        budget,
		MinConfidence: args.MinConfidence,
		Since:         strings.TrimSpace(args.Since),
		At:            strings.TrimSpace(args.At),
		File:          strings.TrimSpace(args.File),
		Content:       args.Content,
		Route:         strings.TrimSpace(args.Route),
		Filter:        strings.TrimSpace(args.Filter),
		Exact:         args.Exact,
		Limit:         args.Limit,
	}
	if err := devmap.ValidateAdvancedQuery(q); err != nil {
		return devmap.AdvancedQuery{}, err
	}
	return q, nil
}

// codeQueryFor preserves the legacy positional helper signature for unit tests.
func codeQueryFor(kind, query, to string, targets []string, depth, budget int) (devmap.AdvancedQuery, error) {
	return codeQueryForArgs(codeQueryArgs{
		Kind:    kind,
		Query:   query,
		To:      to,
		Targets: targets,
		Depth:   depth,
		Budget:  budget,
	})
}

// withholdGraphSources removes every source excerpt the read gate would not let
// the agent read, and every excerpt it cannot attribute to a file.
//
// The list of content-bearing keys is imported from DevCouncil's shared
// devmap.ContentBearingKeys contract so DevMap and Manvi cannot drift. An
// excerpt whose object names no file is withheld too — the check cannot run,
// and a check that cannot run must not pass.
func withholdGraphSources(raw []byte, refuse func(string) string) ([]byte, graphWithheld, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, graphWithheld{}, fmt.Errorf("unparseable graph answer: %w", err)
	}
	var withheld graphWithheld
	var walk func(v any, parent string)
	walk = func(v any, parent string) {
		switch node := v.(type) {
		case map[string]any:
			// Judged first, from the object as devmap wrote it: nothing below
			// may have touched a path key before the gate reads it.
			path := nodePath(node)
			for _, key := range devmap.ContentBearingKeys {
				value, ok := node[key].(string)
				if !ok {
					continue
				}
				if !devmap.IsContentBearingKey(parent, key, value) {
					continue
				}
				rule := "source not attributable to a file"
				if path != "" {
					rule = refuse(path)
				}
				if rule != "" {
					delete(node, key)
					node["withheld"] = rule
					withheld.excerpts++
				}
			}
			for name, child := range node {
				walk(child, name)
			}
		case []any:
			for _, child := range node {
				walk(child, parent)
			}
		}
	}
	walk(root, "")
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, graphWithheld{}, err
	}
	return out, withheld, nil
}

// graphWithheld counts source excerpts removed by the read gate.
type graphWithheld struct {
	excerpts int
}

func (w graphWithheld) total() int { return w.excerpts }

// notes are the sentences that tell the model what was left out.
func (w graphWithheld) notes() []string {
	if w.excerpts > 0 {
		return []string{fmt.Sprintf("%d source excerpt(s) withheld by the read gate", w.excerpts)}
	}
	return nil
}

// pathKeys are the keys under which an envelope object names its file:
// file_path, path, and source_file (an unresolved call site). The gate reads a
// path from these, so no redaction may rewrite their values.
var pathKeys = []string{"file_path", "path", "source_file"}

func isPathKey(key string) bool { return slices.Contains(pathKeys, key) }

// nodePath is the file an envelope object names, under any of the pathKeys.
func nodePath(node map[string]any) string {
	for _, key := range pathKeys {
		if path, _ := node[key].(string); path != "" {
			return path
		}
	}
	return ""
}
