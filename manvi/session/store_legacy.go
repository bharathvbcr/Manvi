package session

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
)

// Legacy FormatVersion = 1 JSON session file support (read-only discovery and
// checksum-verified import into SQLite).

type headerMeta struct {
	CreatedAt    time.Time `json:"created_at"`
	TrimmedTurns int       `json:"trimmed_turns,omitempty"`
}

type header struct {
	Version      int             `json:"manvi_session"`
	ID           string          `json:"id"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	Turns        int             `json:"turns"`
	TrimmedTurns int             `json:"trimmed_turns,omitempty"`
	Oversize     bool            `json:"oversize,omitempty"`
	Checksum     string          `json:"checksum"`
	Events       json.RawMessage `json:"events"`
}

type legacyFileInfo struct {
	id         string
	generation int
	path       string
	entry      os.DirEntry
}

// scanLegacyJSONFiles lists the newest legacy <id>.<gen>.json file per session
// ID in s.dir without modifying any files on disk.
func (s *Store) scanLegacyJSONFiles() (map[string]legacyFileInfo, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("session: reading %s: %w", s.dir, err)
	}
	newest := map[string]legacyFileInfo{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		id, generation, ok := parseName(entry.Name())
		if !ok {
			continue
		}
		if cur, exists := newest[id]; exists && cur.generation >= generation {
			continue
		}
		newest[id] = legacyFileInfo{
			id:         id,
			generation: generation,
			path:       filepath.Join(s.dir, entry.Name()),
			entry:      entry,
		}
	}
	return newest, nil
}

// readAndValidateLegacyJSON reads a legacy FormatVersion = 1 JSON file with
// symlink and size-bound checks, verifies its SHA-256 checksum and event stream,
// and returns the parsed header and events.
func readAndValidateLegacyJSON(id, path string) (header, []Event, error) {
	raw, _, err := readBoundedInfo(path)
	if err != nil {
		return header{}, nil, fmt.Errorf("session: reading %s: %w", path, err)
	}
	if len(raw) == 0 {
		return header{}, nil, &CorruptError{Path: path, Detail: "the file is empty"}
	}
	var doc header
	if err := json.Unmarshal(raw, &doc); err != nil {
		return header{}, nil, &CorruptError{Path: path, Detail: err.Error()}
	}
	if doc.Version != FormatVersion {
		return header{}, nil, &CorruptError{
			Path: path,
			Detail: fmt.Sprintf("it is format version %d and this build writes version %d",
				doc.Version, FormatVersion),
		}
	}
	if doc.ID != id {
		return header{}, nil, &CorruptError{
			Path:   path,
			Detail: fmt.Sprintf("it names session %q but is filed under %q", doc.ID, id),
		}
	}
	if len(doc.Events) == 0 {
		return header{}, nil, &CorruptError{Path: path, Detail: "it carries no events"}
	}
	if got := digest(doc.Events); got != doc.Checksum {
		return header{}, nil, &CorruptError{
			Path:   path,
			Detail: fmt.Sprintf("its checksum is %s but its events hash to %s", doc.Checksum, got),
		}
	}
	var events []Event
	if err := json.Unmarshal(doc.Events, &events); err != nil {
		return header{}, nil, &CorruptError{Path: path, Detail: err.Error()}
	}
	if _, err := RestoreLog(events); err != nil {
		return header{}, nil, &CorruptError{Path: path, Detail: err.Error()}
	}
	return doc, events, nil
}

// importLegacyIntoSQLite imports a validated legacy JSON session into SQLite
// inside a BEGIN IMMEDIATE transaction. The legacy JSON file is left untouched
// (read-only import).
func (s *Store) importLegacyIntoSQLite(id string, generation int, doc header, events []Event) error {
	db, err := s.openDB(true)
	if err != nil {
		return err
	}

	type prepared struct {
		ev         Event
		atStr      string
		encodedLen int
		checksum   string
	}
	rows := make([]prepared, 0, len(events))
	sumBytes := 0
	lastSeq := 0
	for _, ev := range events {
		if ev.Type == AssistantChunk {
			continue
		}
		enc, err := json.Marshal(ev)
		if err != nil {
			return fmt.Errorf("session: encoding legacy event %d: %w", ev.Seq, err)
		}
		atStr := ev.At.UTC().Format(time.RFC3339Nano)
		rows = append(rows, prepared{
			ev:         ev,
			atStr:      atStr,
			encodedLen: len(enc),
			checksum:   eventRowChecksum(id, ev.Seq, ev.Type, atStr, ev.Turn, ev.Step, ev.Data),
		})
		sumBytes += len(enc)
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
	}

	ctx := context.Background()
	conn, err := beginImmediate(ctx, db)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
		_ = conn.Close()
	}()

	var existingGen int
	err = conn.QueryRowContext(ctx, `SELECT generation FROM sessions WHERE id = ?`, id).Scan(&existingGen)
	if err == nil {
		// Another caller already imported this session.
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return err
		}
		committed = true
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	oversizeInt := 0
	if doc.Oversize {
		oversizeInt = 1
	}
	createdStr := doc.CreatedAt.UTC().Format(time.RFC3339Nano)
	updatedStr := doc.UpdatedAt.UTC().Format(time.RFC3339Nano)
	turns := doc.Turns
	if turns == 0 {
		turns = countTurns(events)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO sessions (id, generation, created_at, updated_at, turns, trimmed_turns, oversize, last_seq, event_bytes, event_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, generation, createdStr, updatedStr, turns, doc.TrimmedTurns, oversizeInt, lastSeq, sumBytes, len(rows),
	); err != nil {
		return fmt.Errorf("session: importing legacy session %s header: %w", id, err)
	}

	stmt, err := conn.PrepareContext(ctx, `
		INSERT INTO events (session_id, seq, type, at, turn, step, data, encoded_len, checksum)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }() // after the checked Close below, a second Close is a no-op
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, id, r.ev.Seq, string(r.ev.Type), r.atStr, r.ev.Turn, r.ev.Step, []byte(r.ev.Data), r.encodedLen, r.checksum); err != nil {
			return fmt.Errorf("session: importing legacy event %d: %w", r.ev.Seq, err)
		}
	}
	if err := stmt.Close(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// importLegacyByID discovers, validates, and imports legacy JSON session id
// into SQLite on first Load. Returns *NotFoundError if no legacy file exists.
func (s *Store) importLegacyByID(id string) error {
	generation, path, err := s.current(id)
	if err != nil {
		return err
	}
	if generation == 0 {
		return &NotFoundError{Ref: id}
	}
	if s.beforeRead != nil {
		s.beforeRead()
	}
	doc, events, err := readAndValidateLegacyJSON(id, path)
	if err != nil {
		return err
	}
	return s.importLegacyIntoSQLite(id, generation, doc, events)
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

// writeNew materialises body at target, which must not already exist. Retained
// for legacy format helpers and tests.
func writeNew(dir, target string, body []byte, step func(string)) error {
	id, _, _ := parseName(filepath.Base(target))
	_, _, err := writeNewStream(dir, target, id, step, func(w io.Writer) error {
		_, err := w.Write(body)
		return err
	})
	return err
}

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
	if err := syncdir.Dir(dir); err != nil {
		return "", nil, fmt.Errorf("session: syncing %s after publishing %s: %w", dir, target, err)
	}
	at("published")
	var sum [sha256.Size]byte
	return "sha256:" + hex.EncodeToString(fileHash.Sum(sum[:0])), info, nil
}

// maxLoadBytes bounds what a load will read.
const maxLoadBytes = 8 * DefaultMaxBytes

// readBounded reads a legacy session file, refusing a symbolic link or any file
// that is not a regular one, and refusing one over maxLoadBytes.
func readBounded(path string) ([]byte, error) {
	raw, _, err := readBoundedInfo(path)
	return raw, err
}

func readBoundedInfo(path string) ([]byte, os.FileInfo, error) {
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

// current reports the newest legacy JSON generation stored for a session, or zero.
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

func trimToBudget(events []Event, maxBytes int) (int, int, bool, []json.RawMessage, error) {
	perEvent, err := encodeEvents(events)
	if err != nil {
		return 0, 0, false, nil, err
	}
	from, dropped, oversize := trimEncoded(events, perEvent, maxBytes)
	return from, dropped, oversize, perEvent, nil
}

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

func trimEncoded(events []Event, perEvent []json.RawMessage, maxBytes int) (int, int, bool) {
	total := arrayLen(perEvent)
	if total <= maxBytes {
		return 0, 0, false
	}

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
