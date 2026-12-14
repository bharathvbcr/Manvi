package devcouncil

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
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
	if writerCaveat := writeImpactWritersCaveat(ctx, client, res.Index, target); writerCaveat != "" {
		caveats = append(caveats, writerCaveat)
	}
	caveatSuffix := ""
	if len(caveats) > 0 {
		caveatSuffix = " Caveats: " + strings.Join(caveats, "; ") + "."
	}
	tail := stale + caveatSuffix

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

// writeImpactWritersCaveat runs a best-effort bounded extended writers query
// for target and renders a concise advisory caveat. When the installed devmap
// binary does not support the writers subcommand (as reported by
// status.Capabilities, a cached probe, or ErrSubcommandUnsupported), it
// returns an explicit unverified caveat without spawning redundant probes
// rather than collapsing into a clean zero-writers summary. Other transient
// errors return "" so writes and impact summaries are never blocked.
func writeImpactWritersCaveat(ctx context.Context, client *devmap.Client, status *devmap.Status, target string) string {
	const unsupportedCaveat = "writers unverified (devmap binary does not support writers)"
	if ctx.Err() != nil {
		return ""
	}
	if supported, known := devmapext.CapabilitySupported(status, devmapext.QueryWriters); known {
		if !supported {
			return unsupportedCaveat
		}
	} else if cachedSupported, cached := devmapext.CachedSubcommandSupport(client, "writers"); cached && !cachedSupported {
		return unsupportedCaveat
	}
	q, err := devmapext.Validate(devmapext.Query{
		Kind:   devmapext.QueryWriters,
		Query:  target,
		Depth:  1,
		Budget: writeImpactBudget,
	}, extendedCodeBounds)
	if err != nil {
		return ""
	}
	res, err := devmapext.Run(ctx, client, q)
	if err != nil {
		if errors.Is(err, devmapext.ErrSubcommandUnsupported) {
			return unsupportedCaveat
		}
		return ""
	}
	if len(res.Data) == 0 {
		return ""
	}
	var payload struct {
		Items           jsontext.Value `json:"items"`
		Total           int            `json:"total"`
		Shown           int            `json:"shown"`
		Hidden          int            `json:"hidden"`
		Writers         jsontext.Value `json:"writers"`
		Writes          jsontext.Value `json:"writes"`
		WriterCount     int            `json:"writer_count"`
		Truncated       bool           `json:"truncated"`
		WalkIncomplete  jsontext.Value `json:"walk_incomplete"`
		UnrecordedSites jsontext.Value `json:"unrecorded_sites"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		return ""
	}
	writers := max(payload.Total, 0)
	if shownHidden := max(payload.Shown, 0) + max(payload.Hidden, 0); shownHidden > writers {
		writers = shownHidden
	}
	if n := countJSONValueItems(payload.Items); n > writers {
		writers = n
	}
	if payload.WriterCount > writers {
		writers = payload.WriterCount
	}
	if n := countJSONValueItems(payload.Writers); n > writers {
		writers = n
	}
	if n := countJSONValueItems(payload.Writes); n > writers {
		writers = n
	}
	unrecorded := countJSONValueItems(payload.UnrecordedSites)
	partial := payload.Truncated || payload.Hidden > 0 || jsonValueTruthy(payload.WalkIncomplete)

	var parts []string
	if writers > 0 {
		parts = append(parts, fmt.Sprintf("%d writer(s)", writers))
	}
	if unrecorded > 0 {
		parts = append(parts, fmt.Sprintf("%d unrecorded write site(s)", unrecorded))
	}
	if len(parts) == 0 {
		if partial {
			return "writer check partial"
		}
		return ""
	}
	msg := strings.Join(parts, ", ")
	if partial {
		msg += " (partial)"
	}
	return msg
}

func countJSONValueItems(raw jsontext.Value) int {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []jsontext.Value
		if err := json.Unmarshal(raw, &items); err == nil {
			return len(items)
		}
		return 0
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
		return n
	}
	return 0
}

func jsonValueTruthy(raw jsontext.Value) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s) != ""
	}
	return false
}

func truncatedNote(truncated bool) string {
	if truncated {
		return " (the walk was cut short, so this is a lower bound)"
	}
	return ""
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
