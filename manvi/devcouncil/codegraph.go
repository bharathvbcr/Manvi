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
				"Source can be older than the file; when they disagree, the file wins. "+
				extendedKindsElsewhere+".",
			`{"type":"object","properties":{`+
				`"kind":{"type":"string","enum":`+coreKindEnumJSON()+`},`+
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
		Extended:          r.deps.Map == nil,
		Group:             tools.GroupNav,
		Handler:           r.codeQuery,
		OnValidationError: codeKindValidationError(false),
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
				"clones (duplicated symbol bodies, optionally only groups touching file), "+
				"repo_map (token-budgeted PageRank whole-repository symbol map, optionally boosted by targets as focus_paths), "+
				"and dead (symbols with no discovered callers; pass include_exempt to include exempt symbols). "+
				"Every answer says what it left out (truncated, walk_incomplete, unresolved namesakes, unrecorded_sites): "+
				"an empty list on a truncated answer or non-zero unrecorded_sites is not 'read-only' or 'nothing exists'.",
			`{"type":"object","properties":{`+
				`"kind":{"type":"string","enum":`+extendedKindEnumJSON()+`},`+
				`"query":{"type":"string","description":"symptom, symbol, field, file, literal, route, or Cypher query"},`+
				`"targets":{"type":"array","items":{"type":"string"},"description":"files or symbols (doc_drift, or focus_paths for repo_map)"},`+
				`"since":{"type":"string","description":"base revision for blast or suspects"},`+
				`"at":{"type":"string","description":"path:line or path:start-end for blast"},`+
				`"file":{"type":"string","description":"repo-relative file path (skeleton, preview; optional filter for clones)"},`+
				`"content":{"type":"string","description":"candidate unsaved file content (preview)"},`+
				`"route":{"type":"string","description":"HTTP route path or VERB /path (api_impact)"},`+
				`"filter":{"type":"string","description":"optional route filter (routes)"},`+
				`"exact":{"type":"boolean","description":"exact match flag (literals)"},`+
				`"include_exempt":{"type":"boolean","description":"include symbols already judged exempt (dead, default false)"},`+
				`"limit":{"type":"integer","minimum":1,"maximum":500,"description":"row limit (cypher, access, writers)"},`+
				`"min_confidence":{"type":"number","minimum":0,"maximum":1,"description":"minimum edge confidence (preview, repo_map)"},`+
				`"depth":{"type":"integer","minimum":1,"maximum":8,"description":"walk depth, default 2"},`+
				`"budget":{"type":"integer","minimum":1,"maximum":20000,"description":"token budget, default 3000"}`+
				`},"required":["kind"],"additionalProperties":false}`),
		ReadOnly:          true,
		Extended:          true,
		Group:             tools.GroupNav,
		Handler:           r.codeExtendedQuery,
		OnValidationError: codeKindValidationError(true),
		Batchable:         true,
	}
}

func (r *Registry) codeExtendedQuery(ctx context.Context, call tools.Call) tools.Result {
	var args codeQueryArgs
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if args.Kind == codeDeadKind {
		return r.codeDeadFor(ctx, args.IncludeExempt)
	}
	if !isExtendedCodeKind(args.Kind) {
		return tools.Errorf("kind must be one of %s; got %q", joinKindsWithOr(extendedCodeToolKinds()), args.Kind)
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
	IncludeExempt bool     `json:"include_exempt"`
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
	if args.Kind == codeDeadKind {
		return r.codeDeadFor(ctx, args.IncludeExempt)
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
		q, valErr := codeQueryFor(extendedRouteFrom(ctx), args.Kind, args.Query, args.To, args.Targets, args.Depth, args.Budget)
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
	completeness.observeWithheld(withheld)
	completeness.observeIndex(res.Index)
	report := completeness.report()
	resp := codeQueryResponse{
		IndexNotice:     r.staleIndexNotice(res.Index),
		Answer:          jsontext.Value(data),
		AnswerIsPartial: report.Partial,
		Completeness:    report.Summary,
		Degraded:        report.Notes,
		Kind:            args.Kind,
		SharedEnvelope:  shared,
		Stale:           report.Stale,
	}
	if res.Index != nil {
		gen := res.Index.GenerationID
		resp.IndexGeneration = &gen
	}
	raw, err := json.Marshal(resp, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		return tools.Errorf("rendering the answer: %v", err)
	}
	return tools.Result{Text: string(raw), Degraded: report.ResultDegraded}
}

// codeQueryResponse is the ordered JSON envelope for devcouncil_code.
// Metadata and completeness flags appear before Answer so line slicing or
// head-tail truncation never clips partiality, staleness, or degraded notices.
type codeQueryResponse struct {
	IndexNotice     string             `json:"index_notice,omitempty"`
	Kind            string             `json:"kind"`
	AnswerIsPartial bool               `json:"answer_is_partial,omitzero"`
	Stale           bool               `json:"stale,omitzero"`
	IndexGeneration *int               `json:"index_generation,omitempty"`
	Completeness    *graphCompleteness `json:"completeness,omitempty"`
	Degraded        []string           `json:"degraded,omitempty"`
	SharedEnvelope  map[string]any     `json:"shared_envelope,omitempty"`
	Answer          jsontext.Value     `json:"answer"`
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
func processGraphAnswer(raw []byte, refuse func(string) string) ([]byte, graphWithheld, map[string]any, graphCompletenessCollector, error) {
	return processGraphAnswerWithKeys(raw, refuse, defaultGraphKeyContract())
}

func processGraphAnswerWithKeys(raw []byte, refuse func(string) string, keys graphKeyContract) ([]byte, graphWithheld, map[string]any, graphCompletenessCollector, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, graphWithheld{}, nil, graphCompletenessCollector{}, fmt.Errorf("unparseable graph answer: %w", err)
	}
	withheld, envelopes, completeness := walkGraphTree(root, refuse, true, keys.withDefaults())
	shared := hoistEnvelopes(envelopes)
	out, err := json.Marshal(root, json.Deterministic(true))
	if err != nil {
		return nil, graphWithheld{}, nil, graphCompletenessCollector{}, err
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
// this tool's defaults before devmap's own validation runs. route is how the
// model can reach the extended operations from the step it is in; a refusal of
// a kind devcouncil_code does not run names only what route allows.
func codeQueryFor(route extendedRoute, kind, query, to string, targets []string, depth, budget int) (devmap.AdvancedQuery, error) {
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
	if !isCoreCodeKind(kind) {
		if isExtendedCodeToolKind(kind) {
			return devmap.AdvancedQuery{}, fmt.Errorf(
				"kind %q is an extended code-graph operation, not a core kind (core kinds are %s). %s.",
				kind, joinKindsWithOr(coreCodeToolKinds()), route.hint())
		}
		return devmap.AdvancedQuery{}, fmt.Errorf(
			"kind must be one of %s; got %q. %s.",
			joinKindsWithOr(coreCodeToolKinds()), kind, route.where())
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

// coreCodeKinds is the canonical list of core devmap operations exposed by
// devcouncil_code, in advertised order.
var coreCodeKinds = []devmap.QueryKind{
	devmap.QueryExplore,
	devmap.QueryImpact,
	devmap.QueryTrace,
	devmap.QueryAffected,
	devmap.QueryAskEvidence,
}

// coreCodeToolKinds is devcouncil_code's kind enum in advertised order. The
// schema, validation routing hook, and codeQueryFor error all read it.
func coreCodeToolKinds() []string {
	out := make([]string, 0, len(coreCodeKinds))
	for _, k := range coreCodeKinds {
		out = append(out, string(k))
	}
	return out
}

func isCoreCodeKind(kind string) bool {
	return slices.Contains(coreCodeKinds, devmap.QueryKind(kind))
}

// codeDeadKind is answered by codeDeadFor rather than the devmap CLI, so it
// is not one of devmapext's kinds; devcouncil_code_extended lists it last.
const codeDeadKind = "dead"

// extendedCodeToolKinds is devcouncil_code_extended's kind enum: devmapext's
// list, then dead. The schema, validation routing hook, and refusal all read
// it, so a kind added to devmapext is advertised and routed without touching
// this file.
func extendedCodeToolKinds() []string {
	kinds := devmapext.ExtendedKinds()
	out := make([]string, 0, len(kinds)+1)
	for _, k := range kinds {
		out = append(out, string(k))
	}
	return append(out, codeDeadKind)
}

// isExtendedCodeToolKind reports whether kind is any operation served by
// devcouncil_code_extended, including codeDeadKind.
func isExtendedCodeToolKind(kind string) bool {
	return slices.Contains(extendedCodeToolKinds(), kind)
}

// kindEnumJSON renders a kind list as a JSON array. The kinds are fixed
// lower-case identifiers, so quoting each is the whole encoding.
func kindEnumJSON(kinds []string) string {
	return `["` + strings.Join(kinds, `","`) + `"]`
}

func coreKindEnumJSON() string {
	return kindEnumJSON(coreCodeToolKinds())
}

// extendedKindEnumJSON renders devcouncil_code_extended's kind enum as a JSON array.
func extendedKindEnumJSON() string {
	return kindEnumJSON(extendedCodeToolKinds())
}

// extendedKindsElsewhere is what devcouncil_code says about the operations it
// does not run when it cannot tell what the model may call: in its static
// description, which every profile shares, and in a refusal whose call carries
// no offer (one that did not come through the agent loop) or whose step offered
// neither the extended tool nor a way to activate it. It names no tool, because
// devcouncil_code is core and every profile offers it, while
// devcouncil_code_extended is Extended and the activation tool is DynamicOnly:
// under llm.local.core_tools_only neither is offered, and outside dynamic mode
// the activation tool is not either. A sentence naming them there would send
// the model to "unknown tool" in exactly the profiles where it is already short
// of options (see profile_test.go).
const extendedKindsElsewhere = "Extended graph operations are not kinds of this tool; " +
	"they run on a separate code-graph tool, offered only in some tool profiles"

// codeExtendedToolName is devcouncil_code_extended's name, read off its one
// definition (codeExtendedTool's schema call) rather than written a second
// time. It is a function, not a package variable, because that definition
// reaches the handlers that call it. It reaches a model only through
// extendedRoute's sentences, and only when the step's offer carries the tool or
// can activate it — a run-time fact the source scan in profile_test.go cannot
// see; TestCodeGraphRefusalNamesExactlyTheToolsEachProfileOffers holds that
// rule for every profile instead. Only refusals call it, so rebuilding the
// definition per call costs nothing a successful call pays.
func codeExtendedToolName() string {
	return new(Registry).codeExtendedTool().Schema.Name
}

// extendedRoute is how a model can reach devcouncil_code_extended from the step
// it is in, read from the offer the agent loop attached to the call.
type extendedRoute int

const (
	// extendedUnreachable: the step offered neither the extended tool nor the
	// activation tool (core_tools_only), or the call carries no offer.
	extendedUnreachable extendedRoute = iota
	// extendedOffered: the step's request carried the extended tool (the full
	// static set, or dynamic loading after it was activated).
	extendedOffered
	// extendedActivatable: the extended tool is not offered, but the step
	// offered the activation tool and activating the extended tool would put it
	// in the next request (dynamic loading, with the tool registered on the
	// surface that dispatched the call).
	extendedActivatable
)

// extendedRouteFrom reads the route from the offer on ctx. No offer is
// unreachable: what the model can call is unknown, so nothing is named.
func extendedRouteFrom(ctx context.Context) extendedRoute {
	offer, ok := tools.OfferFrom(ctx)
	switch {
	case !ok:
		return extendedUnreachable
	case offer.Offers(codeExtendedToolName()):
		return extendedOffered
	case offer.CanActivate(codeExtendedToolName()):
		return extendedActivatable
	default:
		return extendedUnreachable
	}
}

// hint is the routing sentence, without its closing period, that tells the
// model where an extended kind runs. It names a tool only when route says the
// model can reach it.
func (route extendedRoute) hint() string {
	switch route {
	case extendedOffered:
		return "Call " + codeExtendedToolName() + " instead"
	case extendedActivatable:
		name := codeExtendedToolName()
		return "Activate " + name + " via " + tools.ActivateToolName + " and call " + name + " instead"
	default:
		return extendedKindsElsewhere
	}
}

// where is the routing sentence, without its closing period, for a kind that
// is not a code-graph kind at all: it says where the extended operations run
// rather than redirecting this call there.
func (route extendedRoute) where() string {
	switch route {
	case extendedOffered:
		return "Extended graph operations run on " + codeExtendedToolName()
	case extendedActivatable:
		return "Extended graph operations run on " + codeExtendedToolName() +
			"; activate it via " + tools.ActivateToolName
	default:
		return extendedKindsElsewhere
	}
}

// codeKindValidationError returns an OnValidationError hook that detects when
// an agent sends an extended kind to devcouncil_code or a core kind to
// devcouncil_code_extended and returns a routing hint while preserving errRes
// for all other schema validation failures. The hint from devcouncil_code names
// the extended tool, and the activation tool, only when the step's offer lets
// the model reach them (extendedRoute); the hint from devcouncil_code_extended
// names devcouncil_code, which is offered wherever the extended tool is, since
// both exist only with a navigator attached and devcouncil_code is then core.
func codeKindValidationError(forExtended bool) func(context.Context, tools.Call, tools.Result) tools.Result {
	return func(ctx context.Context, call tools.Call, errRes tools.Result) tools.Result {
		var args struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return errRes
		}
		kind := strings.TrimSpace(args.Kind)
		if kind == "" {
			return errRes
		}
		if !forExtended && isExtendedCodeToolKind(kind) {
			res := tools.Errorf(
				"kind %q is an extended code-graph operation, not a core %s kind (%s). %s.",
				kind, canonicalCodeTool, joinKindsWithOr(coreCodeToolKinds()), extendedRouteFrom(ctx).hint())
			res.SchemaError = true
			return res
		}
		if forExtended && isCoreCodeKind(kind) {
			res := tools.Errorf(
				"kind %q is a core code-graph operation, not one of this tool's kinds. "+
					"Call %s instead.",
				kind, canonicalCodeTool)
			res.SchemaError = true
			return res
		}
		return errRes
	}
}

// joinKindsWithOr renders "a, b, or c".
func joinKindsWithOr(kinds []string) string {
	if len(kinds) < 2 {
		return strings.Join(kinds, "")
	}
	return strings.Join(kinds[:len(kinds)-1], ", ") + ", or " + kinds[len(kinds)-1]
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
// collecting completeness envelopes for shared-field hoisting and unified
// completeness signals.
func walkGraphTree(root any, refuse func(string) string, redact bool, keys graphKeyContract) (graphWithheld, []map[string]any, graphCompletenessCollector) {
	keys = keys.withDefaults()
	var withheld graphWithheld
	var envelopes []map[string]any
	var completeness graphCompletenessCollector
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
			completeness.observeNode(node)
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
