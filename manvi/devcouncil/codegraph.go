package devcouncil

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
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
				`"depth":{"type":"integer","minimum":1,"maximum":8,"description":"walk depth, default 2 (explore, impact, trace, affected, blast, suspects)"},`+
				`"budget":{"type":"integer","minimum":1,"maximum":20000,"description":"token budget, default 3000 (explore, impact, trace, affected, ask_evidence, skeleton, literals, doc_drift, preview)"}`+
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

func (r *Registry) codeQuery(ctx context.Context, call tools.Call) tools.Result {
	var args codeQueryArgs
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	client, err := r.navigator()
	if err != nil {
		return unavailable("code graph", err)
	}
	var res devmap.AdvancedResult
	if isExtendedCodeKind(args.Kind) {
		cliArgs, stdinContent, valErr := extendedCodeArgs(client.Root, args)
		if valErr != nil {
			return tools.Errorf("%v", valErr)
		}
		res, err = runExtendedCodeCLI(ctx, client, args.Kind, cliArgs, stdinContent)
		if err != nil {
			return unavailable("code graph "+args.Kind, err)
		}
	} else {
		q, valErr := codeQueryFor(args.Kind, args.Query, args.To, args.Targets, args.Depth, args.Budget)
		if valErr != nil {
			return tools.Errorf("%v", valErr)
		}
		res, err = client.Advanced(devmap.WithCall(ctx), q)
		if err != nil {
			return unavailable("code graph "+args.Kind, err)
		}
	}
	data, withheld, err := withholdGraphSources(res.Data, func(path string) string { return r.readRefusal(path) })
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	data, shared, err := hoistSharedEnvelopeFields(data)
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	if len(data) > maxCodeAnswerBytes {
		return tools.Errorf("the %s answer is %d bytes after redaction, past the %d-byte bound; "+
			"ask again with a smaller budget or depth", args.Kind, len(data), maxCodeAnswerBytes)
	}
	body := map[string]any{"kind": args.Kind, "answer": jsontext.Value(data)}
	var notes []string
	stale := false
	if res.Index != nil {
		body["index_generation"] = res.Index.GenerationID
		stale = !res.Index.IsFresh
	}
	notes = append(notes, withheld.notes()...)
	if shared != nil {
		body["shared_envelope"] = shared
	}
	result := payload(body, notes, stale)
	if notice := r.staleIndexNotice(res.Index); notice != "" {
		return withLeadingField(result, "index_notice", notice)
	}
	return result
}

// withLeadingField puts a string field first in a payload's JSON object.
//
// payload renders its map in key order, which would leave a field named for its
// importance in the middle of the answer. A stale-index notice is read before
// the answer or not at all, so it is spliced ahead of the rest. A result that
// is an error, or whose text is not an indented object, is returned as it is:
// the notice then is not shown, but the answer is not corrupted.
func withLeadingField(res tools.Result, key, value string) tools.Result {
	const open = "{\n"
	if res.IsError || !strings.HasPrefix(res.Text, open) {
		return res
	}
	name, err := json.Marshal(key)
	if err != nil {
		return res
	}
	text, err := json.Marshal(value)
	if err != nil {
		return res
	}
	res.Text = open + "  " + string(name) + ": " + string(text) + ",\n" + res.Text[len(open):]
	return res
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
		return raw, nil, nil
	}
	shared["note"] = "each of these was identical in every sub-envelope of the answer and is removed from each"
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, nil, err
	}
	return out, shared, nil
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

// codeQueryFor validates the model's arguments into the bounded query, applying
// this tool's defaults before devmap's own validation runs.
func codeQueryFor(kind, query, to string, targets []string, depth, budget int) (devmap.AdvancedQuery, error) {
	if devmap.QueryKind(kind) != devmap.QueryAskEvidence {
		if depth == 0 {
			depth = 2
		}
		if depth < 1 || depth > codeMaxDepth {
			return devmap.AdvancedQuery{}, fmt.Errorf("depth must be in 1..%d, got %d", codeMaxDepth, depth)
		}
	}
	if budget == 0 {
		budget = codeDefaultBudget
	}
	if budget < 1 || budget > codeMaxBudget {
		return devmap.AdvancedQuery{}, fmt.Errorf("budget must be in 1..%d, got %d", codeMaxBudget, budget)
	}
	q := devmap.AdvancedQuery{Kind: devmap.QueryKind(kind), Query: strings.TrimSpace(query), To: strings.TrimSpace(to),
		Targets: targets, Depth: depth, Budget: budget}
	switch q.Kind {
	case devmap.QueryExplore, devmap.QueryImpact, devmap.QueryTrace, devmap.QueryAffected, devmap.QueryAskEvidence:
	default:
		return devmap.AdvancedQuery{}, fmt.Errorf(
			"kind must be one of explore, impact, trace, affected, ask_evidence, blast, suspects, skeleton, literals, doc_drift, routes, api_impact, cypher, or preview; got %q", kind)
	}
	if err := devmap.ValidateAdvancedQuery(q); err != nil {
		return devmap.AdvancedQuery{}, err
	}
	return q, nil
}

func isExtendedCodeKind(kind string) bool {
	switch kind {
	case "blast", "suspects", "skeleton", "literals", "doc_drift", "routes", "api_impact", "cypher", "preview":
		return true
	default:
		return false
	}
}

func safeCodeArg(name, value string, allowDash bool) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if !utf8.ValidString(trimmed) || strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%s contains invalid Unicode or NUL", name)
	}
	if !allowDash && strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%s must not start with '-'", name)
	}
	return trimmed, nil
}

func extendedKindSupportsDepth(kind string) bool {
	switch kind {
	case "blast", "suspects":
		return true
	default:
		return false
	}
}

func extendedKindSupportsBudget(kind string) bool {
	switch kind {
	case "skeleton", "literals", "doc_drift", "preview":
		return true
	default:
		return false
	}
}

func extendedCodeArgs(root string, args codeQueryArgs) (cliArgs []string, stdinContent string, err error) {
	if !isExtendedCodeKind(args.Kind) {
		return nil, "", fmt.Errorf("unsupported kind %q", args.Kind)
	}
	depth := args.Depth
	if extendedKindSupportsDepth(args.Kind) {
		if depth == 0 {
			depth = 2
		}
		if depth < 1 || depth > codeMaxDepth {
			return nil, "", fmt.Errorf("depth must be in 1..%d, got %d", codeMaxDepth, depth)
		}
	} else if depth != 0 {
		return nil, "", fmt.Errorf("%s takes no depth, got %d", args.Kind, depth)
	}
	budget := args.Budget
	if extendedKindSupportsBudget(args.Kind) {
		if budget == 0 {
			budget = codeDefaultBudget
		}
		if budget < 1 || budget > codeMaxBudget {
			return nil, "", fmt.Errorf("budget must be in 1..%d, got %d", codeMaxBudget, budget)
		}
	} else if budget != 0 {
		return nil, "", fmt.Errorf("%s takes no budget, got %d", args.Kind, budget)
	}
	if args.Limit < 0 || args.Limit > 500 {
		return nil, "", fmt.Errorf("limit must be in 1..500, got %d", args.Limit)
	}
	if args.MinConfidence < 0 || args.MinConfidence > 1 {
		return nil, "", fmt.Errorf("min_confidence must be in 0..1, got %v", args.MinConfidence)
	}

	query, err := safeCodeArg("query", args.Query, args.Kind == "literals")
	if err != nil {
		return nil, "", err
	}
	since, err := safeCodeArg("since", args.Since, false)
	if err != nil {
		return nil, "", err
	}
	at, err := safeCodeArg("at", args.At, false)
	if err != nil {
		return nil, "", err
	}
	file, err := safeCodeArg("file", args.File, false)
	if err != nil {
		return nil, "", err
	}
	route, err := safeCodeArg("route", args.Route, false)
	if err != nil {
		return nil, "", err
	}
	filter, err := safeCodeArg("filter", args.Filter, false)
	if err != nil {
		return nil, "", err
	}
	var targets []string
	for _, t := range args.Targets {
		tok, err := safeCodeArg("targets", t, false)
		if err != nil {
			return nil, "", err
		}
		if tok != "" {
			targets = append(targets, tok)
		}
	}

	base := []string{"--root", root, "--json"}
	switch args.Kind {
	case "blast":
		if since == "" && at == "" {
			return nil, "", fmt.Errorf("blast requires since or at")
		}
		if since != "" && at != "" {
			return nil, "", fmt.Errorf("blast accepts either since or at, not both")
		}
		out := append([]string{"blast"}, base...)
		if since != "" {
			out = append(out, "--since", since)
		}
		if at != "" {
			out = append(out, "--at", at)
		}
		if depth > 0 {
			out = append(out, "--depth", strconv.Itoa(depth))
		}
		return out, "", nil
	case "suspects":
		if query == "" || since == "" {
			return nil, "", fmt.Errorf("suspects requires query (symptom) and since")
		}
		out := append([]string{"suspects"}, base...)
		out = append(out, "--since", since)
		if depth > 0 {
			out = append(out, "--depth", strconv.Itoa(depth))
		}
		return append(out, query), "", nil
	case "skeleton":
		if file == "" {
			file = query
		}
		if file == "" {
			return nil, "", fmt.Errorf("skeleton requires file (or query)")
		}
		out := append([]string{"skeleton"}, base...)
		out = append(out, "--budget", strconv.Itoa(budget), file)
		return out, "", nil
	case "literals":
		if query == "" {
			return nil, "", fmt.Errorf("literals requires query")
		}
		out := append([]string{"literals"}, base...)
		if args.Exact {
			out = append(out, "--exact")
		}
		out = append(out, "--budget", strconv.Itoa(budget), "--", query)
		return out, "", nil
	case "doc_drift":
		out := append([]string{"doc-drift"}, base...)
		out = append(out, "--budget", strconv.Itoa(budget))
		return append(out, targets...), "", nil
	case "routes":
		if filter == "" {
			filter = query
		}
		out := append([]string{"routes"}, base...)
		if filter != "" {
			out = append(out, "--filter", filter)
		}
		return out, "", nil
	case "api_impact":
		if route == "" {
			route = query
		}
		if route == "" {
			return nil, "", fmt.Errorf("api_impact requires route (or query)")
		}
		out := append([]string{"api-impact"}, base...)
		return append(out, route), "", nil
	case "cypher":
		if query == "" {
			return nil, "", fmt.Errorf("cypher requires query")
		}
		out := append([]string{"cypher"}, base...)
		if args.Limit > 0 {
			out = append(out, "--limit", strconv.Itoa(args.Limit))
		}
		return append(out, query), "", nil
	case "preview":
		if file == "" {
			return nil, "", fmt.Errorf("preview requires file")
		}
		if args.Content == "" {
			return nil, "", fmt.Errorf("preview requires content")
		}
		if !utf8.ValidString(args.Content) || strings.ContainsRune(args.Content, 0) {
			return nil, "", fmt.Errorf("content contains invalid Unicode or NUL")
		}
		if len(args.Content) > 512<<10 {
			return nil, "", fmt.Errorf("preview content exceeds 512 KiB")
		}
		out := append([]string{"preview"}, base...)
		out = append(out, "--file", file, "--content", "-", "--budget", strconv.Itoa(budget))
		if args.MinConfidence > 0 {
			out = append(out, "--min-confidence", strconv.FormatFloat(args.MinConfidence, 'f', -1, 64))
		}
		return out, args.Content, nil
	default:
		return nil, "", fmt.Errorf("unsupported kind %q", args.Kind)
	}
}

func validateExtendedStatus(status *devmap.Status, kind string) error {
	if status == nil {
		return fmt.Errorf("devmap status is missing")
	}
	if status.HostContractVersion != 1 {
		return fmt.Errorf("devmap host contract %d is unsupported; this build requires 1", status.HostContractVersion)
	}
	if !status.ReaderReady || !status.QueryReady {
		return fmt.Errorf("devmap query is not ready (schema_relation=%q reader_ready=%t query_ready=%t)",
			status.SchemaRelation, status.ReaderReady, status.QueryReady)
	}
	if strings.TrimSpace(status.DBPath) == "" || status.GenerationID <= 0 {
		return fmt.Errorf("devmap status lacks a concrete snapshot identity (db_path=%q generation_id=%d)",
			status.DBPath, status.GenerationID)
	}
	if raw, exists := status.Capabilities[kind]; exists {
		available, ok := raw.(bool)
		if !ok || !available {
			return fmt.Errorf("devmap capability %q is disabled; this operation is unavailable", kind)
		}
	}
	return nil
}

func runExtendedCodeCLI(ctx context.Context, client *devmap.Client, kind string, cliArgs []string, stdinContent string) (devmap.AdvancedResult, error) {
	timeout := client.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	before, err := client.Status(runCtx)
	if err != nil {
		return devmap.AdvancedResult{}, fmt.Errorf("check %s readiness: %w", kind, err)
	}
	if err := validateExtendedStatus(before, kind); err != nil {
		return devmap.AdvancedResult{}, err
	}

	// #nosec G204 -- client.Binary is the operator-configured devmap binary; cliArgs are validated above.
	cmd := exec.CommandContext(runCtx, client.Binary, cliArgs...)
	cmd.Dir = client.Root
	cmd.Env = childenv.Inherit()
	if kind == "preview" {
		cmd.Stdin = strings.NewReader(stdinContent)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", err, detail)
		}
		return devmap.AdvancedResult{}, err
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 || !jsontext.Value(raw).IsValid() {
		return devmap.AdvancedResult{}, fmt.Errorf("devmap %s returned invalid JSON", kind)
	}

	status, err := client.Status(runCtx)
	if err != nil {
		return devmap.AdvancedResult{}, fmt.Errorf("qualify %s result with index status: %w", kind, err)
	}
	if err := validateExtendedStatus(status, kind); err != nil {
		return devmap.AdvancedResult{}, err
	}
	if status.DBPath != before.DBPath || status.GenerationID != before.GenerationID {
		return devmap.AdvancedResult{}, fmt.Errorf("devmap index changed during %s (before db=%q generation=%d; after db=%q generation=%d); the answer cannot be qualified atomically",
			kind, before.DBPath, before.GenerationID, status.DBPath, status.GenerationID)
	}
	return devmap.AdvancedResult{
		Data:  append([]byte(nil), raw...),
		Index: status,
	}, nil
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
	var walk func(v any, parent, inheritedPath string)
	walk = func(v any, parent, inheritedPath string) {
		switch node := v.(type) {
		case map[string]any:
			// Judged first, from the object as devmap wrote it: nothing below
			// may have touched a path key before the gate reads it.
			path := nodePath(node)
			if path == "" && parent != "evidence" {
				path = inheritedPath
			}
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
			// Only devmap's prose fields are rewritten. Identity keys (id,
			// symbol_name, qualified_name, name, nodes) and content keys
			// (sourceKeys) are never run through the sanitizer: a symbol whose
			// name or body mentions "call site" is data, and the path gate
			// already judges its content.
			for key, child := range node {
				if proseKeys[key] {
					var replaced int
					node[key], replaced = withholdProse(child)
					withheld.samples += replaced
				}
			}
			for name, child := range node {
				walk(child, name, path)
			}
		case []any:
			for _, child := range node {
				walk(child, parent, inheritedPath)
			}
		}
	}
	walk(root, "", "")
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
// file_path, path, source_file (an unresolved call site), and file (a
// SkeletonReport). The gate reads a path from these, so no redaction may
// rewrite their values.
var pathKeys = []string{"file_path", "path", "source_file", "file"}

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
