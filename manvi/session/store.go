package session

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// The file format is one JSON document per generation:
//
//	{"manvi_session":1,"id":…,"created_at":…,"checksum":"sha256:…","events":[…]}
//
// written as <dir>/<id>.<generation>.json. Three properties follow from that
// layout, and each one exists to close a failure this package must not have.
//
// Atomicity: a generation is written to a temporary file, synced, and then
// linked into place. os.Link fails rather than overwrites, so two runs racing
// to save the same session cannot interleave and cannot silently clobber one
// another — the loser is told. A run that dies mid-write leaves a temporary
// file that nothing reads and the next save removes; the last complete
// generation is untouched, so a crash cannot poison the next resume.
//
// Integrity: the checksum covers the exact encoded event bytes. A file that
// has been truncated fails to parse; one that has been altered in place fails
// the checksum. Either way Load returns an error naming the file. It never
// returns an empty log — a session that could not be read must not be
// indistinguishable from a session with nothing in it, because resuming into
// an empty history looks exactly like a fresh start and produces a turn that
// silently forgot everything it was supposed to continue.
//
// Boundedness: a session's oldest whole turns are dropped once the file
// exceeds a size bound, and the sessions directory keeps only its most recent
// entries. Both are recorded in the header and reported by Load, because a
// history that quietly lost its beginning is a history that lies about what
// the model saw.

// FormatVersion is the on-disk layout this package writes and accepts.
const FormatVersion = 1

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
	// periodicSweepInterval bounds how many steady-state saves can run between
	// full directory sweeps for stale temporary files or leftover generations.
	periodicSweepInterval = 64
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

// cachedFile records the last known on-disk generation and file identity for a
// session so steady-state saves can verify it with os.Stat + os.SameFile
// instead of re-reading and hashing the entire previous file.
type cachedFile struct {
	generation int
	path       string
	info       os.FileInfo
}

// sessionLock serialises concurrent saves for one session ID while allowing
// distinct sessions to perform their disk I/O in parallel.
type sessionLock struct {
	mu   sync.Mutex
	refs int
}

// Store persists session logs under one directory.
type Store struct {
	dir         string
	maxBytes    int
	maxSessions int

	mu sync.Mutex
	// sessionLocks maps active session IDs to refcounted per-session mutexes.
	sessionLocks map[string]*sessionLock
	// seen records the whole-file digest this process last read or wrote for a
	// session. A save compares the file on disk against it, which is what
	// catches a second run that saved and pruned in between — the generation
	// number alone would not, because that run's prune makes its newer file
	// look like the one this run loaded.
	seen map[string]string
	// meta is the dates and counts of the file seen holds the digest of, so a
	// save need not parse the previous generation to read them. Present only
	// when that file carried a creation date.
	meta map[string]headerMeta
	// files records the last known generation and file identity for each
	// session alongside seen and meta.
	files map[string]cachedFile
	// savesSinceSweep counts steady-state saves since the last full directory
	// sweep.
	savesSinceSweep int

	// Seams for the tests of the windows between a directory listing and the
	// act it justifies, which are too narrow to hit by chance. Nil in
	// production.
	afterList  func()
	beforeRead func()
	// writeStep is called as a save passes each named step of writeNew, so a
	// test can stop the process at exactly that point. Nil in production.
	writeStep func(step string)
}

// NewStore returns a store over dir. The directory is created on first save.
func NewStore(dir string) *Store {
	return &Store{
		dir:          dir,
		maxBytes:     DefaultMaxBytes,
		maxSessions:  DefaultMaxSessions,
		sessionLocks: map[string]*sessionLock{},
		seen:         map[string]string{},
		meta:         map[string]headerMeta{},
		files:        map[string]cachedFile{},
	}
}

// lockSession acquires the per-session mutex for id and returns a function that
// releases it. s.mu is held only for the brief map lookup/update.
func (s *Store) lockSession(id string) func() {
	s.mu.Lock()
	if s.sessionLocks == nil {
		s.sessionLocks = map[string]*sessionLock{}
	}
	entry, ok := s.sessionLocks[id]
	if !ok {
		entry = &sessionLock{}
		s.sessionLocks[id] = entry
	}
	entry.refs++
	s.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		s.mu.Lock()
		entry.refs--
		if entry.refs == 0 && s.sessionLocks[id] == entry {
			delete(s.sessionLocks, id)
		}
		s.mu.Unlock()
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
		newest[id] = Summary{
			ID: id, Generation: generation,
			Path:      path,
			UpdatedAt: writtenAt(path, entry),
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
	generation, path, raw, info, err := s.readCurrentInfo(id)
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
	if doc.Version != FormatVersion {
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

	s.mu.Lock()
	s.seen[id] = digest(raw)
	s.rememberMeta(id, headerMeta{CreatedAt: doc.CreatedAt, TrimmedTurns: doc.TrimmedTurns})
	if info != nil {
		if s.files == nil {
			s.files = map[string]cachedFile{}
		}
		s.files[id] = cachedFile{generation: generation, path: path, info: info}
	}
	s.mu.Unlock()

	return log, LoadReport{
		ID: id, Path: path, Generation: generation,
		Events: len(events), Turns: doc.Turns,
		TrimmedTurns: doc.TrimmedTurns, Oversize: doc.Oversize,
		CreatedAt: doc.CreatedAt, UpdatedAt: doc.UpdatedAt,
		IgnoredCompactions: ignored,
	}, nil
}

// Save writes the log as this session's next generation.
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

	unlock := s.lockSession(id)
	defer unlock()

	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return SaveReport{}, fmt.Errorf("session: creating %s: %w", s.dir, err)
	}

	s.mu.Lock()
	maxBytes := s.maxBytes
	maxSessions := s.maxSessions
	writeStep := s.writeStep
	afterList := s.afterList
	hasBeforeRead := s.beforeRead != nil
	seenDigest, hasSeen := s.seen[id]
	cachedMeta, hasMeta := s.meta[id]
	cached, hasCached := s.files[id]
	s.mu.Unlock()

	createdAt := time.Now().UTC()
	trimmedBefore := 0
	generation := 0
	prevPath := ""

	fastVerified := false
	if hasCached && hasSeen && hasMeta && !hasBeforeRead && cached.generation > 0 && cached.info != nil {
		if statInfo, err := os.Stat(cached.path); err == nil && sameCachedFile(cached.info, statInfo) {
			generation = cached.generation
			prevPath = cached.path
			trimmedBefore = cachedMeta.TrimmedTurns
			if !cachedMeta.CreatedAt.IsZero() {
				createdAt = cachedMeta.CreatedAt
			}
			fastVerified = true
		}
	}
	if !fastVerified {
		var existing []byte
		var err error
		generation, prevPath, existing, _, err = s.readCurrentInfo(id)
		if err != nil {
			return SaveReport{}, err
		}
		if generation > 0 {
			if !hasSeen || seenDigest != digest(existing) {
				return SaveReport{}, &ConflictError{ID: id,
					Detail: fmt.Sprintf("%s no longer holds the contents this run loaded", prevPath)}
			}
			// Only the fields before the events: decoding into the whole header
			// copied every event of the previous generation to read two numbers.
			doc, ok := cachedMeta, hasMeta
			if !ok {
				ok = json.Unmarshal(existing, &doc) == nil
			}
			if ok {
				// The earlier count is what the report is measured against; a header
				// without a creation date still states it, so it is read either way.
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
	cumulative := saturatingAdd(droppedBefore, droppedTurns)
	// What this save dropped, for the report: against the previous file when there
	// is one, and against the log's own events when there is not.
	reported := reportedDrops(generation > 0, cumulative, trimmedBefore, droppedTurns)

	eventsChecksum := eventsDigest(keptEncoded)
	prefixDoc, err := json.Marshal(header{
		Version:      FormatVersion,
		ID:           id,
		CreatedAt:    createdAt,
		UpdatedAt:    time.Now().UTC(),
		Turns:        countTurns(kept),
		TrimmedTurns: cumulative,
		Oversize:     oversize,
		Checksum:     eventsChecksum,
		Events:       json.RawMessage("[]"),
	})
	if err != nil {
		return SaveReport{}, fmt.Errorf("session: encoding session %s: %w", id, err)
	}
	if !bytes.HasSuffix(prefixDoc, []byte("[]}")) {
		return SaveReport{}, fmt.Errorf("session: encoding session %s: unexpected header layout", id)
	}
	prefix := prefixDoc[:len(prefixDoc)-3]
	totalSize := len(prefix) + arrayLen(keptEncoded) + len("}\n")
	// Save and Load share one bound. An oversize final turn is kept past the
	// byte budget, but not past what Load will read: a session that could be
	// written and never resumed is "resume means start over" by another door.
	if totalSize > maxLoadBytes {
		return SaveReport{}, &TooLargeError{ID: id, Size: totalSize, Limit: maxLoadBytes}
	}

	nextGen := generation + 1
	target := filepath.Join(s.dir, name(id, nextGen))
	fileDigest, info, err := writeNewStream(s.dir, target, id, writeStep, func(w io.Writer) error {
		if _, err := w.Write(prefix); err != nil {
			return err
		}
		if _, err := w.Write([]byte{'['}); err != nil {
			return err
		}
		comma := []byte{','}
		for i, e := range keptEncoded {
			if i > 0 {
				if _, err := w.Write(comma); err != nil {
					return err
				}
			}
			if _, err := w.Write(e); err != nil {
				return err
			}
		}
		_, err := w.Write([]byte("]}\n"))
		return err
	})
	if err != nil {
		return SaveReport{}, err
	}

	s.mu.Lock()
	s.seen[id] = fileDigest
	s.rememberMeta(id, headerMeta{CreatedAt: createdAt, TrimmedTurns: cumulative})
	if info != nil {
		if s.files == nil {
			s.files = map[string]cachedFile{}
		}
		s.files[id] = cachedFile{generation: nextGen, path: target, info: info}
	}
	needSweep := generation == 0
	if !needSweep {
		s.savesSinceSweep++
		if s.savesSinceSweep >= periodicSweepInterval {
			needSweep = true
		}
	}
	if needSweep {
		s.savesSinceSweep = 0
	}
	s.mu.Unlock()

	// Pruning is best-effort on purpose: the session is already durable, and
	// failing the run because an old generation could not be unlinked would
	// turn a housekeeping problem into a lost turn. Steady-state saves unlink
	// the known previous generation directly; full directory retention pruning
	// and stale temp-file sweeping run when creating a new session or when the
	// periodic sweep threshold triggers.
	if prevPath != "" {
		removeBestEffort(prevPath)
	}
	if needSweep {
		s.pruneDirectory(id, nextGen, maxSessions, afterList)
	}

	return SaveReport{
		ID: id, Path: target, Generation: nextGen,
		Events: len(kept), TrimmedTurns: reported, Oversize: oversize,
	}, nil
}

// saturatingAdd is a+b for non-negative counts, held at the largest int rather
// than wrapping negative when a header already sits at the limit.
func saturatingAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// rememberMeta records what the file just read or written says about itself.
// A file without a creation date is not remembered, so the next save parses it
// as it always did.
func (s *Store) rememberMeta(id string, m headerMeta) {
	if m.CreatedAt.IsZero() {
		delete(s.meta, id)
		return
	}
	s.meta[id] = m
}

var saveBufPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(io.Discard, 64<<10)
	},
}

type boundedWriter struct {
	w       io.Writer
	written int
	limit   int
	id      string
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if b.written+len(p) > b.limit {
		return 0, &TooLargeError{ID: b.id, Size: b.written + len(p), Limit: b.limit}
	}
	n, err := b.w.Write(p)
	b.written += n
	return n, err
}

func sameCachedFile(a, b os.FileInfo) bool {
	return a != nil && b != nil &&
		b.Mode().IsRegular() &&
		os.SameFile(a, b) &&
		a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime())
}

// writeNew materialises body at target, which must not already exist.
//
// The temporary file is synced before it is linked, so the bytes are on the
// disk before the name that will be read points at them. Link rather than
// rename because rename replaces: if another run already published this
// generation, this one must fail rather than quietly win.
func writeNew(dir, target string, body []byte, step func(string)) error {
	id, _, _ := parseName(filepath.Base(target))
	_, _, err := writeNewStream(dir, target, id, step, func(w io.Writer) error {
		_, err := w.Write(body)
		return err
	})
	return err
}

// writeNewStream streams a document into a temporary file while hashing it,
// syncs the file, atomically links it to target, and syncs the directory.
// It returns the whole-file sha256 digest and the synced file's os.FileInfo.
func writeNewStream(dir, target, id string, step func(string), write func(io.Writer) error) (string, os.FileInfo, error) {
	at := func(name string) {
		if step != nil {
			step(name)
		}
	}
	tmp, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return "", nil, fmt.Errorf("session: creating a temporary file in %s: %w", dir, err)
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

	bw, ok := saveBufPool.Get().(*bufio.Writer)
	if !ok || bw == nil {
		bw = bufio.NewWriterSize(tmp, 64<<10)
	} else {
		bw.Reset(tmp)
	}
	defer func() {
		bw.Reset(io.Discard)
		saveBufPool.Put(bw)
	}()

	fileHash := sha256.New()
	cw := &boundedWriter{
		w:     io.MultiWriter(bw, fileHash),
		limit: maxLoadBytes,
		id:    id,
	}
	if err := write(cw); err != nil {
		var tooLarge *TooLargeError
		if errors.As(err, &tooLarge) {
			return "", nil, err
		}
		return "", nil, fmt.Errorf("session: writing %s: %w", tmpName, err)
	}
	if err := bw.Flush(); err != nil {
		return "", nil, fmt.Errorf("session: writing %s: %w", tmpName, err)
	}
	at("written")
	if err := tmp.Sync(); err != nil {
		return "", nil, fmt.Errorf("session: syncing %s: %w", tmpName, err)
	}
	at("synced")
	info, err := tmp.Stat()
	if err != nil {
		return "", nil, fmt.Errorf("session: stating %s: %w", tmpName, err)
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return "", nil, fmt.Errorf("session: closing %s: %w", tmpName, err)
	}
	if err := os.Link(tmpName, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			parsedID, generation, _ := parseName(filepath.Base(target))
			return "", nil, &ConflictError{ID: parsedID,
				Detail: fmt.Sprintf("another run already published generation %d", generation)}
		}
		return "", nil, fmt.Errorf("session: publishing %s: %w", target, err)
	}
	at("linked")
	// Syncing the file put the bytes on the disk; syncing the directory is what
	// puts the *name* there. Without this the log survives a crash only as an
	// unreferenced inode: the generation that was published reads back as
	// missing, and a log whose last turns can vanish is not the record the
	// projection is allowed to assume it is.
	if err := syncdir.Dir(dir); err != nil {
		return "", nil, fmt.Errorf("session: syncing %s after publishing %s: %w", dir, target, err)
	}
	at("published")
	var sum [sha256.Size]byte
	return "sha256:" + hex.EncodeToString(fileHash.Sum(sum[:0])), info, nil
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
	generation, path, raw, _, err := s.readCurrentInfo(id)
	return generation, path, raw, err
}

func (s *Store) readCurrentInfo(id string) (int, string, []byte, os.FileInfo, error) {
	for attempt := 0; ; attempt++ {
		generation, path, err := s.current(id)
		if err != nil || generation == 0 {
			return 0, "", nil, nil, err
		}
		if s.beforeRead != nil {
			s.beforeRead()
		}
		raw, info, err := readBoundedInfo(path)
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
	raw, _, err := readBoundedInfo(path)
	return raw, err
}

func readBoundedInfo(path string) ([]byte, os.FileInfo, error) {
	// Inspected and opened through a root on the session directory, so neither
	// can leave it whatever the name resolves to.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	linkInfo, err := root.Lstat(filepath.Base(path))
	if err != nil {
		return nil, nil, err
	}
	if !linkInfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("session: refusing %s: it is not a regular file (a symbolic link or special file is not a session)", path)
	}
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(linkInfo, info) {
		return nil, nil, fmt.Errorf("session: refusing %s: it changed while it was being opened", path)
	}
	if info.Size() > maxLoadBytes {
		return nil, nil, fmt.Errorf("session: refusing %s: it is %d bytes, over the %d-byte load bound", path, info.Size(), maxLoadBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxLoadBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > maxLoadBytes {
		return nil, nil, fmt.Errorf("session: refusing %s: it grew past the %d-byte load bound while being read", path, maxLoadBytes)
	}
	return raw, info, nil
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

// pruneDirectory removes leftover superseded generations of id, stale
// temporary files, and sessions past the retention bound in a single os.ReadDir
// pass without calling List().
func (s *Store) pruneDirectory(id string, keepGeneration, maxSessions int, afterList func()) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}

	type genEntry struct {
		generation int
		name       string
	}
	type bestEntry struct {
		generation int
		name       string
		entry      os.DirEntry
	}

	cutoff := time.Now().Add(-tempMaxAge)
	newest := map[string]bestEntry{}
	allGens := map[string][]genEntry{}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		nm := entry.Name()
		if strings.HasSuffix(nm, ".tmp") {
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				removeBestEffort(filepath.Join(s.dir, nm))
			}
			continue
		}
		gotID, generation, ok := parseName(nm)
		if !ok {
			continue
		}
		if gotID == id && generation < keepGeneration {
			removeBestEffort(filepath.Join(s.dir, nm))
			continue
		}
		allGens[gotID] = append(allGens[gotID], genEntry{generation: generation, name: nm})
		if cur, exists := newest[gotID]; !exists || generation > cur.generation {
			newest[gotID] = bestEntry{generation: generation, name: nm, entry: entry}
		}
	}

	if afterList != nil {
		afterList()
	}
	if len(newest) <= maxSessions {
		return
	}

	sessions := make([]Summary, 0, len(newest))
	for sid, b := range newest {
		path := filepath.Join(s.dir, b.name)
		sessions = append(sessions, Summary{
			ID:         sid,
			Generation: b.generation,
			Path:       path,
			UpdatedAt:  writtenAt(path, b.entry),
		})
	}
	sort.Slice(sessions, func(i, j int) bool {
		if !sessions[i].UpdatedAt.Equal(sessions[j].UpdatedAt) {
			return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
		}
		return sessions[i].ID < sessions[j].ID
	})

	for _, stale := range sessions[maxSessions:] {
		// Unlink only generations seen in the single listing up to and including
		// stale.Generation: another run may have resumed this session and
		// published a newer generation after the listing declared it stale.
		for _, g := range allGens[stale.ID] {
			if g.generation <= stale.Generation {
				removeBestEffort(filepath.Join(s.dir, g.name))
			}
		}
		s.mu.Lock()
		if cf, ok := s.files[stale.ID]; !ok || cf.generation <= stale.Generation {
			delete(s.seen, stale.ID)
			delete(s.meta, stale.ID)
			delete(s.files, stale.ID)
		}
		s.mu.Unlock()
	}
}

func removeBestEffort(path string) {
	_ = os.Remove(path)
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

// eventsDigest computes the SHA-256 checksum of joinArray(elements) in a single
// streaming pass without allocating the joined JSON array.
func eventsDigest(elements []json.RawMessage) string {
	h := sha256.New()
	var b [1]byte
	b[0] = '['
	_, _ = h.Write(b[:])
	comma := [1]byte{','}
	for i, e := range elements {
		if i > 0 {
			_, _ = h.Write(comma[:])
		}
		_, _ = h.Write(e)
	}
	b[0] = ']'
	_, _ = h.Write(b[:])
	var sum [sha256.Size]byte
	return "sha256:" + hex.EncodeToString(h.Sum(sum[:0]))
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
