package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ScheduleStatus represents the lifecycle state of a scheduled session wake-up.
type ScheduleStatus string

const (
	SchedulePending         ScheduleStatus = "pending"
	ScheduleRunning         ScheduleStatus = "running"
	ScheduleApprovalWaiting ScheduleStatus = "approval_waiting"
	ScheduleCompleted       ScheduleStatus = "completed"
	ScheduleFailed          ScheduleStatus = "failed"
	ScheduleCancelled       ScheduleStatus = "cancelled"
)

// DefaultMaxTerminalSchedules bounds how many terminal (completed, failed,
// cancelled) schedule rows are retained in sessions.sqlite. Active rows
// (pending, running, approval_waiting) are never pruned.
const DefaultMaxTerminalSchedules = 200

// ErrScheduleNotFound is returned when a schedule id does not exist in the store.
var ErrScheduleNotFound = errors.New("session: schedule not found")

// Schedule is a durable record in sessions.sqlite requesting that a saved
// session be resumed and driven with Prompt at or after RunAt.
type Schedule struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	Prompt    string         `json:"prompt"`
	RunAt     time.Time      `json:"run_at"`
	Status    ScheduleStatus `json:"status"`
	WorkDir   string         `json:"work_dir,omitempty"`
	// PermissionMode is the permission mode the session had when it was
	// scheduled. A wake-up without a readable one does not run.
	PermissionMode string `json:"permission_mode,omitempty"`
	// WeakenedSettings lists the safety settings that were off their safest
	// value at that time, as key=value.
	WeakenedSettings []string   `json:"weakened_settings,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	ApprovalID       string     `json:"approval_id,omitempty"`
}

// ScheduleFilter narrows ListSchedules results.
type ScheduleFilter struct {
	SessionID string
	Statuses  []ScheduleStatus
}

// NewScheduleID generates a unique durable schedule identifier.
func NewScheduleID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("session: generate schedule id: %w", err)
	}
	return "sched-" + hex.EncodeToString(raw[:]), nil
}

// scheduleRunAtLayout is fixed width so that run_at sorts and compares as a
// string in time order. RFC3339Nano trims trailing zeros, which sorts a whole
// second after the fractions within it.
const scheduleRunAtLayout = "2006-01-02T15:04:05.000000000Z07:00"

// CreateSchedule inserts a new pending schedule into sessions.sqlite inside a
// BEGIN IMMEDIATE transaction so concurrent daemon and TUI writers serialize
// safely under WAL + busy_timeout=5000.
func (s *Store) CreateSchedule(ctx context.Context, sched Schedule) (Schedule, error) {
	if strings.TrimSpace(sched.SessionID) == "" {
		return Schedule{}, errors.New("session: schedule requires a session_id")
	}
	if sched.RunAt.IsZero() {
		return Schedule{}, errors.New("session: schedule requires a non-zero run_at")
	}
	if strings.TrimSpace(sched.ID) == "" {
		id, err := NewScheduleID()
		if err != nil {
			return Schedule{}, err
		}
		sched.ID = id
	}
	now := s.clock().UTC()
	sched.RunAt = sched.RunAt.UTC()
	if sched.Status == "" {
		sched.Status = SchedulePending
	}
	if sched.CreatedAt.IsZero() {
		sched.CreatedAt = now
	} else {
		sched.CreatedAt = sched.CreatedAt.UTC()
	}
	sched.UpdatedAt = now

	weakened := ""
	if len(sched.WeakenedSettings) > 0 {
		encoded, err := json.Marshal(sched.WeakenedSettings)
		if err != nil {
			return Schedule{}, fmt.Errorf("session: encoding schedule posture: %w", err)
		}
		weakened = string(encoded)
	}

	db, err := s.openDB(true)
	if err != nil {
		return Schedule{}, err
	}
	conn, err := beginImmediate(ctx, db)
	if err != nil {
		return Schedule{}, fmt.Errorf("session: begin create schedule: %w", err)
	}
	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(ctx, `
		INSERT INTO schedules (
			id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
			created_at, updated_at, started_at, finished_at, last_error, approval_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sched.ID,
		sched.SessionID,
		sched.Prompt,
		sched.RunAt.Format(scheduleRunAtLayout),
		string(sched.Status),
		sched.WorkDir,
		sched.PermissionMode,
		weakened,
		sched.CreatedAt.Format(time.RFC3339Nano),
		sched.UpdatedAt.Format(time.RFC3339Nano),
		formatOptTime(sched.StartedAt),
		formatOptTime(sched.FinishedAt),
		sched.LastError,
		sched.ApprovalID,
	)
	if err != nil {
		rollback(ctx, conn)
		return Schedule{}, fmt.Errorf("session: insert schedule %s: %w", sched.ID, err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback(ctx, conn)
		return Schedule{}, fmt.Errorf("session: commit schedule %s: %w", sched.ID, err)
	}
	return sched, nil
}

// GetSchedule loads one schedule by exact ID or unique prefix.
func (s *Store) GetSchedule(ctx context.Context, idOrPrefix string) (Schedule, error) {
	ref := strings.TrimSpace(idOrPrefix)
	if ref == "" {
		return Schedule{}, ErrScheduleNotFound
	}
	db, err := s.openDB(false)
	if err != nil {
		return Schedule{}, err
	}
	if db == nil {
		return Schedule{}, ErrScheduleNotFound
	}
	exists, err := schedulesTableExists(ctx, db)
	if err != nil || !exists {
		return Schedule{}, ErrScheduleNotFound
	}
	row := db.QueryRowContext(ctx, `
		SELECT id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
		       created_at, updated_at, started_at, finished_at, last_error, approval_id
		FROM schedules WHERE id = ?`, ref)
	sched, err := scanSchedule(row)
	if err == nil {
		return sched, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Schedule{}, fmt.Errorf("session: get schedule %s: %w", ref, err)
	}
	// Prefix lookup for ergonomic /schedule cancel <prefix>.
	rows, err := db.QueryContext(ctx, `
		SELECT id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
		       created_at, updated_at, started_at, finished_at, last_error, approval_id
		FROM schedules WHERE id LIKE ? ORDER BY id ASC LIMIT 5`, escapeLikePrefix(ref)+"%")
	if err != nil {
		return Schedule{}, fmt.Errorf("session: prefix lookup schedule %s: %w", ref, err)
	}
	defer func() { _ = rows.Close() }()
	var matches []Schedule
	for rows.Next() {
		item, scanErr := scanSchedule(rows)
		if scanErr != nil {
			return Schedule{}, scanErr
		}
		matches = append(matches, item)
	}
	if err := rows.Err(); err != nil {
		return Schedule{}, err
	}
	if len(matches) == 0 {
		return Schedule{}, ErrScheduleNotFound
	}
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for i, m := range matches {
			ids[i] = m.ID
		}
		return Schedule{}, fmt.Errorf("session: schedule prefix %q is ambiguous (%s)", ref, strings.Join(ids, ", "))
	}
	return matches[0], nil
}

// ListSchedules returns stored schedules matching filter, ordered by run_at ascending.
func (s *Store) ListSchedules(ctx context.Context, filter ScheduleFilter) ([]Schedule, error) {
	db, err := s.openDB(false)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, nil
	}
	exists, err := schedulesTableExists(ctx, db)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}

	var q strings.Builder
	q.WriteString(`SELECT id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
		created_at, updated_at, started_at, finished_at, last_error, approval_id
		FROM schedules`)
	var conds []string
	var args []any
	if sid := strings.TrimSpace(filter.SessionID); sid != "" {
		conds = append(conds, "session_id = ?")
		args = append(args, sid)
	}
	if len(filter.Statuses) > 0 {
		placeholders := make([]string, len(filter.Statuses))
		for i, st := range filter.Statuses {
			placeholders[i] = "?"
			args = append(args, string(st))
		}
		conds = append(conds, "status IN ("+strings.Join(placeholders, ",")+")")
	}
	if len(conds) > 0 {
		q.WriteString(" WHERE " + strings.Join(conds, " AND "))
	}
	q.WriteString(" ORDER BY run_at ASC, id ASC")

	rows, err := db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("session: list schedules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Schedule
	for rows.Next() {
		item, scanErr := scanSchedule(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: list schedules rows: %w", err)
	}
	return out, nil
}

// CancelSchedule atomically transitions a pending, running, or approval_waiting
// schedule to cancelled. Already completed/failed/cancelled schedules are
// returned unchanged with cancelled=false semantics via their Status field.
func (s *Store) CancelSchedule(ctx context.Context, idOrPrefix string) (Schedule, bool, error) {
	existing, err := s.GetSchedule(ctx, idOrPrefix)
	if err != nil {
		return Schedule{}, false, err
	}
	db, err := s.openDB(true)
	if err != nil {
		return Schedule{}, false, err
	}
	conn, err := beginImmediate(ctx, db)
	if err != nil {
		return Schedule{}, false, fmt.Errorf("session: begin cancel schedule: %w", err)
	}
	defer func() { _ = conn.Close() }()

	row := conn.QueryRowContext(ctx, `
		SELECT id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
		       created_at, updated_at, started_at, finished_at, last_error, approval_id
		FROM schedules WHERE id = ?`, existing.ID)
	cur, err := scanSchedule(row)
	if err != nil {
		rollback(ctx, conn)
		if errors.Is(err, sql.ErrNoRows) {
			return Schedule{}, false, ErrScheduleNotFound
		}
		return Schedule{}, false, err
	}
	if cur.Status != SchedulePending && cur.Status != ScheduleRunning && cur.Status != ScheduleApprovalWaiting {
		rollback(ctx, conn)
		return cur, false, nil
	}
	now := s.clock().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	_, err = conn.ExecContext(ctx, `
		UPDATE schedules
		SET status = ?, updated_at = ?, finished_at = ?, approval_id = ''
		WHERE id = ?`,
		string(ScheduleCancelled), nowStr, nowStr, cur.ID,
	)
	if err != nil {
		rollback(ctx, conn)
		return Schedule{}, false, fmt.Errorf("session: cancel schedule %s: %w", cur.ID, err)
	}
	if err := pruneTerminalSchedulesTx(ctx, conn, s.maxTerminalSchedulesLimit()); err != nil {
		rollback(ctx, conn)
		return Schedule{}, false, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback(ctx, conn)
		return Schedule{}, false, fmt.Errorf("session: commit cancel schedule %s: %w", cur.ID, err)
	}
	cur.Status = ScheduleCancelled
	cur.UpdatedAt = now
	cur.FinishedAt = &now
	cur.ApprovalID = ""
	return cur, true, nil
}

// ClaimDueSchedules atomically claims up to limit pending schedules whose
// run_at <= now, transitioning them to running inside a BEGIN IMMEDIATE
// transaction.
func (s *Store) ClaimDueSchedules(ctx context.Context, now time.Time, limit int) ([]Schedule, error) {
	if limit <= 0 {
		limit = 8
	}
	db, err := s.openDB(false)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, nil
	}
	exists, err := schedulesTableExists(ctx, db)
	if err != nil || !exists {
		return nil, err
	}

	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339Nano)

	conn, err := beginImmediate(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("session: begin claim due schedules: %w", err)
	}
	defer func() { _ = conn.Close() }()

	claimed, err := func() ([]Schedule, error) {
		rows, queryErr := conn.QueryContext(ctx, `
			SELECT id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
			       created_at, updated_at, started_at, finished_at, last_error, approval_id
			FROM schedules
			WHERE status = ? AND run_at <= ?
			ORDER BY run_at ASC, id ASC
			LIMIT ?`, string(SchedulePending), nowUTC.Format(scheduleRunAtLayout), limit)
		if queryErr != nil {
			return nil, fmt.Errorf("session: query due schedules: %w", queryErr)
		}
		defer func() { _ = rows.Close() }()
		var out []Schedule
		for rows.Next() {
			item, scanErr := scanSchedule(rows)
			if scanErr != nil {
				return nil, scanErr
			}
			out = append(out, item)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return nil, rowsErr
		}
		return out, nil
	}()
	if err != nil {
		rollback(ctx, conn)
		return nil, err
	}

	for i := range claimed {
		_, err := conn.ExecContext(ctx, `
			UPDATE schedules
			SET status = ?, updated_at = ?, started_at = ?, last_error = '', approval_id = ''
			WHERE id = ? AND status = ?`,
			string(ScheduleRunning), nowStr, nowStr, claimed[i].ID, string(SchedulePending),
		)
		if err != nil {
			rollback(ctx, conn)
			return nil, fmt.Errorf("session: claim schedule %s: %w", claimed[i].ID, err)
		}
		claimed[i].Status = ScheduleRunning
		claimed[i].UpdatedAt = nowUTC
		started := nowUTC
		claimed[i].StartedAt = &started
		claimed[i].LastError = ""
		claimed[i].ApprovalID = ""
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback(ctx, conn)
		return nil, fmt.Errorf("session: commit claim due schedules: %w", err)
	}
	return claimed, nil
}

// UpdateScheduleStatus updates a schedule's status, last_error, and approval_id.
//
// Cancelled is final: a run that was still going when it was cancelled reports
// its own end later, and that must not replace what the operator asked for. The
// stored schedule is returned unchanged then.
func (s *Store) UpdateScheduleStatus(ctx context.Context, id string, status ScheduleStatus, lastErr, approvalID string) (Schedule, error) {
	db, err := s.openDB(true)
	if err != nil {
		return Schedule{}, err
	}
	conn, err := beginImmediate(ctx, db)
	if err != nil {
		return Schedule{}, fmt.Errorf("session: begin update schedule status: %w", err)
	}
	defer func() { _ = conn.Close() }()

	now := s.clock().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	finishedStr := ""
	if status == ScheduleCompleted || status == ScheduleFailed || status == ScheduleCancelled {
		finishedStr = nowStr
	}
	_, err = conn.ExecContext(ctx, `
		UPDATE schedules
		SET status = ?, updated_at = ?,
		    finished_at = CASE WHEN ? != '' THEN ? ELSE finished_at END,
		    last_error = ?, approval_id = ?
		WHERE id = ? AND status != ?`,
		string(status), nowStr, finishedStr, finishedStr, lastErr, approvalID, id, string(ScheduleCancelled),
	)
	if err != nil {
		rollback(ctx, conn)
		return Schedule{}, fmt.Errorf("session: update schedule %s: %w", id, err)
	}
	row := conn.QueryRowContext(ctx, `
		SELECT id, session_id, prompt, run_at, status, work_dir, permission_mode, weakened_settings,
		       created_at, updated_at, started_at, finished_at, last_error, approval_id
		FROM schedules WHERE id = ?`, id)
	updated, err := scanSchedule(row)
	if err != nil {
		rollback(ctx, conn)
		if errors.Is(err, sql.ErrNoRows) {
			return Schedule{}, ErrScheduleNotFound
		}
		return Schedule{}, err
	}
	if isTerminalScheduleStatus(status) {
		if err := pruneTerminalSchedulesTx(ctx, conn, s.maxTerminalSchedulesLimit()); err != nil {
			rollback(ctx, conn)
			return Schedule{}, err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback(ctx, conn)
		return Schedule{}, fmt.Errorf("session: commit schedule %s: %w", id, err)
	}
	return updated, nil
}

// RecoverInterruptedSchedules marks any schedules left in running or
// approval_waiting state from a previous crashed daemon as failed so they do
// not appear stuck forever after a restart. Pending schedules remain intact.
func (s *Store) RecoverInterruptedSchedules(ctx context.Context) (int, error) {
	db, err := s.openDB(false)
	if err != nil {
		return 0, err
	}
	if db == nil {
		return 0, nil
	}
	exists, err := schedulesTableExists(ctx, db)
	if err != nil || !exists {
		return 0, err
	}
	conn, err := beginImmediate(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("session: begin recover schedules: %w", err)
	}
	defer func() { _ = conn.Close() }()

	nowStr := s.clock().UTC().Format(time.RFC3339Nano)
	res, err := conn.ExecContext(ctx, `
		UPDATE schedules
		SET status = ?, updated_at = ?, finished_at = ?, approval_id = '',
		    last_error = 'daemon restarted before scheduled turn completed'
		WHERE status IN (?, ?)`,
		string(ScheduleFailed), nowStr, nowStr,
		string(ScheduleRunning), string(ScheduleApprovalWaiting),
	)
	if err != nil {
		rollback(ctx, conn)
		return 0, fmt.Errorf("session: recover interrupted schedules: %w", err)
	}
	n, _ := res.RowsAffected()
	if err := pruneTerminalSchedulesTx(ctx, conn, s.maxTerminalSchedulesLimit()); err != nil {
		rollback(ctx, conn)
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback(ctx, conn)
		return 0, fmt.Errorf("session: commit recover schedules: %w", err)
	}
	return int(n), nil
}

func isTerminalScheduleStatus(status ScheduleStatus) bool {
	return status == ScheduleCompleted || status == ScheduleFailed || status == ScheduleCancelled
}

func (s *Store) maxTerminalSchedulesLimit() int {
	s.mu.Lock()
	limit := s.maxTerminalSchedules
	s.mu.Unlock()
	if limit <= 0 {
		return DefaultMaxTerminalSchedules
	}
	return limit
}

func pruneTerminalSchedulesTx(ctx context.Context, conn *sql.Conn, maxTerminal int) error {
	if maxTerminal <= 0 {
		return nil
	}
	_, err := conn.ExecContext(ctx, `
		DELETE FROM schedules
		WHERE status IN (?, ?, ?) AND id IN (
			SELECT id FROM schedules
			WHERE status IN (?, ?, ?)
			ORDER BY finished_at DESC, updated_at DESC, id DESC
			LIMIT -1 OFFSET ?
		)`,
		string(ScheduleCompleted), string(ScheduleFailed), string(ScheduleCancelled),
		string(ScheduleCompleted), string(ScheduleFailed), string(ScheduleCancelled),
		maxTerminal,
	)
	if err != nil {
		return fmt.Errorf("session: pruning terminal schedules: %w", err)
	}
	return nil
}

func schedulesTableExists(ctx context.Context, db *sql.DB) (bool, error) {
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='schedules'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return name == "schedules", nil
}

type scheduleScanner interface {
	Scan(dest ...any) error
}

func scanSchedule(row scheduleScanner) (Schedule, error) {
	var (
		sched       Schedule
		runAtStr    string
		statusStr   string
		createdStr  string
		updatedStr  string
		startedStr  string
		finishedStr string
		weakenedStr string
	)
	if err := row.Scan(
		&sched.ID,
		&sched.SessionID,
		&sched.Prompt,
		&runAtStr,
		&statusStr,
		&sched.WorkDir,
		&sched.PermissionMode,
		&weakenedStr,
		&createdStr,
		&updatedStr,
		&startedStr,
		&finishedStr,
		&sched.LastError,
		&sched.ApprovalID,
	); err != nil {
		return Schedule{}, err
	}
	sched.Status = ScheduleStatus(statusStr)
	if weakenedStr != "" && json.Unmarshal([]byte(weakenedStr), &sched.WeakenedSettings) != nil {
		// An unreadable posture is no posture: the executor refuses to run it.
		sched.PermissionMode, sched.WeakenedSettings = "", nil
	}
	if t, err := time.Parse(time.RFC3339Nano, runAtStr); err == nil {
		sched.RunAt = t.UTC()
	}
	if t, err := time.Parse(time.RFC3339Nano, createdStr); err == nil {
		sched.CreatedAt = t.UTC()
	}
	if t, err := time.Parse(time.RFC3339Nano, updatedStr); err == nil {
		sched.UpdatedAt = t.UTC()
	}
	if startedStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, startedStr); err == nil {
			u := t.UTC()
			sched.StartedAt = &u
		}
	}
	if finishedStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, finishedStr); err == nil {
			u := t.UTC()
			sched.FinishedAt = &u
		}
	}
	return sched, nil
}

func formatOptTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func escapeLikePrefix(s string) string {
	s = strings.ReplaceAll(s, "%", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}
