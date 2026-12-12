package devcouncil

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// What the code index knows about this session's own edits.
//
// The index is built from the tree and is not rebuilt per write, so after the
// agent writes a file it is behind by exactly the paths the agent touched. Two
// things follow, and this file owns both:
//
//   - noteWriteImpact records the path synchronously in writtenSet, appends
//     any cached impact summary without blocking, and schedules a bounded
//     asynchronous lookup (at most one in-flight per path, cancelled when the
//     session context ends or Registry.Close is called).
//   - writtenSet remembers which paths were written and under which generation,
//     so devcouncil_code can say first which paths its answer cannot contain.

const (
	// writeImpactTimeout bounds each background impact lookup so a stuck
	// devmap subprocess cannot accumulate across a session.
	writeImpactTimeout = 8 * time.Second
	// writeImpactBudget is the token budget of the impact query. The summary
	// keeps only a handful of names, so a larger answer would be discarded.
	writeImpactBudget = 800
	// writeImpactCallers is how many callers the summary names.
	writeImpactCallers = 10
	// writeImpactMaxBytes bounds the summary line, whatever the symbol names.
	writeImpactMaxBytes = 700
	// maxWrittenPaths bounds the set and impact cache; see writtenSet.record.
	maxWrittenPaths = 1024
	// noticePathsShown is how many written paths a stale-index header names.
	noticePathsShown = 10
)

type writtenEntry struct {
	generation int
	seq        uint64
}

// writtenSet is the repository paths this registry wrote, each with the index
// generation current when it was written (0 when the index could not say).
type writtenSet struct {
	mu      sync.Mutex
	paths   map[string]writtenEntry
	nextSeq uint64
	dropped int
}

// record notes a write and returns its monotonic sequence number for async
// generation backfill. Past maxWrittenPaths a new path is counted, not kept,
// and the notice says so: forgetting here would hide a path the index has not
// seen, which is the one direction this set must not err in.
func (s *writtenSet) record(path string, generation int) uint64 {
	if path == "" {
		return 0
	}
	key := inspectedKey(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.paths[key]; !known && len(s.paths) >= maxWrittenPaths {
		s.dropped++
		return 0
	}
	if s.paths == nil {
		s.paths = make(map[string]writtenEntry)
	}
	s.nextSeq++
	s.paths[key] = writtenEntry{generation: generation, seq: s.nextSeq}
	return s.nextSeq
}

// setGeneration backfills the generation observed by an asynchronous lookup
// when no newer write has superseded seq.
func (s *writtenSet) setGeneration(path string, seq uint64, generation int) {
	if path == "" || seq == 0 || generation <= 0 {
		return
	}
	key := inspectedKey(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.paths[key]
	if ok && entry.seq == seq && entry.generation == 0 {
		entry.generation = generation
		s.paths[key] = entry
	}
}

// unseen returns the written paths the index at generation current cannot yet
// contain, and how many written paths the set could not keep. A fresh index has
// seen everything; a path written under an earlier generation than the current
// one was in the tree when that generation was built, so it is forgotten.
func (s *writtenSet) unseen(current int, fresh bool) (paths []string, dropped int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fresh {
		s.paths, s.dropped = nil, 0
		return nil, 0
	}
	for p, entry := range s.paths {
		if entry.generation > 0 && current > entry.generation {
			delete(s.paths, p)
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, s.dropped
}

type writeImpactEntry struct {
	line       string
	generation int
}

// writeImpactWorker runs asynchronous, per-path-deduplicated write-impact
// lookups and caches their bounded summaries.
type writeImpactWorker struct {
	mu       sync.Mutex
	closed   bool
	inflight map[string]context.CancelFunc
	cache    map[string]writeImpactEntry
	wg       sync.WaitGroup
}

func (w *writeImpactWorker) cached(path string) (writeImpactEntry, bool) {
	key := inspectedKey(path)
	w.mu.Lock()
	defer w.mu.Unlock()
	entry, ok := w.cache[key]
	return entry, ok
}

// schedule starts at most one in-flight background lookup for target, bounded
// by writeImpactTimeout and cancelled when ctx ends or close is called.
func (w *writeImpactWorker) schedule(ctx context.Context, client *devmap.Client, target string, onDone func(generation int)) bool {
	if ctx.Err() != nil {
		return false
	}
	key := inspectedKey(target)
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	if w.inflight == nil {
		w.inflight = make(map[string]context.CancelFunc)
	}
	if _, running := w.inflight[key]; running {
		w.mu.Unlock()
		return false
	}
	runCtx, cancel := context.WithTimeout(devmap.WithCall(ctx), writeImpactTimeout)
	w.inflight[key] = cancel
	w.wg.Add(1)
	w.mu.Unlock()

	go func() {
		defer w.wg.Done()
		defer cancel()
		line, generation := writeImpactLine(runCtx, client, target)

		w.mu.Lock()
		delete(w.inflight, key)
		store := !w.closed && runCtx.Err() == nil
		if store {
			if w.cache == nil {
				w.cache = make(map[string]writeImpactEntry)
			}
			if _, exists := w.cache[key]; exists || len(w.cache) < maxWrittenPaths {
				w.cache[key] = writeImpactEntry{line: line, generation: generation}
			}
		}
		w.mu.Unlock()

		if store && onDone != nil && generation > 0 {
			onDone(generation)
		}
	}()
	return true
}

func (w *writeImpactWorker) wait() {
	w.wg.Wait()
}

func (w *writeImpactWorker) close() {
	w.mu.Lock()
	w.closed = true
	cancels := make([]context.CancelFunc, 0, len(w.inflight))
	for _, cancel := range w.inflight {
		cancels = append(cancels, cancel)
	}
	w.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	w.wg.Wait()
}

// staleIndexNotice is the header devcouncil_code puts first when its answer is
// from an index behind the tree. It returns "" when the index is current and
// holds nothing this session wrote.
func (r *Registry) staleIndexNotice(status *devmap.Status) string {
	if status == nil {
		return ""
	}
	paths, dropped := r.written.unseen(status.GenerationID, status.IsFresh)
	if status.IsFresh && len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The index (generation %d) is behind the tree", status.GenerationID)
	if len(paths) > 0 || dropped > 0 {
		b.WriteString(": it has not seen what this session wrote to ")
		shown := paths
		if len(shown) > noticePathsShown {
			shown = shown[:noticePathsShown]
		}
		b.WriteString(strings.Join(shown, ", "))
		if more := len(paths) - len(shown) + dropped; more > 0 {
			fmt.Fprintf(&b, " and %d more", more)
		}
	}
	b.WriteString(". An empty or partial answer below is not a negative: a symbol you just added is not in it " +
		"and one you changed may be described as it was. The file wins over this answer; read it.")
	return b.String()
}

// noteWriteImpact records target synchronously in writtenSet, appends any
// cached impact summary without blocking, and schedules a bounded background
// impact lookup. It does nothing when the session has no navigator, and never
// turns a successful write into a failure.
func (r *Registry) noteWriteImpact(ctx context.Context, res tools.Result, target string) tools.Result {
	client, err := r.navigator()
	if err != nil || res.IsError || target == "" || filepath.IsAbs(target) || strings.HasPrefix(target, "..") {
		return res
	}
	seq := r.written.record(target, 0)
	if entry, ok := r.impact.cached(target); ok {
		res.Text += "\n" + entry.line
	} else {
		res.Text += "\nimpact check did not run synchronously (running in background): callers of " + target + " are unknown."
	}
	r.impact.schedule(ctx, client, target, func(generation int) {
		r.written.setGeneration(target, seq, generation)
	})
	return res
}

// writeImpactLine asks the index who depends on target and renders one bounded
// line, with the generation it came from (0 when no answer was obtained).
func writeImpactLine(ctx context.Context, client *devmap.Client, target string) (string, int) {
	ctx, cancel := context.WithTimeout(devmap.WithCall(ctx), writeImpactTimeout)
	defer cancel()
	res, err := client.Advanced(ctx, devmap.AdvancedQuery{
		Kind: devmap.QueryImpact, Query: target, Depth: 1, Budget: writeImpactBudget})
	if err != nil {
		return "impact check did not run: " + clipLine(err.Error(), 160) + ". Callers of " + target + " are unknown.", 0
	}
	generation := res.Index.GenerationID
	stale := ""
	if !res.Index.IsFresh {
		stale = " The index is stale: it does not include this write, so this is who called into the file before it."
	}
	var answer struct {
		Items []struct {
			SourceFile   string `json:"source_file"`
			SourceSymbol string `json:"source_symbol"`
		} `json:"items"`
		Truncated           bool           `json:"truncated"`
		Resolution          jsontext.Value `json:"resolution"`
		WalkIncomplete      string         `json:"walk_incomplete"`
		UnresolvedNamesakes *struct {
			Sites           []jsontext.Value `json:"sites"`
			SitesOmitted    int              `json:"sites_omitted"`
			NamesNotChecked int              `json:"names_not_checked"`
			Truncated       bool             `json:"truncated"`
		} `json:"unresolved_namesakes"`
	}
	if err := json.Unmarshal(res.Data, &answer); err != nil {
		return fmt.Sprintf("impact check did not run: the answer was unreadable (%s). Callers of %s are unknown.",
			clipLine(err.Error(), 100), target), generation
	}
	if string(answer.Resolution) != `"Available"` {
		return fmt.Sprintf("impact (index generation %d): %s is not in the index yet, so its callers are unknown.%s",
			generation, target, stale), generation
	}
	var caveats []string
	if answer.WalkIncomplete != "" {
		caveats = append(caveats, "walk incomplete: "+clipLine(answer.WalkIncomplete, 140))
	}
	if ns := answer.UnresolvedNamesakes; ns != nil {
		totalSites := len(ns.Sites) + ns.SitesOmitted
		if totalSites > 0 || ns.NamesNotChecked > 0 || ns.Truncated {
			msg := fmt.Sprintf("%d unresolved namesake candidate(s)", totalSites)
			if ns.NamesNotChecked > 0 || ns.Truncated {
				msg += " (partial)"
			}
			caveats = append(caveats, msg)
		}
	}
	if len(res.Index.CoverageGaps) > 0 {
		keys := make([]string, 0, len(res.Index.CoverageGaps))
		for k := range res.Index.CoverageGaps {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		caveats = append(caveats, "index coverage gaps: "+strings.Join(keys, ", "))
	}
	writerSuffix, writerCaveats := writeImpactWriters(ctx, client, res.Index, target)
	caveats = append(caveats, writerCaveats...)
	caveatSuffix := ""
	if len(caveats) > 0 {
		caveatSuffix = " Caveats: " + strings.Join(caveats, "; ") + "."
	}
	tail := stale + writerSuffix + caveatSuffix

	seen := map[string]bool{}
	var callers []string
	for _, item := range answer.Items {
		if item.SourceFile == target || item.SourceSymbol == "" || seen[item.SourceSymbol] {
			continue
		}
		seen[item.SourceSymbol] = true
		callers = append(callers, item.SourceSymbol)
	}
	sort.Strings(callers)
	if len(callers) == 0 {
		line := fmt.Sprintf("impact (index generation %d): no callers of %s outside it in the index%s.",
			generation, target, truncatedNote(answer.Truncated))
		return clipLine(line+tail, writeImpactMaxBytes), generation
	}
	shown := callers
	if len(shown) > writeImpactCallers {
		shown = shown[:writeImpactCallers]
	}
	line := fmt.Sprintf("impact (index generation %d): %d caller(s) of %s outside it%s: %s",
		generation, len(callers), target, truncatedNote(answer.Truncated), strings.Join(shown, ", "))
	if len(shown) < len(callers) {
		line += fmt.Sprintf(" and %d more", len(callers)-len(shown))
	}
	budget := writeImpactMaxBytes - len(tail)
	if budget < 80 {
		return clipLine(line+"."+tail, writeImpactMaxBytes), generation
	}
	return clipLine(line, budget) + "." + tail, generation
}

func truncatedNote(truncated bool) string {
	if truncated {
		return " (the walk was cut short, so this is a lower bound)"
	}
	return ""
}

// writeImpactWriters queries DevMap's additive `writers` capability when
// advertised by index, returning a concise writer-context suffix and any
// unrecorded-site or truncation caveats. On older binaries without `writers`,
// it returns empty strings so existing callers degrade gracefully without
// falsely claiming read-only access.
func writeImpactWriters(ctx context.Context, client *devmap.Client, index *devmap.Status, target string) (string, []string) {
	if client == nil || index == nil {
		return "", nil
	}
	supported, _ := index.Capabilities[string(devmap.QueryWriters)].(bool)
	if !supported {
		return "", nil
	}
	wRes, err := client.Advanced(ctx, devmap.AdvancedQuery{
		Kind:   devmap.QueryWriters,
		Query:  target,
		Depth:  1,
		Budget: writeImpactBudget,
	})
	if err != nil {
		return "", []string{"writers check failed: " + clipLine(err.Error(), 100)}
	}
	env, err := devmap.DecodeAccessEnvelope(wRes.Data)
	if err != nil {
		return "", []string{"writers answer unreadable: " + clipLine(err.Error(), 100)}
	}
	var caveats []string
	if env.UnrecordedSites > 0 {
		caveats = append(caveats, fmt.Sprintf("%d unrecorded write site(s) (unverified, not read-only)", env.UnrecordedSites))
	}
	if env.Truncated {
		caveats = append(caveats, "writers walk truncated")
	}
	if env.WalkIncomplete != "" {
		caveats = append(caveats, "writers walk incomplete: "+clipLine(env.WalkIncomplete, 100))
	}
	seen := map[string]bool{}
	var writers []string
	hasUnrecordedItem := false
	for _, item := range env.Items {
		if item.AccessKind == devmap.AccessUnrecorded || item.AccessKind == "" {
			hasUnrecordedItem = true
			continue
		}
		if !item.AccessKind.IsMutating() {
			continue
		}
		sym := item.SourceSymbol
		if sym == "" {
			sym = item.SymbolName
		}
		if sym == "" || seen[sym] {
			continue
		}
		seen[sym] = true
		writers = append(writers, sym)
	}
	if hasUnrecordedItem && env.UnrecordedSites == 0 {
		caveats = append(caveats, "unrecorded writer site(s) present (unverified, not read-only)")
	}
	sort.Strings(writers)
	if len(writers) == 0 {
		if env.UnrecordedSites == 0 && !hasUnrecordedItem && !env.Truncated && env.WalkIncomplete == "" {
			return " Writers: none verified.", caveats
		}
		return "", caveats
	}
	shown := writers
	if len(shown) > writeImpactCallers {
		shown = shown[:writeImpactCallers]
	}
	suffix := fmt.Sprintf(" Writers (%d): %s", len(writers), strings.Join(shown, ", "))
	if len(shown) < len(writers) {
		suffix += fmt.Sprintf(" and %d more", len(writers)-len(shown))
	}
	return suffix + ".", caveats
}

// clipLine folds untrusted text onto one line (see oneLine) of at most max
// bytes, marking a cut.
func clipLine(s string, max int) string {
	s = oneLine(s)
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "..."
}
