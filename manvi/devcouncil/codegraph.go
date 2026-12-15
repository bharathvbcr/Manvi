package devcouncil

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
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
			"Ask the code graph (5 core devmap operations): "+
				"explore (definitions+source+callers+callees+blast), impact (inbound callers), "+
				"trace (how query reaches to), affected (tests reachable from targets), "+
				"and ask_evidence (ranked files+edges+tests for a behavior question). "+
				"Every answer says what it left out (truncated, walk_incomplete, unresolved namesakes). "+
				"Source can be older than the file; when they disagree, the file wins.",
			`{"type":"object","properties":{`+
				`"kind":{"type":"string","enum":["explore","impact","trace","affected","ask_evidence"]},`+
				`"query":{"type":"string","description":"symbol, file, or behavior question"},`+
				`"to":{"type":"string","description":"trace destination"},`+
				`"targets":{"type":"array","items":{"type":"string"},"description":"files or symbols (affected)"},`+
				`"depth":{"type":"integer","minimum":1,"maximum":8,"description":"walk depth, default 2"},`+
				`"budget":{"type":"integer","minimum":1,"maximum":20000,"description":"token budget, default 3000"}`+
				`},"required":["kind"],"additionalProperties":false}`),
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

func (r *Registry) codeExtendedTool() tools.Tool {
	return tools.Tool{
		Schema: schema("devcouncil_code_extended",
			"Run specialized CLI-backed devmap code-graph operations: "+
				"blast (downstream symbols/tests from --since or --at), "+
				"suspects (commits since --since that could cause symptom query), "+
				"skeleton (signatures+spans for file), literals (string constant sites), "+
				"doc_drift (stale markdown refs), routes (HTTP routes+callers), "+
				"api_impact (callers+risk for route), cypher (bounded openCypher query), "+
				"preview (unsaved edit impact for file+content), "+
				"access (read/write access provenance for symbol or file), "+
				"writers (writer set for symbol, field, or global), "+
				"and clones (duplicated symbol bodies, optionally only groups touching file). "+
				"Every answer says what it left out (truncated, walk_incomplete, unresolved namesakes, unrecorded_sites): "+
				"an empty list on a truncated answer or non-zero unrecorded_sites is not 'read-only' or 'nothing exists'.",
			`{"type":"object","properties":{`+
				`"kind":{"type":"string","enum":["blast","suspects","skeleton","literals","doc_drift","routes","api_impact","cypher","preview","access","writers","clones"]},`+
				`"query":{"type":"string","description":"symptom, symbol, field, file, literal, route, or Cypher query"},`+
				`"targets":{"type":"array","items":{"type":"string"},"description":"files or symbols (doc_drift)"},`+
				`"since":{"type":"string","description":"base revision for blast or suspects"},`+
				`"at":{"type":"string","description":"path:line or path:start-end for blast"},`+
				`"file":{"type":"string","description":"repo-relative file path (skeleton, preview; optional filter for clones)"},`+
				`"content":{"type":"string","description":"candidate unsaved file content (preview)"},`+
				`"route":{"type":"string","description":"HTTP route path or VERB /path (api_impact)"},`+
				`"filter":{"type":"string","description":"optional route filter (routes)"},`+
				`"exact":{"type":"boolean","description":"exact match flag (literals)"},`+
				`"limit":{"type":"integer","minimum":1,"maximum":500,"description":"row limit (cypher, access, writers)"},`+
				`"min_confidence":{"type":"number","minimum":0,"maximum":1,"description":"minimum edge confidence (preview)"},`+
				`"depth":{"type":"integer","minimum":1,"maximum":8,"description":"walk depth, default 2"},`+
				`"budget":{"type":"integer","minimum":1,"maximum":20000,"description":"token budget, default 3000"}`+
				`},"required":["kind"],"additionalProperties":false}`),
		ReadOnly:  true,
		Extended:  true,
		Group:     tools.GroupNav,
		Handler:   r.codeExtendedQuery,
		Batchable: true,
	}
}

func (r *Registry) codeExtendedQuery(ctx context.Context, call tools.Call) tools.Result {
	var args codeQueryArgs
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if !isExtendedCodeKind(args.Kind) {
		return tools.Errorf("kind must be one of blast, suspects, skeleton, literals, doc_drift, routes, api_impact, cypher, preview, access, writers, or clones; got %q", args.Kind)
	}
	return r.codeQuery(ctx, call)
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

// extendedReadTarget is the file an extended query reads, when it names one,
// so a withheld path is refused before DevMap is asked about it. skeleton and
// preview name the file in file. access and writers send query to DevMap, as
// a path, a symbol, or path::symbol, and fall back to file only when query is
// empty, so the check follows the same order: checking file first let
// {file: allowed, query: withheld} through, because file was authorized and
// query was what ran. A bare symbol matches no path rule and passes.
func extendedReadTarget(q devmapext.Query) string {
	switch q.Kind {
	case devmapext.QuerySkeleton, devmapext.QueryPreview, devmapext.QueryClones:
		return q.File
	case devmapext.QueryAccess, devmapext.QueryWriters:
		operand := q.Query
		if strings.TrimSpace(operand) == "" {
			operand = q.File
		}
		target, _, _ := strings.Cut(operand, "::")
		return strings.TrimSpace(target)
	}
	return ""
}

func (r *Registry) codeQuery(ctx context.Context, call tools.Call) tools.Result {
	var args codeQueryArgs
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Kind) == "" {
		return tools.Errorf("kind is required")
	}
	client, err := r.navigator()
	if err != nil {
		return unavailable("code graph", err)
	}
	var res devmap.AdvancedResult
	if isExtendedCodeKind(args.Kind) {
		q, valErr := extendedCodeQuery(args)
		if valErr != nil {
			return tools.Errorf("%v", valErr)
		}
		if target := extendedReadTarget(q); target != "" {
			if rule := r.readRefusal(target); rule != "" {
				return tools.Result{
					Text:    fmt.Sprintf("code graph %s refused for %s: it is withheld by %s%s", q.Kind, target, rule, withheldRemedy(rule)),
					IsError: true,
					Blocked: true,
					Rule:    rule,
				}
			}
		}
		res, err = runExtendedCodeCLI(ctx, client, q)
		if err != nil {
			if errors.Is(err, devmapext.ErrSubcommandUnsupported) {
				return unsupportedExtendedFallback(args.Kind)
			}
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
	keys := r.graphKeyContract(ctx, client)
	data, withheld, shared, completeness, err := processGraphAnswerWithKeys(res.Data, func(path string) string { return r.readRefusal(path) }, keys)
	if err != nil {
		return unavailable("code graph "+args.Kind, err)
	}
	if len(data) > maxCodeAnswerBytes {
		return tools.Errorf("the %s answer is %d bytes after redaction, past the %d-byte bound; "+
			"ask again with a smaller budget or depth", args.Kind, len(data), maxCodeAnswerBytes)
	}
	var rawNotes []string
	rawNotes = append(rawNotes, withheld.notes()...)
	rawNotes = append(rawNotes, completeness.notes()...)
	var indexDegradedReason string
	if res.Index != nil {
		if !res.Index.IsFresh {
			rawNotes = append(rawNotes, fmt.Sprintf("code index (generation %d) is stale: built before the current working tree", res.Index.GenerationID))
		}
		if res.Index.DegradedReason != nil {
			if reason := strings.TrimSpace(*res.Index.DegradedReason); reason != "" {
				indexDegradedReason = WithholdCallSiteSamples(reason)
				rawNotes = append(rawNotes, fmt.Sprintf("code index is degraded: %s", indexDegradedReason))
			}
		}
	}
	notes := cleanDegradedNotes(rawNotes)
	resp := codeQueryResponse{
		IndexNotice:         r.staleIndexNotice(res.Index),
		Answer:              jsontext.Value(data),
		AnswerIsPartial:     len(notes) > 0,
		Degraded:            notes,
		IndexDegradedReason: indexDegradedReason,
		Kind:                args.Kind,
		SharedEnvelope:      shared,
	}
	if res.Index != nil {
		gen := res.Index.GenerationID
		resp.IndexGeneration = &gen
		resp.Stale = !res.Index.IsFresh
	}
	raw, err := json.Marshal(resp, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		return tools.Errorf("rendering the answer: %v", err)
	}
	return tools.Result{Text: string(raw), Degraded: notes}
}

// codeQueryResponse is the ordered JSON envelope for devcouncil_code.
// IndexNotice is first so a stale-index warning is read before the answer
// without string-splicing serialized JSON.
type codeQueryResponse struct {
	IndexNotice         string         `json:"index_notice,omitempty"`
	Answer              jsontext.Value `json:"answer"`
	AnswerIsPartial     bool           `json:"answer_is_partial,omitzero"`
	Degraded            []string       `json:"degraded,omitempty"`
	IndexDegradedReason string         `json:"index_degraded_reason,omitempty"`
	IndexGeneration     *int           `json:"index_generation,omitempty"`
	Kind                string         `json:"kind"`
	SharedEnvelope      map[string]any `json:"shared_envelope,omitempty"`
	Stale               bool           `json:"stale,omitempty"`
}

func cleanDegradedNotes(notes []string) []string {
	if len(notes) == 0 {
		return nil
	}
	clean := make([]string, len(notes))
	for i, note := range notes {
		clean[i] = WithholdCallSiteSamples(note)
	}
	return dedupe(clean)
}

// sharedEnvelopeFields are the completeness fields devmap repeats on every
// sub-envelope of a composed answer (an explore carries one per definition,
// per direction, and one for the blast radius).
var sharedEnvelopeFields = []string{"source_freshness", "walk_incomplete"}

// envelopeMarker is the key every devmap completeness envelope carries.
const envelopeMarker = "truncated"

// processGraphAnswer runs read-gate source withholding, call-site prose
// sanitization, and shared-envelope hoisting in a single JSON unmarshal, walk,
// and deterministic marshal pass using the compiled-in default key contract.
func processGraphAnswer(raw []byte, refuse func(string) string) ([]byte, graphWithheld, map[string]any, graphCompleteness, error) {
	return processGraphAnswerWithKeys(raw, refuse, defaultGraphKeyContract())
}

func processGraphAnswerWithKeys(raw []byte, refuse func(string) string, keys graphKeyContract) ([]byte, graphWithheld, map[string]any, graphCompleteness, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, graphWithheld{}, nil, graphCompleteness{}, fmt.Errorf("unparseable graph answer: %w", err)
	}
	withheld, envelopes, completeness := walkGraphTree(root, refuse, true, keys.withDefaults())
	shared := hoistEnvelopes(envelopes)
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, graphWithheld{}, nil, graphCompleteness{}, err
	}
	return out, withheld, shared, completeness, nil
}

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
	_, envelopes, _ := walkGraphTree(root, nil, false, defaultGraphKeyContract())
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
			"kind must be one of explore, impact, trace, affected, ask_evidence, blast, suspects, skeleton, literals, doc_drift, routes, api_impact, cypher, preview, access, or writers; got %q", kind)
	}
	if err := devmap.ValidateAdvancedQuery(q); err != nil {
		return devmap.AdvancedQuery{}, err
	}
	return q, nil
}

var extendedCodeBounds = devmapext.Bounds{
	MaxDepth:        codeMaxDepth,
	DefaultBudget:   codeDefaultBudget,
	MaxBudget:       codeMaxBudget,
	MaxLimit:        devmapext.DefaultMaxLimit,
	MaxTargets:      devmapext.DefaultMaxTargets,
	MaxPreviewBytes: devmapext.DefaultMaxPreviewBytes,
}

func isExtendedCodeKind(kind string) bool {
	return devmapext.IsExtendedKind(devmap.QueryKind(kind))
}

func extendedCodeQuery(args codeQueryArgs) (devmapext.Query, error) {
	return devmapext.Validate(devmapext.Query{
		Kind:          devmap.QueryKind(args.Kind),
		Query:         args.Query,
		Targets:       args.Targets,
		Depth:         args.Depth,
		Budget:        args.Budget,
		MinConfidence: args.MinConfidence,
		Since:         args.Since,
		At:            args.At,
		File:          args.File,
		Content:       args.Content,
		Route:         args.Route,
		Filter:        args.Filter,
		Exact:         args.Exact,
		Limit:         args.Limit,
	}, extendedCodeBounds)
}

func extendedCodeArgs(root string, args codeQueryArgs) (cliArgs []string, stdinContent string, err error) {
	q, err := extendedCodeQuery(args)
	if err != nil {
		return nil, "", err
	}
	return devmapext.Args(root, q), q.Content, nil
}

func runExtendedCodeCLI(ctx context.Context, client *devmap.Client, q devmapext.Query) (devmap.AdvancedResult, error) {
	return devmapext.Run(ctx, client, q)
}

// unsupportedExtendedFallback returns a best-effort advisory response when the
// installed devmap binary does not yet support an additive extended subcommand
// (access or writers). It explicitly marks the result partial/unverified and
// never collapses missing support into a read-only claim.
func unsupportedExtendedFallback(kind string) tools.Result {
	note := fmt.Sprintf("installed devmap binary does not support %s queries; state mutations and unrecorded write sites are unverified", kind)
	payload, err := json.Marshal(map[string]any{
		"available":        false,
		"reason":           "subcommand_unsupported",
		"subcommand":       kind,
		"truncated":        false,
		"unrecorded_sites": nil,
		"note":             note,
	}, json.Deterministic(true))
	if err != nil {
		return tools.Errorf("rendering fallback answer: %v", err)
	}
	notes := []string{note}
	resp := codeQueryResponse{
		Answer:          jsontext.Value(payload),
		AnswerIsPartial: true,
		Degraded:        notes,
		Kind:            kind,
	}
	raw, err := json.Marshal(resp, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		return tools.Errorf("rendering fallback envelope: %v", err)
	}
	return tools.Result{Text: string(raw), Degraded: notes}
}

// sourceKeys are the compiled-in fallback envelope fields that carry file
// content when probing an older devmap binary that does not publish
// content_bearing_keys in `devmap --json status`.
// receiver is the raw text of an unbound call's receiver (up to 64 characters of
// source), so it is content: an unresolved_namesakes site names its file in
// source_file. was is the on-disk declaration text prior to a candidate preview
// edit. evidence.source shares a name with source and is provenance;
// resolutionSources below lets it through.
var sourceKeys = []string{"source", "source_span", "source_indent", "signature", "value", "receiver", "was"}

type graphKeyContract struct {
	sourceKeys []string
	pathKeys   []string
}

func defaultGraphKeyContract() graphKeyContract {
	return graphKeyContract{
		sourceKeys: sourceKeys,
		pathKeys:   pathKeys,
	}
}

func (k graphKeyContract) withDefaults() graphKeyContract {
	if len(k.sourceKeys) == 0 {
		k.sourceKeys = sourceKeys
	}
	if len(k.pathKeys) == 0 {
		k.pathKeys = pathKeys
	}
	return k
}

type graphKeyCache struct {
	mu     sync.Mutex
	binary string
	keys   graphKeyContract
	probed bool
}

// graphKeyContract loads content_bearing_keys and path_keys published by
// `devmap --json status` once per binary and adds them to the compiled-in
// defaults, which are all an older binary that omits those fields gets.
func (r *Registry) graphKeyContract(ctx context.Context, client *devmap.Client) graphKeyContract {
	if client == nil || strings.TrimSpace(client.Binary) == "" {
		return defaultGraphKeyContract()
	}
	identity := graphBinaryIdentity(client.Binary)
	r.graphKeys.mu.Lock()
	if r.graphKeys.probed && r.graphKeys.binary == identity {
		keys := r.graphKeys.keys
		r.graphKeys.mu.Unlock()
		return keys
	}
	r.graphKeys.mu.Unlock()

	keys, ok := probeGraphKeyContract(ctx, client)
	if !ok {
		return defaultGraphKeyContract()
	}
	r.graphKeys.mu.Lock()
	r.graphKeys.binary = identity
	r.graphKeys.keys = keys
	r.graphKeys.probed = true
	r.graphKeys.mu.Unlock()
	return keys
}

// graphBinaryIdentity names the devmap executable the cached key contract was
// read from: its path with its size and modification time. The path alone kept
// the old key lists when the binary was replaced in place by one that
// publishes more content-bearing keys. A binary that cannot be inspected is
// identified by its path, as before.
func graphBinaryIdentity(binary string) string {
	info, err := os.Stat(binary)
	if err != nil {
		return binary
	}
	return fmt.Sprintf("%s|%d|%d", binary, info.Size(), info.ModTime().UnixNano())
}

func probeGraphKeyContract(ctx context.Context, client *devmap.Client) (graphKeyContract, bool) {
	timeout := 10 * time.Second
	if client.Timeout > 0 && client.Timeout < timeout {
		timeout = client.Timeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// #nosec G204 -- client.Binary is the operator-configured devmap binary; args are fixed.
	cmd := exec.CommandContext(probeCtx, client.Binary, "--json", "status")
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = client.Root
	cmd.Env = childenv.Inherit()
	stdout := devmapext.NewLimitedBuffer(devmapext.DefaultMaxOutputBytes)
	stderr := devmapext.NewLimitedBuffer(devmapext.DefaultMaxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr, timedOut := proc.RunBounded(probeCtx, func() error {
		err := cmd.Run()
		if cmd.Process != nil {
			proc.KillGroup(cmd.Process.Pid)
		}
		return err
	})
	if timedOut || runErr != nil || stdout.Overflow() {
		return graphKeyContract{}, false
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		return graphKeyContract{}, false
	}
	var doc struct {
		ContentBearingKeys []string `json:"content_bearing_keys"`
		PathKeys           []string `json:"path_keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return graphKeyContract{}, false
	}
	// The published lists add to the compiled-in ones and never replace
	// them. A status answer that left out a key this build already treats as
	// content (or as naming a file) would otherwise switch that protection
	// off: the omitted field would pass the gate unexamined. DevMap's own
	// order comes first, so its precedence between path keys is kept.
	return graphKeyContract{
		sourceKeys: cleanKeyList(append(slices.Clone(doc.ContentBearingKeys), sourceKeys...)),
		pathKeys:   cleanKeyList(append(slices.Clone(doc.PathKeys), pathKeys...)),
	}, true
}

func cleanKeyList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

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
	return withholdGraphSourcesWithKeys(raw, refuse, defaultGraphKeyContract())
}

func withholdGraphSourcesWithKeys(raw []byte, refuse func(string) string, keys graphKeyContract) ([]byte, graphWithheld, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, graphWithheld{}, fmt.Errorf("unparseable graph answer: %w", err)
	}
	withheld, _, _ := walkGraphTree(root, refuse, true, keys.withDefaults())
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, graphWithheld{}, err
	}
	return out, withheld, nil
}

// walkGraphTree performs a single recursive pass over a decoded DevMap JSON
// tree, optionally redacting source excerpts and call-site prose while
// collecting completeness envelopes and completeness gap signals.
func walkGraphTree(root any, refuse func(string) string, redact bool, keys graphKeyContract) (graphWithheld, []map[string]any, graphCompleteness) {
	keys = keys.withDefaults()
	var withheld graphWithheld
	var envelopes []map[string]any
	var completeness graphCompleteness
	var walk func(v any, parent, inheritedPath string)
	walk = func(v any, parent, inheritedPath string) {
		switch node := v.(type) {
		case map[string]any:
			// Prefer the object's own local path key (every modern devmap
			// content-bearing item carries file_path/source_file locally); fall
			// back to the nearest enclosing object's path only for older
			// binaries whose SkeletonReport carried "file" at top level alone.
			// Evidence objects are the exception: their source is a resolution
			// enum checked against a fixed set, and borrowing a path would let
			// a non-enum value through on a readable file's say-so.
			path := nodePathWithKeys(node, keys.pathKeys)
			if path == "" && parent != "evidence" {
				path = inheritedPath
			}
			if redact {
				// Judged first, from the object as devmap wrote it: nothing below
				// may have touched a path key before the gate reads it.
				for _, key := range keys.sourceKeys {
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
			}
			completeness.record(node)
			if _, ok := node[envelopeMarker]; ok {
				envelopes = append(envelopes, node)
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
	return withheld, envelopes, completeness
}

// graphCompleteness aggregates completeness gaps discovered across the root
// and nested DevMap sub-envelopes during walkGraphTree.
type graphCompleteness struct {
	truncated           bool
	walkIncompleteBool  bool
	walkIncompleteNotes []string
	coverageGapBool     bool
	coverageGapNotes    []string
	unrecordedSites     int
}

func (c *graphCompleteness) record(node map[string]any) {
	if v, ok := node["truncated"].(bool); ok && v {
		c.truncated = true
	}
	if raw, ok := node["walk_incomplete"]; ok && raw != nil {
		switch v := raw.(type) {
		case bool:
			if v {
				c.walkIncompleteBool = true
			}
		default:
			c.walkIncompleteNotes = append(c.walkIncompleteNotes, collectProseStrings(v)...)
		}
	}
	if raw, ok := node["coverage_gap"]; ok && raw != nil {
		switch v := raw.(type) {
		case bool:
			if v {
				c.coverageGapBool = true
			}
		default:
			c.coverageGapNotes = append(c.coverageGapNotes, collectProseStrings(v)...)
		}
	}
	if raw, ok := node["unrecorded_sites"]; ok && raw != nil {
		c.unrecordedSites += countUnrecordedSites(raw)
	}
}

func (c graphCompleteness) notes() []string {
	var notes []string
	if c.truncated {
		notes = append(notes, "graph answer was truncated")
	}
	if c.walkIncompleteBool {
		notes = append(notes, "graph walk was incomplete")
	}
	if len(c.walkIncompleteNotes) > 0 {
		walkNotes := slices.Clone(c.walkIncompleteNotes)
		slices.Sort(walkNotes)
		notes = append(notes, walkNotes...)
	}
	if c.coverageGapBool {
		notes = append(notes, "graph answer has a coverage gap")
	}
	if len(c.coverageGapNotes) > 0 {
		gapNotes := slices.Clone(c.coverageGapNotes)
		slices.Sort(gapNotes)
		notes = append(notes, gapNotes...)
	}
	if c.unrecordedSites > 0 {
		notes = append(notes, fmt.Sprintf("%d unrecorded site(s) omitted from the graph answer", c.unrecordedSites))
	}
	return notes
}

func collectProseStrings(v any) []string {
	switch node := v.(type) {
	case string:
		if s := strings.TrimSpace(node); s != "" {
			return []string{s}
		}
	case []any:
		var out []string
		for _, item := range node {
			out = append(out, collectProseStrings(item)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, item := range node {
			out = append(out, collectProseStrings(item)...)
		}
		return out
	}
	return nil
}

func countUnrecordedSites(v any) int {
	switch node := v.(type) {
	case float64:
		if n := int(node); n > 0 {
			return n
		}
	case int:
		if node > 0 {
			return node
		}
	case int64:
		if node > 0 {
			return int(node)
		}
	case uint64:
		if node > 0 {
			return int(node)
		}
	case []any:
		return len(node)
	}
	return 0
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
	return nodePathWithKeys(node, pathKeys)
}

func nodePathWithKeys(node map[string]any, keys []string) string {
	for _, key := range keys {
		if path, _ := node[key].(string); path != "" {
			return path
		}
	}
	return ""
}
