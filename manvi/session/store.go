package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
)

// A session that only exists in memory is a session that can be driven exactly
// once. That is fine for a face a human is sitting in front of, and wrong for
// every other caller: a CI job that retries, a script that iterates on one
// task, a benchmark that measures the second turn. Each of those re-pays the
// whole prompt's prefill — twenty to thirty-five seconds against a local
// server — to arrive back at a history the harness already had.
//
// So the log is durable, and it is durable as *the log*: the file holds
// events, and a resumed run rebuilds a Log from them and projects it through
// DeriveMessages like any other. There is deliberately no second path that
// turns a file into messages. The invariant at the top of this package is only
// worth what its narrowest exception allows, and "except when resuming" would
// be a wide one.
//
// The file format is one JSON checkpoint document per generation:
//
//	{"manvi_session":2,"id":…,"created_at":…,"checksum":"sha256:…","events":[…]}
//
// written as <dir>/<id>.<generation>.json, paired with an optional append-only
// journal <dir>/<id>.<generation>.wal holding checksummed frames of newly added
// events. Load also accepts FormatVersion = 1 checkpoint files for backward
// compatibility. Three properties follow from that layout, and each one exists
// to close a failure this package must not have.
//
// Atomicity: a checkpoint generation is written to a temporary file, synced,
// and then linked into place. os.Link fails rather than overwrites, so two runs
// racing to publish the same generation cannot interleave and cannot silently
// clobber one another — the loser is told. Steady-state turns append a
// length-prefixed, SHA-256-checksummed frame to the paired journal under an
// exclusive advisory lock and sync it before returning. A run that dies
// mid-write leaves either a temporary file that nothing reads or a partial
// trailing journal frame that Load stops cleanly before, so a crash cannot
// poison the next resume.
//
// Integrity: the checkpoint checksum and every journal frame checksum cover the
// exact encoded event bytes. A checkpoint that has been truncated fails to
// parse; a checkpoint or complete journal frame altered in place fails the
// checksum. Either way Load returns an error naming the file. It never returns
// an empty log — a session that could not be read must not be indistinguishable
// from a session with nothing in it, because resuming into an empty history
// looks exactly like a fresh start and produces a turn that silently forgot
// everything it was supposed to continue.
//
// Boundedness: a session's oldest whole turns are dropped once the session
// exceeds a size bound, journals compact into fresh checkpoints at bounded
// thresholds, and the sessions directory keeps only its most recent entries.
// Both are recorded in the header and reported by Load, because a history that
// quietly lost its beginning is a history that lies about what the model saw.

// FormatVersion is the on-disk layout this package writes. Load accepts both
// FormatVersion and version 1.
const FormatVersion = 2

const (
	// DefaultMaxBytes bounds one session file. Beyond it the oldest whole
	// turns are dropped: whole, so that a surviving turn always begins where
	// a turn begins rather than in the middle of a tool exchange.
	DefaultMaxBytes = 8 << 20
	// DefaultMaxSessions bounds how many sessions the directory keeps.
	DefaultMaxSessions = 50
	// tempMaxAge is how long an abandoned temporary file is left alone before
	// a later save sweeps it. It is generous because a live writer's temp file
	// must never be removed underneath it, and the cost of waiting is a few
	// stale bytes in a directory that is already ignored by git.
	tempMaxAge = 6 * time.Hour
)

// ErrNoSessions reports that the directory holds nothing to continue.
var ErrNoSessions = errors.New("session: no saved sessions")

// NotFoundError reports a reference that matched no session.
type NotFoundError struct{ Ref string }

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("session: no session matches %q", e.Ref)
}

// AmbiguousError reports a prefix that matched more than one session. It
// carries the candidates rather than choosing one: picking arbitrarily would
// resume the wrong conversation and look like it worked.
type AmbiguousError struct {
	Ref        string
	Candidates []string
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("session: %q matches %d sessions: %s",
		e.Ref, len(e.Candidates), strings.Join(e.Candidates, ", "))
}

// CorruptError reports a session file that could not be trusted.
type CorruptError struct {
	Path   string
	Detail string
}

func (e *CorruptError) Error() string {
	return fmt.Sprintf("session file %s is unreadable: %s — it cannot be resumed; "+
		"start a fresh session, or resume a different one", e.Path, e.Detail)
}

// ConflictError reports that a session changed underneath this run.
type ConflictError struct {
	ID     string
	Detail string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("session %s was written by another run: %s — "+
		"refusing to overwrite it", e.ID, e.Detail)
}

// TooLargeError reports a session whose file would exceed what Load will read.
// Save refuses it rather than write a file that could never be resumed; the
// previous generation is left as it was.
type TooLargeError struct {
	ID    string
	Size  int
	Limit int
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("session %s: the file would be %d bytes, over the %d-byte bound a load will read — "+
		"not saved; the previous save is unchanged", e.ID, e.Size, e.Limit)
}

// header is the on-disk document.
//
// Events is a raw message on both encode and decode so the checksum covers the
// exact bytes the file carries, rather than a re-encoding of them that could
// differ while the events did not.
// headerMeta is the part of a header that precedes its events, for a reader
// that wants the dates and counts and not the events.
type headerMeta struct {
	CreatedAt    time.Time `json:"created_at"`
	TrimmedTurns int       `json:"trimmed_turns,omitempty"`
}

type header struct {
	Version   int       `json:"manvi_session"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Turns     int       `json:"turns"`
	// TrimmedTurns is the cumulative count of whole turns dropped from the
	// front of this session to hold it within the size bound.
	TrimmedTurns int `json:"trimmed_turns,omitempty"`
	// Oversize records a session whose most recent turn alone exceeds the
	// bound. Nothing more can be dropped without discarding the turn being
	// resumed, so the file is written anyway and says so.
	Oversize bool            `json:"oversize,omitempty"`
	Checksum string          `json:"checksum"`
	Events   json.RawMessage `json:"events"`
}

// Summary describes a stored session without reading its events.
type Summary struct {
	ID         string
	Generation int
	Path       string
	UpdatedAt  time.Time
}

// LoadReport describes a session that was restored.
type LoadReport struct {
	ID           string
	Path         string
	Generation   int
	Events       int
	Turns        int
	TrimmedTurns int
	Oversize     bool
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// IgnoredCompactions counts compaction records in the file that name a
	// result it does not hold, so the projection ignores them. Loading stays
	// lenient about them (retention can leave one behind); a nonzero count is
	// worth saying out loud.
	IgnoredCompactions int
}

// SaveReport describes a session that was written.
type SaveReport struct {
	ID         string
	Path       string
	Generation int
	Events     int
	// TrimmedTurns is how many whole turns this save dropped. Reported so the
	// caller can say it out loud: history that vanished quietly is the failure
	// the bound is allowed to cause and is not allowed to hide.
	TrimmedTurns int
	Oversize     bool
}

// sessionState holds the last persisted or loaded state of a single session so
// steady-state saves can verify conflicts and append only newly added events
// without re-reading or rewriting the full checkpoint.
type sessionState struct {
	generation       int
	version          int
	checkpointPath   string
	checkpointDigest string
	checkpointSize   int64
	checkpointInfo   os.FileInfo
	createdAt        time.Time
	updatedAt        time.Time
	trimmedTurns     int
	oversize         bool
	lastSeq          int
	eventCount       int
	turnCount        int
	eventsBytes      int
	walOffset        int64
	walFrames        int
	walTorn          bool
	log              *Log
}

// Store persists session logs under one directory.
type Store struct {
	dir              string
	maxBytes         int
	maxSessions      int
	compactionBytes  int
	compactionFrames int

	// mu protects only in-memory maps (locks, states) and limit fields. It is
	// never held during disk I/O so saves to distinct sessions run concurrently.
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	states map[string]*sessionState

	// Seams for the tests of the windows between a directory listing and the
	// act it justifies, which are too narrow to hit by chance. Nil in
	// production.
	afterList  func()
	beforeRead func()
	// writeStep is called as a save passes each named step of writeNew or
	// appendWALFrame, so a test can stop the process at exactly that point.
	// Nil in production.
	writeStep func(step string)
}

// NewStore returns a store over dir. The directory is created on first save.
func NewStore(dir string) *Store {
	return &Store{
		dir:              dir,
		maxBytes:         DefaultMaxBytes,
		maxSessions:      DefaultMaxSessions,
		compactionBytes:  DefaultCompactionBytes,
		compactionFrames: DefaultCompactionFrames,
		locks:            map[string]*sync.Mutex{},
		states:           map[string]*sessionState{},
	}
}

func (s *Store) sessionLock(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.locks[id]
	if !ok {
		m = &sync.Mutex{}
		s.locks[id] = m
	}
	return m
}

func (s *Store) getState(id string) *sessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[id]
	if !ok {
		return nil
	}
	cp := *st
	return &cp
}

func (s *Store) setState(id string, st *sessionState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *st
	s.states[id] = &cp
}

func (s *Store) deleteState(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.states, id)
}

func (s *Store) limits() (maxBytes, maxSessions, compactionBytes, compactionFrames int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxBytes, s.maxSessions, s.compactionBytes, s.compactionFrames
}

func (s *Store) setCompactionLimits(maxBytes, maxFrames int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxBytes > 0 {
		s.compactionBytes = maxBytes
	}
	if maxFrames > 0 {
		s.compactionFrames = maxFrames
	}
}

// Dir is where sessions are kept.
func (s *Store) Dir() string { return s.dir }

// NewID returns an identifier for a fresh session.
//
// It is random rather than sequential or time-derived so that a short prefix
// is usually enough to name one, which is the whole point of accepting a
// prefix. A counter or a timestamp would make every id share a long head and
// every abbreviation ambiguous.
func NewID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("session: cannot generate an id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func validID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// List returns the stored sessions, most recently written first.
func (s *Store) List() ([]Summary, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("session: reading %s: %w", s.dir, err)
	}

	// Only the newest generation of each id is a session; the older ones are
	// previous saves a prune has not reached yet.
	newest := map[string]Summary{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		id, generation, ok := parseName(entry.Name())
		if !ok {
			continue
		}
		current, exists := newest[id]
		if exists && current.Generation >= generation {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		updatedAt := writtenAt(path, entry)
		if walTs, ok := walWrittenAt(filepath.Join(s.dir, walName(id, generation))); ok && walTs.After(updatedAt) {
			updatedAt = walTs
		}
		newest[id] = Summary{
			ID: id, Generation: generation,
			Path:      path,
			UpdatedAt: updatedAt,
		}
	}

	out := make([]Summary, 0, len(newest))
	for _, summary := range newest {
		out = append(out, summary)
	}
	// The id breaks a modification-time tie so the order is total. Two files
	// written in the same clock tick would otherwise sort differently from run
	// to run, and "the most recent session" would not name one session.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Latest names the most recently written session.
func (s *Store) Latest() (string, error) {
	sessions, err := s.List()
	if err != nil {
		return "", err
	}
	if len(sessions) == 0 {
		return "", ErrNoSessions
	}
	return sessions[0].ID, nil
}

// Resolve turns a full id or a unique prefix into an id.
func (s *Store) Resolve(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", &NotFoundError{Ref: ref}
	}
	sessions, err := s.List()
	if err != nil {
		return "", err
	}

	var matches []string
	for _, summary := range sessions {
		if summary.ID == ref {
			return summary.ID, nil
		}
		if strings.HasPrefix(summary.ID, ref) {
			matches = append(matches, summary.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", &NotFoundError{Ref: ref}
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		return "", &AmbiguousError{Ref: ref, Candidates: matches}
	}
}

// Load restores a session's log.
func (s *Store) Load(id string) (*Log, LoadReport, error) {
	if !validID(id) {
		return nil, LoadReport{}, &NotFoundError{Ref: id}
	}
	generation, path, raw, info, err := s.readCurrentWithInfo(id)
	if err != nil {
		return nil, LoadReport{}, err
	}
	if generation == 0 {
		return nil, LoadReport{}, &NotFoundError{Ref: id}
	}
	if len(raw) == 0 {
		// An empty file is corruption, not an empty session. The distinction
		// is the whole reason this returns an error: a caller handed an empty
		// log would resume a conversation by forgetting it.
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: "the file is empty"}
	}

	var doc header
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: err.Error()}
	}
	if doc.Version != 1 && doc.Version != FormatVersion {
		return nil, LoadReport{}, &CorruptError{Path: path,
			Detail: fmt.Sprintf("it is format version %d and this build writes version %d",
				doc.Version, FormatVersion)}
	}
	if doc.ID != id {
		return nil, LoadReport{}, &CorruptError{Path: path,
			Detail: fmt.Sprintf("it names session %q but is filed under %q", doc.ID, id)}
	}
	if len(doc.Events) == 0 {
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: "it carries no events"}
	}
	if got := digest(doc.Events); got != doc.Checksum {
		return nil, LoadReport{}, &CorruptError{Path: path,
			Detail: fmt.Sprintf("its checksum is %s but its events hash to %s", doc.Checksum, got)}
	}

	var events []Event
	if err := json.Unmarshal(doc.Events, &events); err != nil {
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: err.Error()}
	}
	if len(events) == 0 {
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: "it carries no events"}
	}

	eventsBytes := len(doc.Events)
	updatedAt := doc.UpdatedAt
	turns := doc.Turns
	var (
		walOffset int64
		walFrames int
		walTorn   bool
	)
	if doc.Version == FormatVersion {
		walPath := filepath.Join(s.dir, walName(id, generation))
		walRaw, _, walErr := readBoundedWithLimit(walPath, maxLoadBytes-len(raw))
		if walErr == nil {
			replay, err := replayWAL(walPath, walRaw, events[len(events)-1].Seq)
			if err != nil {
				return nil, LoadReport{}, err
			}
			events = append(events, replay.events...)
			turns += countTurns(replay.events)
			eventsBytes += replay.eventsBytesDelta
			walOffset = replay.validOffset
			walFrames = replay.frames
			walTorn = replay.torn
			if replay.lastUpdatedAt.After(updatedAt) {
				updatedAt = replay.lastUpdatedAt
			}
		} else if !errors.Is(walErr, os.ErrNotExist) {
			return nil, LoadReport{}, fmt.Errorf("session: reading %s: %w", walPath, walErr)
		}
	}

	log, err := RestoreLog(events)
	if err != nil {
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: err.Error()}
	}
	ignored, err := log.IgnoredCompactions()
	if err != nil {
		return nil, LoadReport{}, &CorruptError{Path: path, Detail: err.Error()}
	}
	// A trim that left no record of where it fell (a file written before the
	// carried frame said so, or one with no frame) still stales what it kept.
	log.assumeTrimmedThrough(doc.TrimmedTurns)

	s.setState(id, &sessionState{
		generation:       generation,
		version:          doc.Version,
		checkpointPath:   path,
		checkpointDigest: digest(raw),
		checkpointSize:   int64(len(raw)),
		checkpointInfo:   info,
		createdAt:        doc.CreatedAt,
		updatedAt:        updatedAt,
		trimmedTurns:     doc.TrimmedTurns,
		oversize:         doc.Oversize,
		lastSeq:          events[len(events)-1].Seq,
		eventCount:       len(events),
		turnCount:        turns,
		eventsBytes:      eventsBytes,
		walOffset:        walOffset,
		walFrames:        walFrames,
		walTorn:          walTorn,
		log:              log,
	})

	return log, LoadReport{
		ID: id, Path: path, Generation: generation,
		Events: len(events), Turns: turns,
		TrimmedTurns: doc.TrimmedTurns, Oversize: doc.Oversize,
		CreatedAt: doc.CreatedAt, UpdatedAt: updatedAt,
		IgnoredCompactions: ignored,
	}, nil
}

// Save writes the log as this session's next durable state.
//
// In steady state, when total session bytes stay within maxBytes and the paired
// journal stays below the compaction threshold, Save appends only newly added
// events as a checksummed frame to <id>.<gen>.wal and syncs it. When the
// session is new, migrated from FormatVersion 1, exceeds maxBytes, or exceeds
// the journal compaction threshold, Save atomically publishes a new checkpoint
// generation via writeNew and removes the superseded checkpoint and journal.
//
// The byte budget (maxBytes) bounds the events array only, not the file: the
// header (id, timestamps, counts, checksum; about 235 bytes) comes on top, so a
// file can exceed the budget by that much. The hard ceiling on the whole file is
// maxLoadBytes, the same constant Load enforces; a log that would exceed it is
// refused with a *TooLargeError and nothing is written.
func (s *Store) Save(id string, log *Log) (SaveReport, error) {
	if !validID(id) {
		return SaveReport{}, fmt.Errorf("session: %q is not a valid session id", id)
	}
	if log == nil {
		return SaveReport{}, errors.New("session: nothing to save")
	}

	sessMu := s.sessionLock(id)
	sessMu.Lock()
	defer sessMu.Unlock()

	maxBytes, maxSessions, compactionBytes, compactionFrames := s.limits()
	st := s.getState(id)

	// Steady-state WAL append fast path: avoids copying or re-reading the full
	// session history when appending newly added events to an active v2
	// checkpoint within bounds.
	if st != nil && st.generation > 0 && st.version == FormatVersion && !st.walTorn && !st.oversize && st.log == log {
		newEvents, newPerEvent, prefixMatches, err := log.persistableEncodedSince(st.lastSeq)
		if err != nil {
			return SaveReport{}, err
		}
		if prefixMatches {
			if report, handled, err := s.tryAppendWAL(id, st, newEvents, newPerEvent, maxBytes, compactionBytes, compactionFrames); err != nil || handled {
				return report, err
			}
		}
	}

	// Full checkpoint / compaction path.
	// Not Events(): that deep-copies every payload for a caller that may keep
	// it, and this one only encodes them. An appended event is never mutated.
	events, perEvent, err := log.persistableEncoded()
	if err != nil {
		return SaveReport{}, err
	}
	if len(events) == 0 {
		// Refused rather than written. An empty file is what Load treats as
		// corruption, and a session with no events is nothing to continue.
		return SaveReport{}, errors.New("session: refusing to save a log with no events")
	}

	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return SaveReport{}, fmt.Errorf("session: creating %s: %w", s.dir, err)
	}

	generation, path, existing, err := s.readCurrent(id)
	if err != nil {
		return SaveReport{}, err
	}

	var unlock func()
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	createdAt := time.Now().UTC()
	trimmedBefore := 0
	if generation > 0 {
		lockRelease, lockErr := lockFile(path)
		if lockErr != nil {
			if errors.Is(lockErr, os.ErrNotExist) {
				return SaveReport{}, &ConflictError{ID: id,
					Detail: fmt.Sprintf("%s was superseded by another run", path)}
			}
			return SaveReport{}, fmt.Errorf("session: locking %s: %w", path, lockErr)
		}
		unlock = lockRelease

		// Re-check that no newer generation was published while we waited for
		// the lock.
		if _, err := os.Stat(filepath.Join(s.dir, name(id, generation+1))); err == nil {
			return SaveReport{}, &ConflictError{ID: id,
				Detail: fmt.Sprintf("another run already published generation %d", generation+1)}
		}
		if st == nil || st.generation != generation || st.checkpointDigest != digest(existing) {
			return SaveReport{}, &ConflictError{ID: id,
				Detail: fmt.Sprintf("%s no longer holds the contents this run loaded", path)}
		}
		if st.version == FormatVersion && !st.walTorn {
			walPath := filepath.Join(s.dir, walName(id, generation))
			walInfo, walErr := os.Stat(walPath)
			if st.walOffset == 0 {
				if walErr == nil && walInfo.Size() != 0 {
					return SaveReport{}, &ConflictError{ID: id,
						Detail: fmt.Sprintf("%s was written by another run", walPath)}
				}
				if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
					return SaveReport{}, fmt.Errorf("session: inspecting %s: %w", walPath, walErr)
				}
			} else if walErr != nil || walInfo.Size() != st.walOffset {
				return SaveReport{}, &ConflictError{ID: id,
					Detail: fmt.Sprintf("%s changed underneath this run", walPath)}
			}
		}

		// Read metadata from cached state if available, otherwise from header.
		if !st.createdAt.IsZero() {
			trimmedBefore = st.trimmedTurns
			createdAt = st.createdAt
		} else {
			var doc headerMeta
			if json.Unmarshal(existing, &doc) == nil {
				trimmedBefore = doc.TrimmedTurns
				if !doc.CreatedAt.IsZero() {
					createdAt = doc.CreatedAt
				}
			}
		}
	}

	// Turns dropped before the log's first event, which the log never held. The
	// in-memory log keeps every event it was given, so a second save of it trims the
	// same turns again; counting them on top of the file's count made a cached
	// store disagree with a fresh one that loaded the trimmed file.
	droppedBefore := log.droppedBefore()
	from, droppedTurns, oversize := trimEncoded(events, perEvent, maxBytes)
	// The wire frame lives in the first turn, which is the first one a trim
	// drops, so the file states it again at the front of what is kept; the
	// signed reasoning that survives was produced under it. The restatement
	// counts against the budget, so the trim is made again with room for it.
	kept, keptEncoded := events[from:], perEvent[from:]
	// The restatement is also the record of the trim: every signed block in the
	// events written here is stale once the older turns are gone, and anything the
	// resumed conversation appends later is not (see WhyCarried).
	through := events[len(events)-1].Seq
	if from > 0 {
		carry, ok, err := wireCarry(events[:from], through)
		if err != nil {
			return SaveReport{}, err
		}
		if ok {
			carried, err := json.Marshal(carry)
			if err != nil {
				return SaveReport{}, fmt.Errorf("session: encoding event %d: %w", carry.Seq, err)
			}
			from, droppedTurns, oversize = trimEncoded(events, perEvent, max(maxBytes-len(carried)-1, 0))
			// The frame is in the first dropped events, and a trim that makes
			// room drops more of them, never fewer: it is found again.
			if carry, _, err = wireCarry(events[:from], through); err != nil {
				return SaveReport{}, err
			}
			if carried, err = json.Marshal(carry); err != nil {
				return SaveReport{}, fmt.Errorf("session: encoding event %d: %w", carry.Seq, err)
			}
			kept = append([]Event{carry}, events[from:]...)
			keptEncoded = append([]json.RawMessage{carried}, perEvent[from:]...)
		}
	}
	// The events were each encoded to be measured; joined, those encodings
	// are byte-for-byte what marshalling the kept slice produces.
	encoded := joinArray(keptEncoded)
	cumulative := saturatingAdd(droppedBefore, droppedTurns)
	// What this save dropped, for the report: against the previous file when there
	// is one, and against the log's own events when there is not.
	reported := reportedDrops(generation > 0, cumulative, trimmedBefore, droppedTurns)
	now := time.Now().UTC()
	turns := countTurns(kept)
	body, err := json.Marshal(header{
		Version:      FormatVersion,
		ID:           id,
		CreatedAt:    createdAt,
		UpdatedAt:    now,
		Turns:        turns,
		TrimmedTurns: cumulative,
		Oversize:     oversize,
		Checksum:     digest(encoded),
		Events:       encoded,
	})
	if err != nil {
		return SaveReport{}, fmt.Errorf("session: encoding session %s: %w", id, err)
	}
	body = append(body, '\n')
	// Save and Load share one bound. An oversize final turn is kept past the
	// byte budget, but not past what Load will read: a session that could be
	// written and never resumed is "resume means start over" by another door.
	if len(body) > maxLoadBytes {
		return SaveReport{}, &TooLargeError{ID: id, Size: len(body), Limit: maxLoadBytes}
	}

	target := filepath.Join(s.dir, name(id, generation+1))
	if err := writeNew(s.dir, target, body, s.writeStep); err != nil {
		return SaveReport{}, err
	}
	targetInfo, _ := os.Stat(target)
	s.setState(id, &sessionState{
		generation:       generation + 1,
		version:          FormatVersion,
		checkpointPath:   target,
		checkpointDigest: digest(body),
		checkpointSize:   int64(len(body)),
		checkpointInfo:   targetInfo,
		createdAt:        createdAt,
		updatedAt:        now,
		trimmedTurns:     cumulative,
		oversize:         oversize,
		lastSeq:          kept[len(kept)-1].Seq,
		eventCount:       len(kept),
		turnCount:        turns,
		eventsBytes:      len(encoded),
		walOffset:        0,
		walFrames:        0,
		walTorn:          false,
		log:              log,
	})

	// Release the lock on the superseded checkpoint before prune unlinks it
	// (Windows refuses to remove an open file).
	if unlock != nil {
		unlock()
		unlock = nil
	}

	// Pruning is best-effort on purpose: the session is already durable, and
	// failing the run because an old generation could not be unlinked would
	// turn a housekeeping problem into a lost turn. What it must not do is
	// skip silently forever — the next save tries again, over the same
	// directory, and the bound is on what accumulates rather than on any one
	// removal succeeding.
	s.prune(id, generation+1, maxSessions)

	return SaveReport{
		ID: id, Path: target, Generation: generation + 1,
		Events: len(kept), TrimmedTurns: reported, Oversize: oversize,
	}, nil
}

// tryAppendWAL attempts a steady-state append to the session's active journal.
// It returns handled=true when the save was completed (either as a no-op or a
// WAL frame append), or handled=false when the caller should fall back to
// full checkpoint compaction.
func (s *Store) tryAppendWAL(
	id string,
	st *sessionState,
	newEvents []Event,
	newPerEvent []json.RawMessage,
	maxBytes, compactionBytes, compactionFrames int,
) (SaveReport, bool, error) {
	if s.beforeRead != nil {
		s.beforeRead()
	}

	unlock, lockErr := lockFile(st.checkpointPath)
	if lockErr != nil {
		if errors.Is(lockErr, os.ErrNotExist) {
			return SaveReport{}, false, &ConflictError{ID: id,
				Detail: fmt.Sprintf("%s was superseded by another run", st.checkpointPath)}
		}
		return SaveReport{}, false, fmt.Errorf("session: locking %s: %w", st.checkpointPath, lockErr)
	}
	defer unlock()

	// Verify the checkpoint file is still the exact file we expect and no
	// newer generation was published underneath us.
	curInfo, err := os.Stat(st.checkpointPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SaveReport{}, false, &ConflictError{ID: id,
				Detail: fmt.Sprintf("%s was superseded by another run", st.checkpointPath)}
		}
		return SaveReport{}, false, fmt.Errorf("session: inspecting %s: %w", st.checkpointPath, err)
	}
	if st.checkpointInfo != nil && (!os.SameFile(st.checkpointInfo, curInfo) || curInfo.Size() != st.checkpointSize || !curInfo.ModTime().Equal(st.checkpointInfo.ModTime())) {
		return SaveReport{}, false, &ConflictError{ID: id,
			Detail: fmt.Sprintf("%s no longer holds the contents this run loaded", st.checkpointPath)}
	}
	if _, err := os.Stat(filepath.Join(s.dir, name(id, st.generation+1))); err == nil {
		return SaveReport{}, false, &ConflictError{ID: id,
			Detail: fmt.Sprintf("another run already published generation %d", st.generation+1)}
	}

	walPath := filepath.Join(s.dir, walName(id, st.generation))
	walInfo, walErr := os.Stat(walPath)
	if st.walOffset == 0 {
		if walErr == nil && walInfo.Size() != 0 {
			return SaveReport{}, false, &ConflictError{ID: id,
				Detail: fmt.Sprintf("%s was written by another run", walPath)}
		}
		if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
			return SaveReport{}, false, fmt.Errorf("session: inspecting %s: %w", walPath, walErr)
		}
	} else if walErr != nil || walInfo.Size() != st.walOffset {
		return SaveReport{}, false, &ConflictError{ID: id,
			Detail: fmt.Sprintf("%s changed underneath this run", walPath)}
	}

	// No new persistable events since the last save.
	if len(newEvents) == 0 {
		if st.eventsBytes > maxBytes {
			return SaveReport{}, false, nil
		}
		return SaveReport{
			ID: id, Path: st.checkpointPath, Generation: st.generation,
			Events: st.eventCount, TrimmedTurns: 0, Oversize: st.oversize,
		}, true, nil
	}

	now := time.Now().UTC()
	frame, deltaBytes, err := encodeWALFrame(newEvents, newPerEvent, now)
	if err != nil {
		return SaveReport{}, false, nil
	}

	effCompactBytes := compactionBytes
	if maxBytes < effCompactBytes {
		effCompactBytes = maxBytes
	}
	projectedEventsBytes := st.eventsBytes + deltaBytes
	projectedWalBytes := st.walOffset + int64(len(frame))
	if projectedEventsBytes > maxBytes ||
		projectedWalBytes > int64(effCompactBytes) ||
		st.walFrames+1 > compactionFrames ||
		st.checkpointSize+projectedWalBytes > maxLoadBytes {
		return SaveReport{}, false, nil
	}

	newOffset, err := appendWALFrame(s.dir, walPath, st.walOffset, frame, s.writeStep)
	if err != nil {
		return SaveReport{}, false, err
	}

	next := *st
	next.lastSeq = newEvents[len(newEvents)-1].Seq
	next.eventCount += len(newEvents)
	next.turnCount += countTurns(newEvents)
	next.eventsBytes = projectedEventsBytes
	next.walOffset = newOffset
	next.walFrames++
	next.updatedAt = now
	s.setState(id, &next)

	return SaveReport{
		ID: id, Path: st.checkpointPath, Generation: st.generation,
		Events: next.eventCount, TrimmedTurns: 0, Oversize: next.oversize,
	}, true, nil
}

// saturatingAdd is a+b for non-negative counts, held at the largest int rather
// than wrapping negative when a header already sits at the limit.
func saturatingAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// writeNew materialises body at target, which must not already exist.
//
// The temporary file is synced before it is linked, so the bytes are on the
// disk before the name that will be read points at them. Link rather than
// rename because rename replaces: if another run already published this
// generation, this one must fail rather than quietly win.
func writeNew(dir, target string, body []byte, step func(string)) error {
	at := func(name string) {
		if step != nil {
			step(name)
		}
	}
	tmp, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return fmt.Errorf("session: creating a temporary file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	// A panic or an early return must close the file before it is removed:
	// Windows will not delete an open file, so the temporary file would outlive
	// the failed save.
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpName)
	}()
	at("created")

	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("session: writing %s: %w", tmpName, err)
	}
	at("written")
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("session: syncing %s: %w", tmpName, err)
	}
	at("synced")
	closed = true
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("session: closing %s: %w", tmpName, err)
	}
	if err := os.Link(tmpName, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			id, generation, _ := parseName(filepath.Base(target))
			return &ConflictError{ID: id,
				Detail: fmt.Sprintf("another run already published generation %d", generation)}
		}
		return fmt.Errorf("session: publishing %s: %w", target, err)
	}
	at("linked")
	// Syncing the file put the bytes on the disk; syncing the directory is what
	// puts the *name* there. Without this the log survives a crash only as an
	// unreferenced inode: the generation that was published reads back as
	// missing, and a log whose last turns can vanish is not the record the
	// projection is allowed to assume it is.
	if err := syncdir.Dir(dir); err != nil {
		return fmt.Errorf("session: syncing %s after publishing %s: %w", dir, target, err)
	}
	at("published")
	return nil
}

// readAttempts bounds how often readCurrent re-lists after the generation it
// picked was removed by a concurrent save.
const readAttempts = 5

// readCurrent returns the newest generation of a session and its bytes, or
// generation zero when there is none.
//
// Choosing a generation and reading it are two steps over a directory another
// run is free to change: a save publishes the next generation and prunes the
// one this picked. That is a retry over the new listing, not a failure, and
// not a raw "no such file" for an operator whose session exists.
func (s *Store) readCurrent(id string) (int, string, []byte, error) {
	gen, path, raw, _, err := s.readCurrentWithInfo(id)
	return gen, path, raw, err
}

func (s *Store) readCurrentWithInfo(id string) (int, string, []byte, os.FileInfo, error) {
	for attempt := 0; ; attempt++ {
		generation, path, err := s.current(id)
		if err != nil || generation == 0 {
			return 0, "", nil, nil, err
		}
		if s.beforeRead != nil {
			s.beforeRead()
		}
		raw, info, err := readBoundedWithLimit(path, maxLoadBytes)
		if err == nil {
			return generation, path, raw, info, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return 0, "", nil, nil, fmt.Errorf("session: reading %s: %w", path, err)
		}
		if attempt+1 >= readAttempts {
			return 0, "", nil, nil, &ConflictError{ID: id,
				Detail: fmt.Sprintf("%s keeps being replaced by another run", path)}
		}
	}
}

// maxLoadBytes bounds what a load will read. A saved session is held to
// DefaultMaxBytes, plus at most one oversize turn, so a file this far past it
// was not written by Save; reading it whole would let whatever put it there
// choose how much memory a resume or a reflection spends.
const maxLoadBytes = 8 * DefaultMaxBytes

// readBounded reads a session file, refusing a symbolic link or any file that
// is not a regular one, and refusing one over maxLoadBytes. The file that is
// read is checked to be the one that was inspected, so a link swapped in
// between the two is refused too. A missing file returns the plain not-exist
// error, which readCurrent retries on.
func readBounded(path string) ([]byte, error) {
	raw, _, err := readBoundedWithLimit(path, maxLoadBytes)
	return raw, err
}

// current reports the newest generation stored for a session, or zero.
func (s *Store) current(id string) (int, string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("session: reading %s: %w", s.dir, err)
	}
	best, path := 0, ""
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		gotID, generation, ok := parseName(entry.Name())
		if !ok || gotID != id || generation <= best {
			continue
		}
		best, path = generation, filepath.Join(s.dir, entry.Name())
	}
	return best, path, nil
}

// prune removes superseded generations (both checkpoint and journal files),
// sessions past the retention bound, and temporary files a dead run left behind.
func (s *Store) prune(id string, keepGeneration, maxSessions int) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-tempMaxAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		nm := entry.Name()
		if strings.HasSuffix(nm, ".tmp") {
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(s.dir, nm))
			}
			continue
		}
		if gotID, generation, ok := parseName(nm); ok && gotID == id && generation < keepGeneration {
			_ = os.Remove(filepath.Join(s.dir, nm))
			continue
		}
		if gotID, generation, ok := parseWALName(nm); ok && gotID == id && generation < keepGeneration {
			_ = os.Remove(filepath.Join(s.dir, nm))
		}
	}

	sessions, err := s.List()
	if s.afterList != nil {
		s.afterList()
	}
	if err != nil || len(sessions) <= maxSessions {
		return
	}
	for _, stale := range sessions[maxSessions:] {
		if s.removeSession(stale.ID, stale.Generation, stale.UpdatedAt) {
			s.deleteState(stale.ID)
		}
	}
}

// removeSession unlinks the generations (checkpoint and journal) of a session
// up to and including through, the newest the retention listing saw, unless
// another run published a newer generation or appended to the journal after
// the listing declared it stale.
//
// Not every generation on disk now: another run may have resumed this session
// and published a newer one (or appended a turn to its journal) after the
// listing declared it stale, and that save was reported to its operator as
// durable. Left alone, it also makes the session current again rather than lost.
func (s *Store) removeSession(id string, through int, seenUpdatedAt time.Time) bool {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return false
	}
	// Check whether another run updated this session after List() ran, either
	// by publishing a newer generation or by appending to generation through's
	// journal.
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if gotID, generation, ok := parseName(entry.Name()); ok && gotID == id && generation > through {
			return false
		}
	}
	if walTs, ok := walWrittenAt(filepath.Join(s.dir, walName(id, through))); ok && walTs.After(seenUpdatedAt) {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		nm := entry.Name()
		if gotID, generation, ok := parseName(nm); ok && gotID == id && generation <= through {
			_ = os.Remove(filepath.Join(s.dir, nm))
			continue
		}
		if gotID, generation, ok := parseWALName(nm); ok && gotID == id && generation <= through {
			_ = os.Remove(filepath.Join(s.dir, nm))
		}
	}
	return true
}

func name(id string, generation int) string {
	return fmt.Sprintf("%s.%d.json", id, generation)
}

func parseName(base string) (string, int, bool) {
	rest, ok := strings.CutSuffix(base, ".json")
	if !ok {
		return "", 0, false
	}
	id, gen, ok := strings.Cut(rest, ".")
	if !ok || !validID(id) {
		return "", 0, false
	}
	generation, err := strconv.Atoi(gen)
	if err != nil || generation <= 0 {
		return "", 0, false
	}
	return id, generation, true
}

// writtenAt reports when a session file was written.
//
// It reads the stamp the file records rather than trusting its modification
// time. Modification time is the obvious answer and the wrong one: several
// filesystems keep it to whole seconds, so two sessions written in the same
// second would tie and "the most recent session" would name whichever the
// directory happened to yield first. --continue resuming an arbitrary one of
// two conversations is precisely the silent wrong answer this package is
// built to avoid.
//
// Only the head of the file is read. The stamp is a header field and the
// events follow it, so the cost does not scale with the session — which is
// what makes it affordable to do this for every session on every listing.
func writtenAt(path string, entry os.DirEntry) time.Time {
	fallback := time.Time{}
	if info, err := entry.Info(); err == nil {
		fallback = info.ModTime()
	}
	file, err := os.Open(path)
	if err != nil {
		return fallback
	}
	defer func() { _ = file.Close() }()

	var head [1024]byte
	n, err := file.Read(head[:])
	if n == 0 || (err != nil && n == 0) {
		return fallback
	}
	const key = `"updated_at":"`
	start := strings.Index(string(head[:n]), key)
	if start < 0 {
		return fallback
	}
	rest := string(head[start+len(key) : n])
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return fallback
	}
	stamp, err := time.Parse(time.RFC3339Nano, rest[:end])
	if err != nil {
		return fallback
	}
	return stamp
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func countTurns(events []Event) int {
	turns := 0
	for _, event := range events {
		if event.Type == TurnStart {
			turns++
		}
	}
	return turns
}

// trimToBudget drops whole turns off the front until the encoded events fit.
//
// Whole turns, because a turn is the smallest unit whose removal leaves a
// coherent history: it opens with the user message that started it, so what
// remains still begins where a conversation begins rather than at an assistant
// message answering a prompt that is no longer there.
//
// The most recent turn is never dropped. A bound that could discard the turn
// being resumed would make "resume" mean "start over", which is the failure
// this whole file exists to rule out — so an outsized final turn is written
// and flagged instead.
func trimToBudget(events []Event, maxBytes int) (int, int, bool, []json.RawMessage, error) {
	perEvent, err := encodeEvents(events)
	if err != nil {
		return 0, 0, false, nil, err
	}
	from, dropped, oversize := trimEncoded(events, perEvent, maxBytes)
	return from, dropped, oversize, perEvent, nil
}

// encodeEvents is each event's encoding, as the file holds it.
func encodeEvents(events []Event) ([]json.RawMessage, error) {
	perEvent := make([]json.RawMessage, len(events))
	for i, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			return nil, fmt.Errorf("session: encoding event %d: %w", event.Seq, err)
		}
		perEvent[i] = encoded
	}
	return perEvent, nil
}

// trimEncoded is trimToBudget over events already encoded, which is what lets
// a save reuse the encodings an earlier save made.
func trimEncoded(events []Event, perEvent []json.RawMessage, maxBytes int) (int, int, bool) {
	total := arrayLen(perEvent)
	if total <= maxBytes {
		return 0, 0, false
	}

	// Turn boundaries, as index ranges over the event slice. A turn starts at
	// its turn/start, pulled back over the prompt-assembly records that sit
	// directly before it: both faces record how a turn's prompt was assembled
	// before the loop opens the turn, so that record belongs to the turn it
	// describes and must be kept or dropped with it, not with the turn before.
	// Events ahead of the first turn form a leading group that is dropped first
	// and is not a turn, so it is never counted as one.
	var starts []int
	for i, event := range events {
		if event.Type != TurnStart {
			continue
		}
		start := i
		for start > 0 && events[start-1].Type == PromptAssembled &&
			(len(starts) == 0 || start-1 >= starts[len(starts)-1]+1) {
			start--
		}
		starts = append(starts, start)
	}
	leading := len(starts) > 0 && starts[0] > 0
	if leading {
		starts = append([]int{0}, starts...)
	}
	if len(starts) == 0 {
		return 0, 0, total > maxBytes
	}

	groups, from := 0, 0
	for total > maxBytes && groups < len(starts)-1 {
		for i := starts[groups]; i < starts[groups+1]; i++ {
			// The element and the comma that followed it. The kept tail is
			// never empty (the last group is never dropped), so a dropped
			// prefix always takes one comma per element, as arrayLen counts.
			total -= len(perEvent[i]) + 1
		}
		groups++
		from = starts[groups]
	}
	dropped := groups
	if leading && groups > 0 {
		dropped--
	}
	return from, dropped, total > maxBytes
}

// arrayLen is the byte length of joinArray(elements): the two brackets, every
// element, and one comma between each neighbouring pair, so n-1 commas and none
// for an empty or single-element array. It is the one place the budget and the
// encoder agree on that count.
func arrayLen(elements []json.RawMessage) int {
	size := len("[]")
	for _, e := range elements {
		size += len(e)
	}
	if len(elements) > 1 {
		size += len(elements) - 1
	}
	return size
}

// joinArray assembles already-encoded elements into a JSON array.
func joinArray(elements []json.RawMessage) json.RawMessage {
	out := make(json.RawMessage, 0, arrayLen(elements))
	out = append(out, '[')
	for i, e := range elements {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, e...)
	}
	return append(out, ']')
}

// reportedDrops is what a save reports as dropped. A negative delta means the
// previous header claimed more turns than the cumulative count holds, so the header
// lied; it only affects what is reported, so it reads as nothing dropped.
func reportedDrops(hadFile bool, cumulative, before, dropped int) int {
	if !hadFile {
		return dropped
	}
	return max(cumulative-before, 0)
}
