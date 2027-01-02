package session

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const sqliteDBName = "sessions.sqlite"

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS sessions (
	id            TEXT PRIMARY KEY,
	generation    INTEGER NOT NULL,
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL,
	turns         INTEGER NOT NULL,
	trimmed_turns INTEGER NOT NULL,
	oversize      INTEGER NOT NULL,
	last_seq      INTEGER NOT NULL,
	event_bytes   INTEGER NOT NULL,
	event_count   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
	session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	seq         INTEGER NOT NULL,
	type        TEXT NOT NULL,
	at          TEXT NOT NULL,
	turn        INTEGER NOT NULL,
	step        INTEGER NOT NULL,
	data        BLOB,
	encoded_len INTEGER NOT NULL,
	checksum    TEXT NOT NULL,
	PRIMARY KEY (session_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_events_session_turn ON events(session_id, turn, seq);
CREATE INDEX IF NOT EXISTS idx_sessions_updated_at ON sessions(updated_at DESC, id ASC);
CREATE TABLE IF NOT EXISTS schedules (
	id          TEXT PRIMARY KEY,
	session_id  TEXT NOT NULL,
	prompt      TEXT NOT NULL,
	run_at      TEXT NOT NULL,
	status      TEXT NOT NULL,
	work_dir    TEXT NOT NULL DEFAULT '',
	permission_mode   TEXT NOT NULL DEFAULT '',
	weakened_settings TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL,
	started_at  TEXT NOT NULL DEFAULT '',
	finished_at TEXT NOT NULL DEFAULT '',
	last_error  TEXT NOT NULL DEFAULT '',
	approval_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_schedules_status_run_at ON schedules(status, run_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_schedules_session_id ON schedules(session_id, created_at DESC, id ASC);
`

func (s *Store) dbPath() string {
	return filepath.Join(s.dir, sqliteDBName)
}

// sqliteDSN builds a SQLite file URI DSN for dbFile with per-connection
// pragmas encoded as _pragma query parameters so every pooled or replacement
// connection inherits busy_timeout=5000, synchronous=FULL, and foreign_keys=ON.
func sqliteDSN(dbFile string) string {
	p := dbFile
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	slash := filepath.ToSlash(p)
	// Windows drive-letter paths (e.g. "C:/...") need a leading slash so the
	// file URI has an empty authority ("file:///C:/...").
	if len(slash) >= 2 && slash[1] == ':' && !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "foreign_keys(ON)")
	u := url.URL{
		Scheme:   "file",
		Path:     slash,
		OmitHost: !strings.HasPrefix(slash, "/"),
		RawQuery: q.Encode(),
	}
	return u.String()
}

// removeDBFiles removes the SQLite database file and its WAL/SHM sidecars.
func removeDBFiles(dbFile string) {
	for _, p := range []string{dbFile, dbFile + "-wal", dbFile + "-shm"} {
		_ = os.Remove(p) // #nosec G703 -- removing newly created database files after failed initialization
	}
}

// checkRegularOrNotExist verifies through an os.OpenRoot on dir that base
// either does not exist or is a regular file (never a symlink or special file).
func checkRegularOrNotExist(dir, base string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("session: refusing %s: it is not a regular file (a symbolic link or special file is not a session)", filepath.Join(dir, base))
	}
	return nil
}

func (s *Store) verifyDBFileSafety() error {
	for _, base := range []string{sqliteDBName, sqliteDBName + "-wal", sqliteDBName + "-shm"} {
		if err := checkRegularOrNotExist(s.dir, base); err != nil {
			return err
		}
	}
	return nil
}

// addScheduleColumns adds the posture columns to a schedules table written
// without them. Its rows get empty values, so they are refused rather than run.
func addScheduleColumns(db *sql.DB) error {
	for _, column := range []string{"permission_mode", "weakened_settings"} {
		var tables, present int
		if err := db.QueryRow(`SELECT
			(SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schedules'),
			(SELECT COUNT(*) FROM pragma_table_info('schedules') WHERE name=?)`, column).Scan(&tables, &present); err != nil {
			return err
		}
		if tables == 0 || present != 0 {
			continue
		}
		if _, err := db.Exec("ALTER TABLE schedules ADD COLUMN " + column + " TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return nil
}

// openDB returns the Store's SQLite database connection configured with WAL,
// synchronous=FULL, foreign_keys=ON, and busy_timeout=5000. When create is
// false and sessions.sqlite does not exist, it returns (nil, nil) without
// creating the directory or database file.
func (s *Store) openDB(create bool) (*sql.DB, error) {
	s.mu.Lock()
	if s.db != nil {
		db := s.db
		s.mu.Unlock()
		return db, nil
	}
	s.mu.Unlock()

	dbFile := s.dbPath()
	if !create {
		if err := s.verifyDBFileSafety(); err != nil {
			return nil, err
		}
		info, err := os.Stat(dbFile) // #nosec G703 -- the store's own database file under the configured session directory, not a caller's path
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, fmt.Errorf("session: stating %s: %w", dbFile, err)
		}
		if info.Size() == 0 {
			return nil, &CorruptError{Path: dbFile, Detail: "the database file is empty"}
		}
	} else {
		if err := os.MkdirAll(s.dir, 0o700); err != nil { // #nosec G703 -- the configured session directory, made private to its owner
			return nil, fmt.Errorf("session: creating %s: %w", s.dir, err)
		}
		if err := s.verifyDBFileSafety(); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db, nil
	}

	existed := true
	if create {
		if _, err := os.Stat(dbFile); err != nil { // #nosec G703 -- the store's own database file under the configured session directory, not a caller's path
			if errors.Is(err, os.ErrNotExist) {
				existed = false
			} else {
				return nil, fmt.Errorf("session: stating %s: %w", dbFile, err)
			}
		}
	}

	db, err := sql.Open("sqlite", sqliteDSN(dbFile))
	if err != nil {
		return nil, fmt.Errorf("session: opening %s: %w", dbFile, err)
	}
	// Single connection per Store prevents intra-process SQLITE_BUSY contention
	// while concurrent sessions still serialize their payloads in parallel
	// outside SQLite. Per-connection PRAGMAs are set via the DSN so replacement
	// connections inherit them automatically.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	fail := func(handle *sql.DB) {
		if handle != nil {
			_ = handle.Close()
		}
		if create && !existed {
			removeDBFiles(dbFile)
		}
	}

	if create {
		if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
			fail(db)
			if isSQLiteCorrupt(err) {
				return nil, &CorruptError{Path: dbFile, Detail: err.Error()}
			}
			return nil, fmt.Errorf("session: configuring %s (PRAGMA journal_mode=WAL): %w", dbFile, err)
		}
		var schemaErr error
		if s.initSchema != nil {
			schemaErr = s.initSchema(db)
		} else {
			_, schemaErr = db.Exec(sqliteSchema)
		}
		if schemaErr != nil {
			fail(db)
			if isSQLiteCorrupt(schemaErr) {
				return nil, &CorruptError{Path: dbFile, Detail: schemaErr.Error()}
			}
			return nil, fmt.Errorf("session: initializing schema in %s: %w", dbFile, schemaErr)
		}
		// The driver creates the database, and SQLite its -wal and -shm, at the
		// umask's 0644. They hold every session's transcript, so they are the
		// owner's alone, including databases an earlier build left at 0644.
		if err := restrictDBFiles(dbFile); err != nil {
			fail(db)
			return nil, err
		}
	} else {
		// Verify the schema exists and is readable without mutating a read-only
		// or corrupted database.
		var name string
		err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='sessions'`).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			_ = db.Close()
			return nil, &CorruptError{Path: dbFile, Detail: "database is missing sessions table"}
		}
		if err != nil {
			_ = db.Close()
			if isSQLiteCorrupt(err) {
				return nil, &CorruptError{Path: dbFile, Detail: err.Error()}
			}
			return nil, fmt.Errorf("session: inspecting %s: %w", dbFile, err)
		}
	}
	if err := addScheduleColumns(db); err != nil {
		fail(db)
		return nil, fmt.Errorf("session: upgrading schedules in %s: %w", dbFile, err)
	}
	s.db = db
	return db, nil
}

// restrictDBFiles sets the database and its WAL and shared-memory files to 0600.
// The latter two exist only while a connection is open, so a missing one is fine.
func restrictDBFiles(dbFile string) error {
	if runtime.GOOS == "windows" {
		// Windows has no owner/group/other bits: os.Chmod only flips the
		// read-only attribute, and it fails with a sharing violation on the
		// -shm file SQLite holds open. The files take the ACL of the session
		// directory, which sits in the user's profile.
		return nil
	}
	for _, p := range []string{dbFile, dbFile + "-wal", dbFile + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- the store's database and its WAL and shm files, derived from dbPath
			return fmt.Errorf("session: restricting %s to its owner: %w", p, err)
		}
	}
	return nil
}

// Close closes the underlying SQLite database handle if open.
func (s *Store) Close() error {
	s.mu.Lock()
	db := s.db
	s.db = nil
	s.mu.Unlock()
	if db == nil {
		return nil
	}
	return db.Close()
}

func isSQLiteCorrupt(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "malformed") ||
		strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "database disk image")
}

// beginImmediate acquires a dedicated connection and starts a BEGIN IMMEDIATE
// transaction. The caller must call commit or rollback (which also closes conn).
func beginImmediate(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// rollback ends conn's open transaction even when ctx is already cancelled. A
// ROLLBACK sent on a cancelled context never runs, and closing conn would then
// return it to the pool with the transaction, and its write lock, still open.
func rollback(ctx context.Context, conn *sql.Conn) {
	_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
}

// eventRowChecksum computes a canonical SHA-256 digest over every column of an
// event row so any in-place tampering of payload or metadata is caught on read.
func eventRowChecksum(sessionID string, seq int, typ Type, at string, turn, step int, data []byte) string {
	h := sha256.New()
	var buf [8]byte
	writeStr := func(v string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(v)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte(v))
	}
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		_, _ = h.Write(buf[:])
	}
	writeStr(sessionID)
	writeInt(seq)
	writeStr(string(typ))
	writeStr(at)
	writeInt(turn)
	writeInt(step)
	binary.LittleEndian.PutUint64(buf[:], uint64(len(data)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write(data)
	var sum [sha256.Size]byte
	return "sha256:" + hex.EncodeToString(h.Sum(sum[:0]))
}

// loadEventsData implements eventPager by loading the requested event payloads
// from SQLite in batched queries and verifying each row's SHA-256 checksum.
func (s *Store) loadEventsData(sessionID string, seqs []int) (map[int]json.RawMessage, error) {
	if len(seqs) == 0 {
		return nil, nil
	}
	db, err := s.openDB(false)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, &CorruptError{Path: s.dbPath(), Detail: "session database disappeared while paging events"}
	}

	out := make(map[int]json.RawMessage, len(seqs))
	const batchSize = 400
	for start := 0; start < len(seqs); start += batchSize {
		end := min(start+batchSize, len(seqs))
		batch := seqs[start:end]

		if err := s.loadEventsBatch(db, sessionID, batch, out); err != nil {
			return nil, err
		}
	}

	for _, seq := range seqs {
		if _, ok := out[seq]; !ok {
			return nil, &CorruptError{
				Path:   s.dbPath(),
				Detail: fmt.Sprintf("event %d missing from SQLite store for session %s", seq, sessionID),
			}
		}
	}
	return out, nil
}

// loadEventsBatch reads one batch of loadEventsData's rows into out. It is its
// own function so the rows are closed by a defer when the batch ends, not when
// every batch has been read.
func (s *Store) loadEventsBatch(db *sql.DB, sessionID string, batch []int, out map[int]json.RawMessage) error {
	var q strings.Builder
	q.WriteString(`SELECT seq, type, at, turn, step, data, checksum FROM events WHERE session_id = ? AND seq IN (`)
	args := make([]any, 0, len(batch)+1)
	args = append(args, sessionID)
	for i, seq := range batch {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteByte('?')
		args = append(args, seq)
	}
	q.WriteByte(')')

	rows, err := db.Query(q.String(), args...)
	if err != nil {
		if isSQLiteCorrupt(err) {
			return &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return fmt.Errorf("session: paging events for %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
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
			return fmt.Errorf("session: scanning paged event: %w", err)
		}
		want := eventRowChecksum(sessionID, seq, Type(typ), atStr, turn, step, data)
		if checksum != want {
			return &CorruptError{
				Path:   s.dbPath(),
				Detail: fmt.Sprintf("event %d checksum mismatch: stored %s, computed %s", seq, checksum, want),
			}
		}
		if len(data) > 0 {
			out[seq] = append(json.RawMessage(nil), data...)
		} else {
			out[seq] = nil
		}
	}
	if err := rows.Err(); err != nil {
		if isSQLiteCorrupt(err) {
			return &CorruptError{Path: s.dbPath(), Detail: err.Error()}
		}
		return fmt.Errorf("session: paging events for %s: %w", sessionID, err)
	}
	return nil
}

type eventHeader struct {
	seq        int
	typ        Type
	at         time.Time
	turn       int
	encodedLen int
}

// arrayLenFromSum returns the exact JSON array byte length for count elements
// whose individual JSON encodings sum to sumBytes.
func arrayLenFromSum(sumBytes, count int) int {
	if count <= 0 {
		return len("[]")
	}
	return len("[]") + sumBytes + (count - 1)
}

// trimEventHeaders mirrors trimEncoded over lightweight SQLite event headers.
func trimEventHeaders(headers []eventHeader, maxBytes int) (from, dropped int, oversize bool) {
	sumBytes := 0
	for _, h := range headers {
		sumBytes += h.encodedLen
	}
	total := arrayLenFromSum(sumBytes, len(headers))
	if total <= maxBytes {
		return 0, 0, false
	}

	var starts []int
	for i, h := range headers {
		if h.typ != TurnStart {
			continue
		}
		start := i
		for start > 0 && headers[start-1].typ == PromptAssembled &&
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

	groups := 0
	for total > maxBytes && groups < len(starts)-1 {
		for i := starts[groups]; i < starts[groups+1]; i++ {
			total -= headers[i].encodedLen + 1
		}
		groups++
		from = starts[groups]
	}
	dropped = groups
	if leading && groups > 0 {
		dropped--
	}
	return from, dropped, total > maxBytes
}
