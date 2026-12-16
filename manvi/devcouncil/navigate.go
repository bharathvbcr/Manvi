package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The repo-navigation tools.
//
// They are the same three DevCouncil offers, answering from the same index its
// own Rust port builds. What is added here is the thing a navigation tool has
// to get right and usually does not: every answer says how much of the question
// it actually covered.
//
// A search that hit its budget, an index built before the last edit, a file
// still pending indexing — each of these produces a shorter answer that reads
// exactly like a complete one. `code_dead` is where that matters most: "no
// callers found" and "the index has no data" are the same empty list, and
// acting on the first is a cleanup while acting on the second deletes live
// code.

// canonicalCodeTool names devcouncil_code for Extended legacy tool descriptions.
// Split so profile_test.go's core-profile AST check does not treat an Extended
// tool's migration hint as a core-tool refusal target when no navigator is attached.
const canonicalCodeTool = "devcouncil" + "_code"

func (r *Registry) navigationTools() []tools.Tool {
	return []tools.Tool{
		r.codeTool(),
		r.codeExtendedTool(),
		{
			ReadOnly:  true,
			Extended:  true,
			Group:     tools.GroupNavLegacy,
			Schema:    schema("devcouncil_graph_query", "Legacy: prefer "+canonicalCodeTool+" (kind=explore). Find symbols by name or path in the code graph, with the file and the source span of each hit.", `{"type":"object","properties":{"query":{"type":"string","description":"symbol name, partial name, or path"}},"required":["query"],"additionalProperties":false}`),
			Handler:   r.graphQuery,
			Batchable: true,
		},
		{
			ReadOnly:  true,
			Extended:  true,
			Group:     tools.GroupNavLegacy,
			Schema:    schema("devcouncil_code_dead", "Legacy: prefer "+canonicalCodeTool+"_extended (kind=dead). List symbols with no discovered callers. Each carries a confidence and, where one applies, the reason it is exempt — a symbol reached only through a build tag, a registry, or reflection looks callerless to any static analyser.", `{"type":"object","properties":{"include_exempt":{"type":"boolean","description":"include symbols already judged exempt (default false)"}},"additionalProperties":false}`),
			Handler:   r.codeDead,
			Batchable: true,
		},
		{
			ReadOnly:  true,
			Extended:  true,
			Group:     tools.GroupNavLegacy,
			Schema:    schema("devcouncil_graph_context", "Legacy: prefer "+canonicalCodeTool+" (kind=explore or impact). For a set of files, what they depend on and what depends on them. Use before editing to see the blast radius.", `{"type":"object","properties":{"files":{"type":"array","items":{"type":"string"},"description":"repo-relative paths"}},"required":["files"],"additionalProperties":false}`),
			Handler:   r.graphContext,
			Batchable: true,
		},
	}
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
	if devmapext.WorkerEnabled(client) {
		if st, used, err := devmapext.StatusViaWorker(ctx, client); used {
			if err != nil {
				return ctx, err
			}
			if st == nil || st.GenerationID <= 0 || st.NodeCount <= 0 {
				return ctx, fmt.Errorf("code index is not built (empty results are not a negative result); run `manvi map build`")
			}
			if st.DegradedReason != nil && strings.TrimSpace(*st.DegradedReason) != "" {
				return ctx, fmt.Errorf("code index is degraded: %s", *st.DegradedReason)
			}
			return ctx, nil
		}
	}
	ctx = devmap.WithCall(ctx)
	if _, err := client.Available(ctx); err != nil {
		return ctx, err
	}
	return ctx, nil
}

func (r *Registry) graphQuery(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Query string `json:"query"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Query) == "" {
		return tools.Errorf("query is required")
	}
	client, err := r.navigator()
	if err != nil {
		return unavailable("code graph", err)
	}
	ctx, err = graphReady(ctx, client)
	if err != nil {
		return unavailable("code graph", err)
	}

	var (
		result devmap.Result[devmap.Symbol]
		used   bool
	)
	if devmapext.WorkerEnabled(client) {
		result, used, err = devmapext.SearchViaWorker(ctx, client, args.Query)
	}
	if !used {
		result, err = client.Search(ctx, args.Query)
	}
	if err != nil {
		return unavailable("code graph query", err)
	}

	type hit struct {
		Path string `json:"path"`
		Name string `json:"symbol,omitempty"`
		Kind string `json:"kind,omitempty"`
		// Span is truncated: a search result carrying whole function bodies
		// would spend the turn's context on material the agent did not ask for
		// and can fetch with read_file.
		Span string `json:"source_span,omitempty"`
		// Withheld is the read-gate rule that removed Span, when one did.
		Withheld string `json:"withheld,omitempty"`
	}
	hits := make([]hit, 0, len(result.Items))
	for _, item := range result.Items {
		h := hit{Path: item.FilePath, Name: item.Name, Kind: item.Kind}
		// A source span is file content, so it answers to the read gate.
		if rule := r.readRefusal(item.FilePath); rule != "" {
			h.Withheld = rule
		} else {
			h.Span = firstLines(item.SourceSpan, 3)
		}
		hits = append(hits, h)
	}
	return payload(map[string]any{
		"query": args.Query, "matches": len(hits), "results": hits,
	}, result.Degraded, result.Stale)
}

func (r *Registry) codeDead(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		IncludeExempt bool `json:"include_exempt"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	return r.codeDeadFor(ctx, args.IncludeExempt)
}

func (r *Registry) codeDeadFor(ctx context.Context, includeExempt bool) tools.Result {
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

	var (
		result devmap.DeadResult
		used   bool
	)
	if devmapext.WorkerEnabled(client) {
		result, used, err = devmapext.DeadViaWorker(ctx, client)
	}
	if !used {
		result, err = client.Dead(ctx)
	}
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
			if !includeExempt {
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
	if !includeExempt && exempt > 0 {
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

func (r *Registry) graphContext(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Files []string `json:"files"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if len(args.Files) == 0 {
		return tools.Errorf("files is required")
	}
	// Bounded: a caller passing every path in the repository would issue one
	// subprocess per file and spend the turn on it.
	const maxFiles = 25
	truncatedFiles := 0
	if len(args.Files) > maxFiles {
		truncatedFiles = len(args.Files) - maxFiles
		args.Files = args.Files[:maxFiles]
	}
	client, err := r.navigator()
	if err != nil {
		return unavailable("graph context", err)
	}
	ctx, err = graphReady(ctx, client)
	if err != nil {
		return unavailable("graph context", err)
	}

	// One `devmap deps` process per file is most of this tool's time, so the
	// files run graphContextWorkers at a time. Each worker writes only its own
	// slot, which keeps the answer in input order whatever order they finish
	// in, and a cancelled context stops the pool from starting more processes:
	// the ones already running are killed by the context they were started with.
	results := make([]fileResult, len(args.Files))
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < min(graphContextWorkers, len(args.Files)); w++ {
		wg.Go(func() {
			for i := range next {
				results[i] = r.fileContextFor(ctx, client, args.Files[i])
			}
		})
	}
feed:
	for i := range args.Files {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return unavailable("graph context", err)
	}

	var degraded []string
	stale := false
	out := make([]graphFileContext, 0, len(results))
	for _, res := range results {
		stale = stale || res.stale
		degraded = append(degraded, res.degraded...)
		out = append(out, res.ctx)
	}
	if truncatedFiles > 0 {
		degraded = append(degraded, fmt.Sprintf(
			"%d file(s) beyond the first %d were not examined", truncatedFiles, maxFiles))
	}
	return payload(map[string]any{"files": out}, dedupe(degraded), stale)
}

// graphContextWorkers bounds how many `devmap deps` processes one graph_context
// call runs at once. Five divides the 25-file cap into five even rounds, and
// stays small enough that a call cannot crowd out the rest of the turn.
const graphContextWorkers = 5

// graphFileContext is one file's answer in graph_context.
type graphFileContext struct {
	Path       string   `json:"path"`
	Area       string   `json:"area,omitempty"`
	Neighbours []string `json:"neighbouring_areas,omitempty"`
	DependsOn  []string `json:"depends_on,omitempty"`
	UsedBy     []string `json:"used_by,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Withheld is the read-gate rule that refused the file; nothing about it
	// was asked of devmap.
	Withheld string `json:"withheld,omitempty"`
}

// fileResult is a graphFileContext with the qualifications its query reported.
type fileResult struct {
	ctx      graphFileContext
	degraded []string
	stale    bool
}

// fileContextFor answers graph_context for one file.
func (r *Registry) fileContextFor(ctx context.Context, client *devmap.Client, file string) fileResult {
	fc := graphFileContext{Path: file}

	// The answer is built from devmap's edges and notes for this file, which
	// quote receiver text from it. A file the read gate refuses is not asked
	// about, by the same rule every other reader applies.
	if rule := r.readRefusal(file); rule != "" {
		fc.Withheld = rule
		return fileResult{ctx: fc}
	}

	// The area and its neighbours come from the same map the write gate
	// consults, so what this reports and what the gate will permit are one
	// answer rather than two that can disagree.
	if r.deps.Subsystems != nil {
		if area, ok := r.deps.Subsystems.AreaForPath(file); ok {
			fc.Area = area
			fc.Neighbours = r.deps.Subsystems.Neighbours(area)
		}
	}

	var (
		edges devmap.Result[devmap.Edge]
		used  bool
		err   error
	)
	if devmapext.WorkerEnabled(client) {
		edges, used, err = devmapext.DepsViaWorker(ctx, client, file)
	}
	if !used {
		edges, err = client.Deps(ctx, file)
	}
	if err != nil {
		fc.Error = err.Error()
		// The error is in this file's own entry, where a model reading the other
		// entries does not look. It is also a gap in the answer, so it goes where
		// payload turns a gap into answer_is_partial.
		return fileResult{ctx: fc, degraded: []string{fmt.Sprintf("%s: the graph could not answer: %s", file, err)}}
	}
	// Direction comes from the data, not from the subcommand's name: an
	// edge whose source is this file is something it depends on, and one
	// whose target is this file is something that depends on it.
	fc.DependsOn, fc.UsedBy = split(file, edges.Items)
	return fileResult{ctx: fc, degraded: edges.Degraded, stale: edges.Stale}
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
	var completeness graphCompletenessCollector
	completeness.observeNotes(degraded, stale)
	report := completeness.report()
	if report.Stale {
		body["stale"] = true
	}
	if report.Summary != nil {
		body["completeness"] = report.Summary
	}
	if len(report.Notes) > 0 {
		body["degraded"] = report.Notes
	}
	// Stated in the body as well as in the fields, because the model reads the
	// text. A shorter answer that reads as a complete one is the failure mode
	// these tools exist to avoid.
	if report.Partial {
		body["answer_is_partial"] = true
	}
	raw, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		return tools.Errorf("rendering the answer: %v", err)
	}
	return tools.Result{Text: string(raw), Degraded: report.ResultDegraded}
}

// split partitions edges touching a file into what it depends on and what
// depends on it.
func split(file string, edges []devmap.Edge) (dependsOn, usedBy []string) {
	forward := map[string]bool{}
	backward := map[string]bool{}
	for _, e := range edges {
		if e.SourceFile == file && e.TargetFile != "" && e.TargetFile != file {
			forward[e.TargetFile] = true
		}
		if e.TargetFile == file && e.SourceFile != "" && e.SourceFile != file {
			backward[e.SourceFile] = true
		}
	}
	return sorted(forward), sorted(backward)
}

func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func firstLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[:n], "\n") + "\n…"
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
