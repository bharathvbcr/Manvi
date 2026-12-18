package session

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// provenanceDropKey uniquely identifies one provenance drop produced by
// llm.PrepareHistoryFor for deduplication in Log.RecordProvenanceDrops.
type provenanceDropKey struct {
	messageIndex       int
	fromProvider       string
	fromModel          string
	toProvider         string
	toModel            string
	replayState        bool
	emptied            bool
	mergedAdjacentUser bool
	blocks             string
}

func makeProvenanceDropKey(d llm.Drop) provenanceDropKey {
	return provenanceDropKey{
		messageIndex:       d.MessageIndex,
		fromProvider:       d.FromProvider,
		fromModel:          d.FromModel,
		toProvider:         d.ToProvider,
		toModel:            d.ToModel,
		replayState:        d.ReplayState,
		emptied:            d.Emptied,
		mergedAdjacentUser: d.MergedAdjacentUser,
		blocks:             canonicalDropBlocks(d.Blocks),
	}
}

func canonicalDropBlocks(blocks []string) string {
	if len(blocks) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range blocks {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte(';')
	}
	return b.String()
}

// provenanceDropCache caches the set of already-recorded provenance drop keys
// for the current post-trim history. Guarded by Log.mu.
type provenanceDropCache struct {
	ready   bool
	scanned int
	through int
	seen    map[provenanceDropKey]struct{}
}

// RecordProvenanceDrops appends a ProvenanceDropped event containing only the
// drops that have not yet been recorded in the log for the current post-trim
// history.
//
// llm.PrepareHistoryFor is a pure function that strips every non-replayable
// reasoning block on every step, so appending its full drop slice
// unconditionally grows quadratically O(N^2) in the number of assistant
// messages and exhausts Store.DefaultMaxBytes. Recording only newly seen drops
// keeps both in-memory and on-disk growth linear O(N) while preserving
// cross-provider/cross-model handoff notices and post-trim MessageIndex
// accuracy.
//
// ProvenanceDropped events with a non-empty DropData.Reason (written by
// RecordStale for retention trims or history edits) are ignored so stale-drop
// recording and provenance-drop recording never suppress each other.
func (l *Log) RecordProvenanceDrops(drops []llm.Drop) error {
	if len(drops) == 0 {
		return nil
	}

	l.mu.Lock()
	if err := l.syncDropCacheLocked(); err != nil {
		l.mu.Unlock()
		return err
	}
	var fresh []llm.Drop
	var batch map[provenanceDropKey]struct{}
	if len(drops) > 1 {
		batch = make(map[provenanceDropKey]struct{}, len(drops))
	}
	for _, d := range drops {
		key := makeProvenanceDropKey(d)
		if _, ok := l.dropCache.seen[key]; ok {
			continue
		}
		if batch != nil {
			if _, ok := batch[key]; ok {
				continue
			}
			batch[key] = struct{}{}
		}
		fresh = append(fresh, d)
	}
	l.mu.Unlock()

	if len(fresh) == 0 {
		return nil
	}
	_, err := l.Append(ProvenanceDropped, DropData{Drops: fresh})
	return err
}

// syncDropCacheLocked ensures l.dropCache reflects l.entries up to the latest
// event, resetting the scan boundary at any carried WireFrame and ignoring
// pre-trim events at or before l.wire.through. Caller holds l.mu.
func (l *Log) syncDropCacheLocked() error {
	if !l.dropCache.ready || l.dropCache.through != l.wire.through {
		return l.rebuildDropCacheLocked()
	}
	if l.dropCache.scanned < len(l.entries) {
		var pagedSeqs []int
		for _, e := range l.entries[l.dropCache.scanned:] {
			if e.paged && (e.typ == WireFrame || e.typ == ProvenanceDropped) {
				pagedSeqs = append(pagedSeqs, e.seq)
			}
		}
		var loaded map[int]json.RawMessage
		if len(pagedSeqs) > 0 && l.pager != nil {
			var err error
			loaded, err = l.pager.loadEventsData(l.pagerSessionID, pagedSeqs)
			if err != nil {
				return err
			}
		}
		for _, e := range l.entries[l.dropCache.scanned:] {
			data := e.data
			if e.paged {
				data = loaded[e.seq]
			}
			if err := l.foldDropCacheEventLocked(e.event(data)); err != nil {
				return err
			}
		}
		l.dropCache.scanned = len(l.entries)
	}
	return nil
}

func (l *Log) rebuildDropCacheLocked() error {
	var pagedSeqs []int
	for _, e := range l.entries {
		if e.paged && (e.typ == WireFrame || e.typ == ProvenanceDropped) {
			pagedSeqs = append(pagedSeqs, e.seq)
		}
	}
	var loaded map[int]json.RawMessage
	if len(pagedSeqs) > 0 && l.pager != nil {
		var err error
		loaded, err = l.pager.loadEventsData(l.pagerSessionID, pagedSeqs)
		if err != nil {
			return err
		}
	}
	dataOf := func(e logEntry) json.RawMessage {
		if e.paged {
			return loaded[e.seq]
		}
		return e.data
	}

	start := 0
	for i := len(l.entries) - 1; i >= 0; i-- {
		if l.entries[i].typ != WireFrame {
			continue
		}
		var data FrameData
		if err := json.Unmarshal(dataOf(l.entries[i]), &data); err != nil {
			return fmt.Errorf("session: event %d: %w", l.entries[i].seq, err)
		}
		if data.Why == WhyCarried {
			start = i + 1
			break
		}
	}

	seen := make(map[provenanceDropKey]struct{})
	l.dropCache = provenanceDropCache{
		ready:   true,
		scanned: 0,
		through: l.wire.through,
		seen:    seen,
	}
	for _, e := range l.entries[start:] {
		if err := l.foldDropCacheEventLocked(e.event(dataOf(e))); err != nil {
			l.dropCache.ready = false
			return err
		}
	}
	l.dropCache.scanned = len(l.entries)
	return nil
}

func (l *Log) foldDropCacheEventLocked(e Event) error {
	if e.Type == WireFrame {
		var data FrameData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return fmt.Errorf("session: event %d: %w", e.Seq, err)
		}
		if data.Why == WhyCarried {
			clear(l.dropCache.seen)
		}
		return nil
	}
	if e.Type != ProvenanceDropped || e.Seq <= l.wire.through {
		return nil
	}
	var data DropData
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return fmt.Errorf("session: event %d: %w", e.Seq, err)
	}
	if data.Reason != "" {
		return nil
	}
	for _, d := range data.Drops {
		l.dropCache.seen[makeProvenanceDropKey(d)] = struct{}{}
	}
	return nil
}
