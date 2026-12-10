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
// One tool with a kind rather than four: every schema is paid for on every
// request and selection accuracy falls as the offered set grows (see
// tools.Tool.Extended), so the graph's questions share a single entry point.
// It answers through DevCouncil's devmap.Client.Advanced — the same bounded,
// generation-qualified query manvi serve already uses — so the agent and the
// workbench ask one owner, not two.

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
				"Every answer says what it left out (truncated, walk_incomplete, unresolved namesakes): "+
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
		// Batchable is set where each tool is defined, never from a list of
		// names beside the registry, so a tool is in a batch because its own
		// definition says so.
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

type codeAnswerPayload struct {
	IndexNotice     string         `json:"index_notice,omitempty"`
	Answer          jsontext.Value `json:"answer"`
	AnswerIsPartial bool           `json:"answer_is_partial,omitempty"`
	Degraded        []string       `json:"degraded,omitempty"`
	IndexGeneration *int           `json:"index_generation,omitempty"`
	Kind            string         `json:"kind"`
	SharedEnvelope  map[string]any `json:"shared_envelope,omitempty"`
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
	q, valErr := codeQueryFromArgs(args)
	if valErr != nil {
		return tools.Errorf("%v", valErr)
	}
	res, err := client.Advanced(devmap.WithCall(ctx), q)
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	sanitizeProse := !producerOmitsReceiverProse(res.Index)
	data, withheld, shared, err := processGraphAnswer(
		res.Data,
		func(path string) string { return r.readRefusal(path) },
		sanitizeProse,
	)
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	if len(data) > maxCodeAnswerBytes {
		return tools.Errorf("the %s answer is %d bytes after redaction, past the %d-byte bound; "+
			"ask again with a smaller budget or depth", args.Kind, len(data), maxCodeAnswerBytes)
	}

	rawNotes := withheld.notes()
	cleanNotes := make([]string, len(rawNotes))
	for i, note := range rawNotes {
		cleanNotes[i] = WithholdCallSiteSamplesFor(res.Index, note)
	}
	degraded := dedupe(cleanNotes)

	resp := codeAnswerPayload{
		IndexNotice:     r.staleIndexNotice(res.Index),
		Answer:          jsontext.Value(data),
		AnswerIsPartial: len(degraded) > 0,
		Degraded:        degraded,
		Kind:            args.Kind,
		SharedEnvelope:  shared,
	}
	if res.Index != nil {
		gen := res.Index.GenerationID
		resp.IndexGeneration = &gen
		resp.Stale = !res.Index.IsFresh
		r.written.noteGeneration(gen)
	}
	encoded, err := json.Marshal(resp, jsontext.WithIndent("  "), jsontext.SpaceAfterColon(true), json.Deterministic(true))
	if err != nil {
		return tools.Errorf("rendering the answer: %v", err)
	}
	return tools.Result{Text: string(encoded), Degraded: degraded}
}

// sharedEnvelopeFields are the completeness fields devmap repeats on every
// sub-envelope of a composed answer (an explore carries one per definition,
// per direction, and one for the blast radius).
var sharedEnvelopeFields = []string{"source_freshness", "walk_incomplete"}

// envelopeMarker is the key every devmap completeness envelope carries.
const envelopeMarker = "truncated"

// hoistSharedEnvelopeFields moves a repeated completeness field to one place.
//
// A field is hoisted only when it can be restored without loss: it occurs at
// least twice, every occurrence has the identical value, and no envelope of the
// answer lacks it (an envelope without walk_incomplete is a walk that did
// complete, and folding the others into a shared value would erase that
// difference). Anything else stays where the producer put it. The returned map
// is nil when nothing was hoisted.
func hoistSharedEnvelopeFields(raw []byte) ([]byte, map[string]any, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, nil, fmt.Errorf("unparseable graph answer: %w", err)
	}
	var envelopes []map[string]any
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			if _, ok := node[envelopeMarker]; ok {
				envelopes = append(envelopes, node)
			}
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(root)
	shared := hoistEnvelopes(envelopes)
	if shared == nil {
		return raw, nil, nil
	}
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, nil, err
	}
	return out, shared, nil
}

func hoistEnvelopes(envelopes []map[string]any) map[string]any {
	shared := map[string]any{}
	for _, field := range sharedEnvelopeFields {
		holders, value, ok := identicalEverywhere(envelopes, field)
		if !ok {
			continue
		}
		for _, holder := range holders {
			delete(holder, field)
		}
		shared[field] = value
	}
	if len(shared) == 0 {
		return nil
	}
	shared["note"] = "each of these was identical in every sub-envelope of the answer and is removed from each"
	return shared
}

// identicalEverywhere reports the envelopes carrying field, and its value, when
// there are at least two, all carry it, and all carry the same value.
func identicalEverywhere(envelopes []map[string]any, field string) ([]map[string]any, any, bool) {
	var first []byte
	var value any
	for _, env := range envelopes {
		v, ok := env[field]
		if !ok {
			return nil, nil, false
		}
		enc, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			return nil, nil, false
		}
		if first == nil {
			first, value = enc, v
		} else if string(enc) != string(first) {
			return nil, nil, false
		}
	}
	if len(envelopes) < 2 {
		return nil, nil, false
	}
	return envelopes, value, true
}

// codeQueryFor validates the core query arguments into a bounded AdvancedQuery.
func codeQueryFor(kind, query, to string, targets []string, depth, budget int) (devmap.AdvancedQuery, error) {
	return codeQueryFromArgs(codeQueryArgs{
		Kind:    kind,
		Query:   query,
		To:      to,
		Targets: targets,
		Depth:   depth,
		Budget:  budget,
	})
}

// codeQueryFromArgs validates all 14 devcouncil_code query kinds into a bounded
// devmap.AdvancedQuery, applying this tool's defaults and upper bounds before
// DevCouncil's own ValidateAdvancedQuery runs.
func codeQueryFromArgs(args codeQueryArgs) (devmap.AdvancedQuery, error) {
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

// sourceKeys are the envelope fields that carry file content. The list is
// maintained here, mirroring the content-bearing key list DevCouncil's
// feat/devmap-ask-evidence work publishes; the pinned devmap (d938f7f8) has no
// such symbol to import, and its own answers are not withheld for any of these.
// receiver is the raw text of an unbound call's receiver (up to 64 characters of
// source), so it is content: an unresolved_namesakes site names its file in
// source_file. evidence.source shares a name with source and is provenance;
// resolutionSources below lets it through.
var sourceKeys = []string{"source", "source_span", "source_indent", "signature", "value", "receiver"}

// resolutionSources are the values of devmap's ResolutionSource
// (devmap-resolve model.rs), which an edge's evidence object carries under
// "source". They say where a resolution came from and hold no file content, so
// they pass the gate; any other value under evidence is still an excerpt.
var resolutionSources = map[string]bool{"Resolver": true, "Stored": true, "Reconstructed": true}

// processGraphAnswer performs read-gate source redaction, optional call-site
// prose sanitization, and shared completeness-envelope hoisting in a single
// JSON unmarshal, tree walk, and deterministic marshal pass.
func processGraphAnswer(raw []byte, refuse func(string) string, sanitizeProse bool) ([]byte, graphWithheld, map[string]any, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, graphWithheld{}, nil, fmt.Errorf("unparseable graph answer: %w", err)
	}
	var withheld graphWithheld
	var envelopes []map[string]any
	var walk func(v any, parent string)
	walk = func(v any, parent string) {
		switch node := v.(type) {
		case map[string]any:
			// Judged first, from the object as devmap wrote it: nothing below
			// may have touched a path key before the gate reads it.
			path := nodePath(node)
			for _, key := range sourceKeys {
				value, ok := node[key].(string)
				if !ok {
					continue
				}
				if parent == "evidence" && key == "source" && resolutionSources[value] {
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
			// Only devmap's prose fields are rewritten (when legacy prose
			// sanitization is active). Identity keys (id, symbol_name,
			// qualified_name, name, nodes) and content keys (sourceKeys) are
			// never run through the sanitizer.
			if sanitizeProse {
				for key, child := range node {
					if proseKeys[key] {
						var replaced int
						node[key], replaced = withholdProse(child)
						withheld.samples += replaced
					}
				}
			}
			if _, ok := node[envelopeMarker]; ok {
				envelopes = append(envelopes, node)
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
	shared := hoistEnvelopes(envelopes)
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, graphWithheld{}, nil, err
	}
	return out, withheld, shared, nil
}

// withholdGraphSources removes every source excerpt the read gate would not let
// the agent read, and every excerpt it cannot attribute to a file.
//
// The envelope is devmap's, passed through so its completeness fields
// (truncated, walk_incomplete, unresolved namesakes) reach the model intact.
// But an excerpt is file content: devcouncil_graph_query withholds a span by
// the same rule, and a second graph tool that passed raw source through would
// be a way round the read gate. An excerpt whose object names no file is
// withheld too — the check cannot run, and a check that cannot run must not
// pass.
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
			path := nodePath(node)
			for _, key := range sourceKeys {
				value, ok := node[key].(string)
				if !ok {
					continue
				}
				if parent == "evidence" && key == "source" && resolutionSources[value] {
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
			for key, child := range node {
				if proseKeys[key] {
					var replaced int
					node[key], replaced = withholdProse(child)
					withheld.samples += replaced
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

// graphWithheld counts what withholdGraphSources removed, by kind: source
// excerpts the read gate refused, and prose strings in which a call-site
// sample was replaced. They are different things to a reader, so they are never
// one number.
type graphWithheld struct {
	excerpts, samples int
}

func (w graphWithheld) total() int { return w.excerpts + w.samples }

// notes are the sentences that tell the model what was left out.
func (w graphWithheld) notes() []string {
	var notes []string
	if w.excerpts > 0 {
		notes = append(notes, fmt.Sprintf("%d source excerpt(s) withheld by the read gate", w.excerpts))
	}
	if w.samples > 0 {
		notes = append(notes, fmt.Sprintf("%d devmap note(s) had a call-site sample withheld", w.samples))
	}
	return notes
}

// proseKeys are the envelope fields in which devmap writes sentences about its
// own answer, taken from the pinned devmap source: walk_incomplete and
// coverage_gap carry the radius notes that quote call-site samples, and the
// rest carry notes the same walk can join into. Each is a string or an array or
// object of strings; every string under one is sanitized.
var proseKeys = map[string]bool{
	"walk_incomplete":          true,
	"coverage_gap":             true,
	"dead_clusters_incomplete": true,
	"note":                     true,
	"notes":                    true,
	"scope_note":               true,
	"degraded_reason":          true,
	"signature_note":           true,
}

// withholdProse sanitizes every string under a prose field and counts the
// strings in which a call-site sample was replaced. Non-string leaves (a
// boolean walk_incomplete) pass as they are.
func withholdProse(v any) (any, int) {
	switch node := v.(type) {
	case string:
		clean := WithholdCallSiteSamples(node)
		if clean == node {
			return clean, 0
		}
		return clean, 1
	case []any:
		replaced := 0
		for i := range node {
			var n int
			node[i], n = withholdProse(node[i])
			replaced += n
		}
		return node, replaced
	case map[string]any:
		replaced := 0
		for k := range node {
			var n int
			node[k], n = withholdProse(node[k])
			replaced += n
		}
		return node, replaced
	}
	return v, 0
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
