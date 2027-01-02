package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// A session that only exists in memory is a session that can be driven exactly
// once. That is fine for a face a human is sitting in front of, and wrong for
// every other caller: a CI job that retries, a script that iterates on one
// task, a benchmark that measures the second turn. Each of those re-pays the
// whole prompt's prefill — twenty to thirty-five seconds against a local
// server — to arrive back at a history the harness already had.
//
// So the log is durable, and it is durable as *the log*: the store holds
// events, and a resumed run rebuilds a Log from them and projects it through
// DeriveMessages like any other. There is deliberately no second path that
// turns storage into messages.
//
// Storage uses an indexed pure-Go SQLite database (<dir>/sessions.sqlite)
// configured with WAL journaling, synchronous=FULL, and foreign_keys=ON.
// Steady-state saves append only events with seq > lastSavedSeq inside a single
// BEGIN IMMEDIATE transaction, checking the stored generation for optimistic
// concurrency and enforcing byte and session retention atomically. Every event
// row carries a SHA-256 checksum over its columns so in-place corruption is
// detected on read. Legacy FormatVersion = 1 JSON files (<id>.<gen>.json) are
// discovered read-only by List and checksum-verified and imported on Load.

// FormatVersion is the legacy JSON on-disk layout this package still accepts
// for read-only discovery and import.
const FormatVersion = 1

const (
	// DefaultMaxBytes bounds one session's serialized event budget. Beyond it
	// the oldest whole turns are dropped: whole, so that a surviving turn
	// always begins where a turn begins rather than in the middle of a tool
	// exchange.
	DefaultMaxBytes = 8 << 20
	// DefaultMaxSessions bounds how many sessions the store keeps.
	DefaultMaxSessions = 50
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

// CorruptError reports a session store or file that could not be trusted.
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

// TooLargeError reports a session whose data would exceed what Load will read.
// Save refuses it rather than write a session that could never be resumed; the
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
	// IgnoredCompactions counts compaction records in the session that name a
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

// sessionLock serialises concurrent saves for one session ID while allowing
// distinct sessions to encode payloads in parallel.
type sessionLock struct {
	mu   sync.Mutex
	refs int
}

// Store persists session logs under one directory backed by SQLite WAL.
type Store struct {
	dir                  string
	maxBytes             int
	maxSessions          int
	maxTerminalSchedules int

	mu             sync.Mutex
	db             *sql.DB
	sessionLocks   map[string]*sessionLock
	knownGen       map[string]int
	knownLastSeq   map[string]int
	knownTrimmed   map[string]int
	knownCreatedAt map[string]time.Time

	// Test seams; nil in production.
	Now        func() time.Time
	afterList  func()
	beforeRead func()
	writeStep  func(step string)
	initSchema func(*sql.DB) error
}

func (s *Store) clock() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// NewStore returns a store over dir. The directory and database are created on
// first save or legacy import.
func NewStore(dir string) *Store {
	return &Store{
		dir:                  dir,
		maxBytes:             DefaultMaxBytes,
		maxSessions:          DefaultMaxSessions,
		maxTerminalSchedules: DefaultMaxTerminalSchedules,
		sessionLocks:         map[string]*sessionLock{},
		knownGen:             map[string]int{},
		knownLastSeq:         map[string]int{},
		knownTrimmed:         map[string]int{},
		knownCreatedAt:       map[string]time.Time{},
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

// List returns the stored sessions, most recently written first. It discovers
// both SQLite sessions and unimported legacy FormatVersion = 1 JSON files
// without mutating disk.
func (s *Store) List() ([]Summary, error) {
	db, err := s.openDB(false)
	if err != nil {
		return nil, err
	}
	legacy, err := s.scanLegacyJSONFiles()
	if err != nil {
		return nil, err
	}
	if db == nil && len(legacy) == 0 {
		return nil, nil
	}

	byID := map[string]Summary{}
	if db != nil {
		rows, err := db.Query(`SELECT id, generation, updated_at FROM sessions ORDER BY updated_at DESC, id ASC`)
		if err != nil {
			if isSQLiteCorrupt(err) {
				return nil, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
			}
			return nil, fmt.Errorf("session: listing %s: %w", s.dbPath(), err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id         string
				generation int
				updatedStr string
			)
			if err := rows.Scan(&id, &generation, &updatedStr); err != nil {
				return nil, fmt.Errorf("session: scanning session list: %w", err)
			}
			updatedAt, _ := time.Parse(time.RFC3339Nano, updatedStr)
			byID[id] = Summary{
				ID:         id,
				Generation: generation,
				Path:       s.dbPath(),
				UpdatedAt:  updatedAt,
			}
		}
		if err := rows.Err(); err != nil {
			if isSQLiteCorrupt(err) {
				return nil, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
			}
			return nil, fmt.Errorf("session: listing %s: %w", s.dbPath(), err)
		}
	}

	for id, info := range legacy {
		if _, exists := byID[id]; exists {
			continue
		}
		byID[id] = Summary{
			ID:         id,
			Generation: info.generation,
			Path:       info.path,
			UpdatedAt:  writtenAt(info.path, info.entry),
		}
	}

	out := make([]Summary, 0, len(byID))
	for _, summary := range byID {
		out = append(out, summary)
	}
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

// Load restores a session's log. If the session exists only as a legacy
// FormatVersion = 1 JSON file, Load validates its checksum and imports it into
// SQLite read-only before restoring.
func (s *Store) Load(id string) (*Log, LoadReport, error) {
	if !validID(id) {
		return nil, LoadReport{}, &NotFoundError{Ref: id}
	}

	if s.beforeRead != nil {
		s.beforeRead()
	}

	db, err := s.openDB(false)
	if err != nil {
		return nil, LoadReport{}, err
	}

	var (
		generation   int
		createdStr   string
		updatedStr   string
		turns        int
		trimmedTurns int
		oversizeInt  int
		lastSeq      int
		eventBytes   int
		eventCount   int
	)
	foundInSQLite := false
	if db != nil {
		err = db.QueryRow(`
			SELECT generation, created_at, updated_at, turns, trimmed_turns, oversize, last_seq, event_bytes, event_count
			FROM sessions WHERE id = ?`, id,
		).Scan(&generation, &createdStr, &updatedStr, &turns, &trimmedTurns, &oversizeInt, &lastSeq, &eventBytes, &eventCount)
		if err == nil {
			foundInSQLite = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			if isSQLiteCorrupt(err) {
				return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
			}
			return nil, LoadReport{}, fmt.Errorf("session: reading session %s: %w", id, err)
		}
	}

	if !foundInSQLite {
		if err := s.importLegacyByID(id); err != nil {
			return nil, LoadReport{}, err
		}
		db, err = s.openDB(false)
		if err != nil {
			return nil, LoadReport{}, err
		}
		if db == nil {
			return nil, LoadReport{}, &NotFoundError{Ref: id}
		}
		err = db.QueryRow(`
			SELECT generation, created_at, updated_at, turns, trimmed_turns, oversize, last_seq, event_bytes, event_count
			FROM sessions WHERE id = ?`, id,
		).Scan(&generation, &createdStr, &updatedStr, &turns, &trimmedTurns, &oversizeInt, &lastSeq, &eventBytes, &eventCount)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, LoadReport{}, &NotFoundError{Ref: id}
		}
		if err != nil {
			if isSQLiteCorrupt(err) {
				return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
			}
			return nil, LoadReport{}, fmt.Errorf("session: reading imported session %s: %w", id, err)
		}
	}

	if arrayLenFromSum(eventBytes, eventCount) > maxLoadBytes {
		return nil, LoadReport{}, fmt.Errorf("session: refusing %s: it is %d bytes, over the %d-byte load bound",
			s.dbPath(), arrayLenFromSum(eventBytes, eventCount), maxLoadBytes)
	}

	rows, err := db.Query(`
		SELECT seq, type, at, turn, step, data, checksum
		FROM events WHERE session_id = ? ORDER BY seq ASC`, id)
	if err != nil {
		if isSQLiteCorrupt(err) {
			return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return nil, LoadReport{}, fmt.Errorf("session: reading events for %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	events := make([]Event, 0, max(eventCount, 0))
	totalDataBytes := 0
	for rows.Next() {
		var (
			seq      int
			typ      string
			atStr    string
			turn     int
			step     int
			data     []byte
			checksum string
		)
		if err := rows.Scan(&seq, &typ, &atStr, &turn, &step, &data, &checksum); err != nil {
			return nil, LoadReport{}, fmt.Errorf("session: scanning event for %s: %w", id, err)
		}
		want := eventRowChecksum(id, seq, Type(typ), atStr, turn, step, data)
		if checksum != want {
			return nil, LoadReport{}, &CorruptError{
				Path:   s.dbPath(),
				Detail: fmt.Sprintf("event %d checksum mismatch: stored %s, computed %s", seq, checksum, want),
			}
		}
		at, err := time.Parse(time.RFC3339Nano, atStr)
		if err != nil {
			return nil, LoadReport{}, &CorruptError{
				Path:   s.dbPath(),
				Detail: fmt.Sprintf("event %d has invalid timestamp %q: %v", seq, atStr, err),
			}
		}
		totalDataBytes += len(data)
		if totalDataBytes > maxLoadBytes {
			return nil, LoadReport{}, fmt.Errorf("session: refusing %s: event payloads exceed %d-byte load bound", s.dbPath(), maxLoadBytes)
		}
		var raw json.RawMessage
		if len(data) > 0 {
			raw = append(json.RawMessage(nil), data...)
		}
		events = append(events, Event{
			Seq:  seq,
			Type: Type(typ),
			At:   at,
			Turn: turn,
			Step: step,
			Data: raw,
		})
	}
	if err := rows.Err(); err != nil {
		if isSQLiteCorrupt(err) {
			return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return nil, LoadReport{}, fmt.Errorf("session: reading events for %s: %w", id, err)
	}
	if len(events) == 0 {
		return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: "it carries no events"}
	}

	log, err := RestoreLog(events)
	if err != nil {
		return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
	}
	ignored, err := log.IgnoredCompactions()
	if err != nil {
		return nil, LoadReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
	}
	log.assumeTrimmedThrough(trimmedTurns)

	minSeq := events[0].Seq
	maxSeq := events[len(events)-1].Seq
	if maxSeq > lastSeq {
		lastSeq = maxSeq
	}
	// Evict cold payloads from RAM now that the warm projection is built; any
	// future Events()/PublicEvents()/cold rebuild pages them from SQLite.
	log.attachAndEvict(s, id, minSeq, maxSeq)

	createdAt, _ := time.Parse(time.RFC3339Nano, createdStr)
	updatedAt, _ := time.Parse(time.RFC3339Nano, updatedStr)

	s.mu.Lock()
	if s.knownGen == nil {
		s.knownGen = map[string]int{}
		s.knownLastSeq = map[string]int{}
		s.knownTrimmed = map[string]int{}
		s.knownCreatedAt = map[string]time.Time{}
	}
	s.knownGen[id] = generation
	s.knownLastSeq[id] = lastSeq
	s.knownTrimmed[id] = trimmedTurns
	if !createdAt.IsZero() {
		s.knownCreatedAt[id] = createdAt
	}
	s.mu.Unlock()

	return log, LoadReport{
		ID:                 id,
		Path:               s.dbPath(),
		Generation:         generation,
		Events:             len(events),
		Turns:              turns,
		TrimmedTurns:       trimmedTurns,
		Oversize:           oversizeInt != 0,
		CreatedAt:          createdAt,
		UpdatedAt:          updatedAt,
		IgnoredCompactions: ignored,
	}, nil
}

type preparedEventRow struct {
	ev         Event
	atStr      string
	encodedLen int
	checksum   string
}

// Save incrementally writes new events from log as this session's next
// generation inside a single BEGIN IMMEDIATE SQLite transaction.
func (s *Store) Save(id string, log *Log) (SaveReport, error) {
	if !validID(id) {
		return SaveReport{}, fmt.Errorf("session: %q is not a valid session id", id)
	}
	if log == nil {
		return SaveReport{}, errors.New("session: nothing to save")
	}

	unlock := s.lockSession(id)
	defer unlock()

	s.mu.Lock()
	maxBytes := s.maxBytes
	maxSessions := s.maxSessions
	writeStep := s.writeStep
	beforeRead := s.beforeRead
	afterList := s.afterList
	knownGen := s.knownGen[id]
	knownLastSeq := s.knownLastSeq[id]
	knownCreatedAt := s.knownCreatedAt[id]
	s.mu.Unlock()

	at := func(step string) {
		if writeStep != nil {
			writeStep(step)
		}
	}

	incremental := log.isBackedBy(s, id) && knownGen > 0 && knownLastSeq > 0
	sinceSeq := 0
	if incremental {
		sinceSeq = knownLastSeq
	}

	newEvents, totalPersistable, err := log.persistableSince(sinceSeq)
	if err != nil {
		return SaveReport{}, err
	}
	if totalPersistable == 0 {
		return SaveReport{}, errors.New("session: refusing to save a log with no events")
	}

	at("created")

	// Prepare and checksum new rows outside the SQLite write transaction so
	// concurrent saves for distinct sessions overlap their CPU work.
	prepared := make([]preparedEventRow, len(newEvents))
	newBytes := 0
	newTurns := 0
	newMaxSeq := 0
	for i, ev := range newEvents {
		enc, err := json.Marshal(ev)
		if err != nil {
			return SaveReport{}, fmt.Errorf("session: encoding event %d: %w", ev.Seq, err)
		}
		atStr := ev.At.UTC().Format(time.RFC3339Nano)
		prepared[i] = preparedEventRow{
			ev:         ev,
			atStr:      atStr,
			encodedLen: len(enc),
			checksum:   eventRowChecksum(id, ev.Seq, ev.Type, atStr, ev.Turn, ev.Step, ev.Data),
		}
		newBytes += len(enc)
		if ev.Type == TurnStart {
			newTurns++
		}
		if ev.Seq > newMaxSeq {
			newMaxSeq = ev.Seq
		}
	}

	at("written")

	if beforeRead != nil {
		beforeRead()
	}
	if afterList != nil && knownGen == 0 && maxSessions > 0 {
		afterList()
	}

	db, err := s.openDB(true)
	if err != nil {
		return SaveReport{}, err
	}

	ctx := context.Background()
	conn, err := beginImmediate(ctx, db)
	if err != nil {
		if isSQLiteCorrupt(err) {
			return SaveReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return SaveReport{}, fmt.Errorf("session: beginning transaction in %s: %w", s.dbPath(), err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
		_ = conn.Close()
	}()

	var (
		dbGen        int
		dbCreatedStr string
		dbTrimmed    int
		dbLastSeq    int
		dbEventBytes int
		dbEventCount int
		dbTurns      int
	)
	err = conn.QueryRowContext(ctx, `
		SELECT generation, created_at, trimmed_turns, last_seq, event_bytes, event_count, turns
		FROM sessions WHERE id = ?`, id,
	).Scan(&dbGen, &dbCreatedStr, &dbTrimmed, &dbLastSeq, &dbEventBytes, &dbEventCount, &dbTurns)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if isSQLiteCorrupt(err) {
			return SaveReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return SaveReport{}, fmt.Errorf("session: reading session %s: %w", id, err)
	}
	existsInDB := err == nil

	if existsInDB {
		if knownGen == 0 || dbGen != knownGen {
			return SaveReport{}, &ConflictError{
				ID:     id,
				Detail: fmt.Sprintf("generation %d on disk does not match expected generation %d", dbGen, knownGen),
			}
		}
	} else {
		if knownGen > 0 {
			return SaveReport{}, &ConflictError{
				ID:     id,
				Detail: fmt.Sprintf("session was removed or replaced after generation %d", knownGen),
			}
		}
		// Reject overwriting an unimported legacy JSON session that this Store
		// never loaded.
		legGen, legPath, legErr := s.current(id)
		if legErr != nil {
			return SaveReport{}, legErr
		}
		if legGen > 0 {
			return SaveReport{}, &ConflictError{
				ID:     id,
				Detail: fmt.Sprintf("%s already exists and was not loaded by this run", legPath),
			}
		}
	}

	now := time.Now().UTC()
	createdAt := now
	if existsInDB {
		if parsed, err := time.Parse(time.RFC3339Nano, dbCreatedStr); err == nil && !parsed.IsZero() {
			createdAt = parsed
		} else if !knownCreatedAt.IsZero() {
			createdAt = knownCreatedAt
		}
	} else if !knownCreatedAt.IsZero() {
		createdAt = knownCreatedAt
	}
	createdStr := createdAt.UTC().Format(time.RFC3339Nano)
	updatedStr := now.Format(time.RFC3339Nano)
	nextGen := dbGen + 1

	// If saving a non-incremental replacement log onto an existing session ID,
	// clear the prior events before inserting the replacement set.
	if existsInDB && !incremental {
		if _, err := conn.ExecContext(ctx, `DELETE FROM events WHERE session_id = ?`, id); err != nil {
			return SaveReport{}, fmt.Errorf("session: replacing events for %s: %w", id, err)
		}
		dbEventBytes = 0
		dbEventCount = 0
		dbTurns = 0
		dbLastSeq = 0
	}

	// Ensure parent sessions row exists before inserting child events rows
	// (required by FOREIGN KEY (session_id) REFERENCES sessions(id)).
	if !existsInDB {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO sessions (id, generation, created_at, updated_at, turns, trimmed_turns, oversize, last_seq, event_bytes, event_count)
			VALUES (?, ?, ?, ?, 0, 0, 0, 0, 0, 0)`,
			id, nextGen, createdStr, updatedStr,
		); err != nil {
			return SaveReport{}, fmt.Errorf("session: inserting session %s: %w", id, err)
		}
	}

	if len(prepared) > 0 {
		stmt, err := conn.PrepareContext(ctx, `
			INSERT INTO events (session_id, seq, type, at, turn, step, data, encoded_len, checksum)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return SaveReport{}, fmt.Errorf("session: preparing event insert: %w", err)
		}
		defer func() { _ = stmt.Close() }() // after the checked Close below, a second Close is a no-op
		for _, r := range prepared {
			if _, err := stmt.ExecContext(ctx, id, r.ev.Seq, string(r.ev.Type), r.atStr, r.ev.Turn, r.ev.Step, []byte(r.ev.Data), r.encodedLen, r.checksum); err != nil {
				return SaveReport{}, fmt.Errorf("session: inserting event %d: %w", r.ev.Seq, err)
			}
		}
		if err := stmt.Close(); err != nil {
			return SaveReport{}, err
		}
	}

	finalEventBytes := dbEventBytes + newBytes
	finalEventCount := dbEventCount + len(prepared)
	finalTurns := dbTurns + newTurns
	finalLastSeq := max(dbLastSeq, newMaxSeq)
	droppedTurns := 0
	oversize := false
	minKeptSeq := 1
	var pinMap map[int]json.RawMessage

	totalSerialized := arrayLenFromSum(finalEventBytes, finalEventCount)
	if totalSerialized > maxBytes {
		headers, err := loadEventHeadersTx(ctx, conn, id)
		if err != nil {
			return SaveReport{}, err
		}
		from, dropped, over := trimEventHeaders(headers, maxBytes)
		through := headers[len(headers)-1].seq

		var carry Event
		hasCarry := false
		var carryEncodedLen int
		if from > 0 {
			c, ok, err := wireCarryTx(ctx, conn, id, headers[:from], through)
			if err != nil {
				return SaveReport{}, err
			}
			if ok {
				carried, err := json.Marshal(c)
				if err != nil {
					return SaveReport{}, fmt.Errorf("session: encoding event %d: %w", c.Seq, err)
				}
				from, dropped, over = trimEventHeaders(headers, max(maxBytes-len(carried)-1, 0))
				c, ok, err = wireCarryTx(ctx, conn, id, headers[:from], through)
				if err != nil {
					return SaveReport{}, err
				}
				if ok {
					carried, err = json.Marshal(c)
					if err != nil {
						return SaveReport{}, fmt.Errorf("session: encoding event %d: %w", c.Seq, err)
					}
					carry = c
					hasCarry = true
					carryEncodedLen = len(carried)
				}
			}
		}

		droppedTurns = dropped
		oversize = over

		if from > 0 {
			cutoffSeq := headers[from].seq
			if log.isBackedBy(s, id) {
				var err error
				pinMap, err = loadEventDataBeforeTx(ctx, conn, id, cutoffSeq)
				if err != nil {
					return SaveReport{}, err
				}
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM events WHERE session_id = ? AND seq < ?`, id, cutoffSeq); err != nil {
				return SaveReport{}, fmt.Errorf("session: trimming events for %s: %w", id, err)
			}
			if hasCarry {
				atStr := carry.At.UTC().Format(time.RFC3339Nano)
				csum := eventRowChecksum(id, carry.Seq, carry.Type, atStr, carry.Turn, carry.Step, carry.Data)
				if _, err := conn.ExecContext(ctx, `
					INSERT INTO events (session_id, seq, type, at, turn, step, data, encoded_len, checksum)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					id, carry.Seq, string(carry.Type), atStr, carry.Turn, carry.Step, []byte(carry.Data), carryEncodedLen, csum,
				); err != nil {
					return SaveReport{}, fmt.Errorf("session: inserting carried wire frame: %w", err)
				}
			}
			keptHeaders := headers[from:]
			finalEventBytes = 0
			finalEventCount = len(keptHeaders)
			finalTurns = 0
			for _, h := range keptHeaders {
				finalEventBytes += h.encodedLen
				if h.typ == TurnStart {
					finalTurns++
				}
			}
			minKeptSeq = keptHeaders[0].seq
			if hasCarry {
				finalEventBytes += carryEncodedLen
				finalEventCount++
				minKeptSeq = carry.Seq
			}
		} else if len(headers) > 0 {
			minKeptSeq = headers[0].seq
		}
		totalSerialized = arrayLenFromSum(finalEventBytes, finalEventCount)
	}

	// Enforce the shared Load/Save ceiling. Including ~256 bytes for header
	// metadata matches the legacy envelope limit so Save never writes a session
	// Load would refuse.
	const headerOverhead = 256
	if totalSerialized+headerOverhead > maxLoadBytes {
		return SaveReport{}, &TooLargeError{ID: id, Size: totalSerialized + headerOverhead, Limit: maxLoadBytes}
	}

	var cumulative, reported int
	if incremental {
		cumulative = saturatingAdd(dbTrimmed, droppedTurns)
		reported = droppedTurns
	} else {
		droppedBefore := log.droppedBefore()
		cumulative = saturatingAdd(droppedBefore, droppedTurns)
		reported = reportedDrops(existsInDB, cumulative, dbTrimmed, droppedTurns)
	}

	oversizeInt := 0
	if oversize {
		oversizeInt = 1
	}
	if _, err := conn.ExecContext(ctx, `
		UPDATE sessions
		SET generation = ?, updated_at = ?, turns = ?, trimmed_turns = ?, oversize = ?, last_seq = ?, event_bytes = ?, event_count = ?
		WHERE id = ?`,
		nextGen, updatedStr, finalTurns, cumulative, oversizeInt, finalLastSeq, finalEventBytes, finalEventCount, id,
	); err != nil {
		return SaveReport{}, fmt.Errorf("session: updating session %s: %w", id, err)
	}

	// Enforce maxSessions retention atomically inside the same transaction.
	// ON DELETE CASCADE removes child events rows for pruned sessions.
	var prunedIDs []string
	if maxSessions > 0 {
		var err error
		prunedIDs, err = pruneExcessSessionsTx(ctx, conn, id, maxSessions)
		if err != nil {
			return SaveReport{}, err
		}
	}

	at("synced")

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		if isSQLiteCorrupt(err) {
			return SaveReport{}, &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return SaveReport{}, fmt.Errorf("session: committing transaction in %s: %w", s.dbPath(), err)
	}
	committed = true

	at("linked")

	s.mu.Lock()
	if s.knownGen == nil {
		s.knownGen = map[string]int{}
		s.knownLastSeq = map[string]int{}
		s.knownTrimmed = map[string]int{}
		s.knownCreatedAt = map[string]time.Time{}
	}
	for _, prunedID := range prunedIDs {
		delete(s.knownGen, prunedID)
		delete(s.knownLastSeq, prunedID)
		delete(s.knownTrimmed, prunedID)
		delete(s.knownCreatedAt, prunedID)
	}
	s.knownGen[id] = nextGen
	s.knownLastSeq[id] = finalLastSeq
	s.knownTrimmed[id] = cumulative
	s.knownCreatedAt[id] = createdAt
	s.mu.Unlock()

	// Pin trimmed events in memory only after COMMIT succeeds so a failed
	// transaction leaves the resident Log unchanged.
	log.pinFromMap(pinMap)

	// Evict persisted payloads from the in-memory Log so resident memory stays
	// bounded; only evict events that actually remain in SQLite (>= minKeptSeq).
	log.attachAndEvict(s, id, minKeptSeq, finalLastSeq)

	at("published")

	return SaveReport{
		ID:           id,
		Path:         s.dbPath(),
		Generation:   nextGen,
		Events:       finalEventCount,
		TrimmedTurns: reported,
		Oversize:     oversize,
	}, nil
}

func pruneExcessSessionsTx(ctx context.Context, conn *sql.Conn, keepID string, maxSessions int) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `
		DELETE FROM sessions
		WHERE id != ? AND id IN (
			SELECT id FROM sessions ORDER BY updated_at DESC, id ASC LIMIT -1 OFFSET ?
		)
		RETURNING id`, keepID, maxSessions)
	if err != nil {
		return nil, fmt.Errorf("session: pruning old sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var pruned []string
	for rows.Next() {
		var prunedID string
		if err := rows.Scan(&prunedID); err != nil {
			return nil, fmt.Errorf("session: scanning pruned session id: %w", err)
		}
		pruned = append(pruned, prunedID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: iterating pruned sessions: %w", err)
	}
	return pruned, nil
}

func loadEventDataBeforeTx(ctx context.Context, conn *sql.Conn, sessionID string, cutoffSeq int) (map[int]json.RawMessage, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT seq, data FROM events
		WHERE session_id = ? AND seq < ?`, sessionID, cutoffSeq)
	if err != nil {
		return nil, fmt.Errorf("session: pinning trimmed events for %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int]json.RawMessage{}
	for rows.Next() {
		var (
			seq  int
			data []byte
		)
		if err := rows.Scan(&seq, &data); err != nil {
			return nil, fmt.Errorf("session: scanning trimmed event: %w", err)
		}
		if len(data) > 0 {
			out[seq] = append(json.RawMessage(nil), data...)
		} else {
			out[seq] = nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: pinning trimmed events for %s: %w", sessionID, err)
	}
	return out, nil
}

func loadEventHeadersTx(ctx context.Context, conn *sql.Conn, sessionID string) ([]eventHeader, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT seq, type, at, turn, encoded_len
		FROM events WHERE session_id = ? ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("session: loading event headers for %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()

	var headers []eventHeader
	for rows.Next() {
		var (
			seq        int
			typ        string
			atStr      string
			turn       int
			encodedLen int
		)
		if err := rows.Scan(&seq, &typ, &atStr, &turn, &encodedLen); err != nil {
			return nil, fmt.Errorf("session: scanning event header: %w", err)
		}
		at, _ := time.Parse(time.RFC3339Nano, atStr)
		headers = append(headers, eventHeader{
			seq:        seq,
			typ:        Type(typ),
			at:         at,
			turn:       turn,
			encodedLen: encodedLen,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: reading event headers for %s: %w", sessionID, err)
	}
	return headers, nil
}

func wireCarryTx(ctx context.Context, conn *sql.Conn, sessionID string, dropped []eventHeader, through int) (Event, bool, error) {
	if len(dropped) == 0 {
		return Event{}, false, nil
	}
	last := dropped[len(dropped)-1]
	var data []byte
	err := conn.QueryRowContext(ctx, `
		SELECT data FROM events
		WHERE session_id = ? AND seq <= ? AND type = ?
		ORDER BY seq DESC LIMIT 1`,
		sessionID, last.seq, string(WireFrame),
	).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, nil
	}
	if err != nil {
		return Event{}, false, fmt.Errorf("session: querying dropped wire frame: %w", err)
	}
	var frame FrameData
	if err := json.Unmarshal(data, &frame); err != nil {
		return Event{}, false, fmt.Errorf("session: decoding %s: %w", WireFrame, err)
	}
	frame.Why, frame.Added = WhyCarried, nil
	frame.Through = through
	raw, err := json.Marshal(&frame)
	if err != nil {
		return Event{}, false, fmt.Errorf("session: encoding carried %s: %w", WireFrame, err)
	}
	return Event{Seq: last.seq, Type: WireFrame, At: last.at, Turn: last.turn, Data: raw}, true, nil
}

// saturatingAdd adds two nonnegative counts without wrapping into a negative
// number on overflow.
func saturatingAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// reportedDrops is what a save reports as dropped. A negative delta means the
// previous header claimed more turns than the cumulative count holds, so the
// header lied; it only affects what is reported, so it reads as nothing dropped.
func reportedDrops(hadFile bool, cumulative, before, dropped int) int {
	if !hadFile {
		return dropped
	}
	return max(cumulative-before, 0)
}
