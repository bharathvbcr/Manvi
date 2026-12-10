package session

import (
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

// Store persists session logs under one directory.
type Store struct {
	dir         string
	maxBytes    int
	maxSessions int

	// mu guards the in-memory maps below (seen, meta, locks) and is never
	// held across disk I/O or directory scans. Concurrent saves for different
	// sessions acquire distinct per-session mutexes from locks so their disk
	// writes and fsyncs run in parallel.
	mu    sync.Mutex
	locks map[string]*sync.Mutex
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
		dir:         dir,
		maxBytes:    DefaultMaxBytes,
		maxSessions: DefaultMaxSessions,
		locks:       map[string]*sync.Mutex{},
		seen:        map[string]string{},
		meta:        map[string]headerMeta{},
	}
}

// sessionLock returns the mutex serialising saves for one session id.
func (s *Store) sessionLock(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	mu := s.locks[id]
	if mu == nil {
		mu = &sync.Mutex{}
		s.locks[id] = mu
	}
	return mu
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
	generation, path, raw, err := s.readCurrent(id)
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
	s.rememberMetaLocked(id, headerMeta{CreatedAt: doc.CreatedAt, TrimmedTurns: doc.TrimmedTurns})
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

	sessionMu := s.sessionLock(id)
	sessionMu.Lock()
	defer sessionMu.Unlock()

	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return SaveReport{}, fmt.Errorf("session: creating %s: %w", s.dir, err)
	}

	generation, path, existing, err := s.readCurrent(id)
	if err != nil {
		return SaveReport{}, err
	}
	createdAt := time.Now().UTC()
	trimmedBefore := 0
	if generation > 0 {
		s.mu.Lock()
		want, seenOK := s.seen[id]
		doc, metaOK := s.meta[id]
		s.mu.Unlock()
		if !seenOK || want != digest(existing) {
			return SaveReport{}, &ConflictError{ID: id,
				Detail: fmt.Sprintf("%s no longer holds the contents this run loaded", path)}
		}
		// Only the fields before the events: decoding into the whole header
		// copied every event of the previous generation to read two numbers.
		if !metaOK {
			metaOK = json.Unmarshal(existing, &doc) == nil
		}
		if metaOK {
			// The earlier count is what the report is measured against; a header
			// without a creation date still states it, so it is read either way.
			trimmedBefore = doc.TrimmedTurns
			if !doc.CreatedAt.IsZero() {
				createdAt = doc.CreatedAt
			}
		}
	}

	// Turns dropped before the log's first event, which the log never held. The
	// in-memory log keeps every event it was given, so a second save of it trims the
	// same turns again; counting them on top of the file's count made a cached
	// store disagree with a fresh one that loaded the trimmed file.
	droppedBefore := log.droppedBefore()
	from, droppedTurns, oversize := trimEncoded(events, perEvent, s.maxBytes)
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
			from, droppedTurns, oversize = trimEncoded(events, perEvent, max(s.maxBytes-len(carried)-1, 0))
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
	body, err := json.Marshal(header{
		Version:      FormatVersion,
		ID:           id,
		CreatedAt:    createdAt,
		UpdatedAt:    time.Now().UTC(),
		Turns:        countTurns(kept),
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
	s.mu.Lock()
	s.seen[id] = digest(body)
	s.rememberMetaLocked(id, headerMeta{CreatedAt: createdAt, TrimmedTurns: cumulative})
	s.mu.Unlock()

	// Pruning is best-effort on purpose: the session is already durable, and
	// failing the run because an old generation could not be unlinked would
	// turn a housekeeping problem into a lost turn. What it must not do is
	// skip silently forever — the next save tries again, over the same
	// directory, and the bound is on what accumulates rather than on any one
	// removal succeeding.
	s.prune(id, generation+1)

	return SaveReport{
		ID: id, Path: target, Generation: generation + 1,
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

// rememberMetaLocked records what the file just read or written says about
// itself. Caller must hold s.mu. A file without a creation date is not
// remembered, so the next save parses it as it always did.
func (s *Store) rememberMetaLocked(id string, m headerMeta) {
	if m.CreatedAt.IsZero() {
		delete(s.meta, id)
		return
	}
	s.meta[id] = m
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
	for attempt := 0; ; attempt++ {
		generation, path, err := s.current(id)
		if err != nil || generation == 0 {
			return 0, "", nil, err
		}
		if s.beforeRead != nil {
			s.beforeRead()
		}
		raw, err := readBounded(path)
		if err == nil {
			return generation, path, raw, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return 0, "", nil, fmt.Errorf("session: reading %s: %w", path, err)
		}
		if attempt+1 >= readAttempts {
			return 0, "", nil, &ConflictError{ID: id,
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
	// Inspected and opened through a root on the session directory, so neither
	// can leave it whatever the name resolves to.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	linkInfo, err := root.Lstat(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	if !linkInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("session: refusing %s: it is not a regular file (a symbolic link or special file is not a session)", path)
	}
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(linkInfo, info) {
		return nil, fmt.Errorf("session: refusing %s: it changed while it was being opened", path)
	}
	if info.Size() > maxLoadBytes {
		return nil, fmt.Errorf("session: refusing %s: it is %d bytes, over the %d-byte load bound", path, info.Size(), maxLoadBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxLoadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxLoadBytes {
		return nil, fmt.Errorf("session: refusing %s: it grew past the %d-byte load bound while being read", path, maxLoadBytes)
	}
	return raw, nil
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

// prune removes superseded generations, sessions past the retention bound, and
// temporary files a dead run left behind.
func (s *Store) prune(id string, keepGeneration int) {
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
		gotID, generation, ok := parseName(nm)
		if ok && gotID == id && generation < keepGeneration {
			_ = os.Remove(filepath.Join(s.dir, nm))
		}
	}

	sessions, err := s.List()
	if s.afterList != nil {
		s.afterList()
	}
	if err != nil || len(sessions) <= s.maxSessions {
		return
	}
	for _, stale := range sessions[s.maxSessions:] {
		if stale.ID == id {
			continue
		}
		staleMu := s.sessionLock(stale.ID)
		if !staleMu.TryLock() {
			// Another goroutine on this Store is actively saving stale.ID, so
			// it is not stale; skipping avoids both deadlock and evicting an
			// active session's seen/meta state.
			continue
		}
		s.removeSession(stale.ID, stale.Generation)
		s.mu.Lock()
		delete(s.seen, stale.ID)
		delete(s.meta, stale.ID)
		s.mu.Unlock()
		staleMu.Unlock()
	}
}

// removeSession unlinks the generations of a session up to and including
// through, the newest the retention listing saw.
//
// Not every generation on disk now: another run may have resumed this session
// and published a newer one after the listing declared it stale, and that
// generation is a save that was reported to its operator as durable. Left
// alone, it also makes the session current again rather than lost.
func (s *Store) removeSession(id string, through int) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		gotID, generation, ok := parseName(entry.Name())
		if ok && gotID == id && generation <= through {
			_ = os.Remove(filepath.Join(s.dir, entry.Name()))
		}
	}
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
