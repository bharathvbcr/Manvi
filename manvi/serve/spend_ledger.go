package serve

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	// SpendLedgerFile is the shared WAL-mode SQLite spend ledger filename
	// inside the Waylode config directory, shared between Manvi (Go) and
	// GitPulse-labs (Rust).
	SpendLedgerFile = "spend-ledger.sqlite"
	// SpendLedgerPathEnv overrides the path to the shared SQLite spend ledger.
	SpendLedgerPathEnv = "WAYLODE_SPEND_LEDGER_PATH"
	// SpendLedgerSQLiteBinEnv overrides the sqlite3 executable used by Manvi.
	SpendLedgerSQLiteBinEnv = "MANVI_SQLITE_BINARY"

	// SpendLedgerSchemaVersion must match GitPulse-labs's SPEND_LEDGER_SCHEMA_VERSION.
	SpendLedgerSchemaVersion = 1
	// SpendLedgerBusyTimeoutMs must match GitPulse-labs's SPEND_LEDGER_BUSY_TIMEOUT_MS.
	SpendLedgerBusyTimeoutMs = 5000
	// DefaultLabsGrantNanoUSD is the $20.00 default Waylode Labs grant ceiling.
	DefaultLabsGrantNanoUSD = 20_000_000_000

	spendLedgerExecTimeout = 10 * time.Second
)

// SpendLedger provides cross-process atomic SQLite persistence for envelope
// consumption, budget pools, host budget totals/reservations, and Labs grant
// state. Schema version and busy timeout match GitPulse-labs's Rust ledger.
type SpendLedger struct {
	path      string
	sqliteBin string
	initMu    sync.Mutex
	inited    bool
}

// EnvelopeReservationResult summarizes the outcome of an atomic
// ReserveEnvelopeConsumption transaction.
type EnvelopeReservationResult struct {
	Already           bool
	ConsumedCount     uint32
	ConsumedSpendNano uint64
}

// PersistedBudgetPool mirrors a row in the shared `budget_pools` table.
type PersistedBudgetPool struct {
	GroupID      string
	MaxBudgetUSD float64
	SpentUSD     float64
	Exhausted    bool
}

// DefaultSpendLedgerPath returns the default Waylode config directory path for
// the shared spend ledger, or WAYLODE_SPEND_LEDGER_PATH when explicitly set.
func DefaultSpendLedgerPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv(SpendLedgerPathEnv)); explicit != "" {
		return explicit, nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		return "", errors.New("unable to resolve Waylode config directory for spend ledger")
	}
	return filepath.Join(cfgDir, "waylode", SpendLedgerFile), nil
}

// OpenSpendLedger opens and validates the shared WAL-mode SQLite spend ledger
// at path, initializing schema v1 if the database is brand new and failing
// closed on schema version mismatch.
func OpenSpendLedger(path string) (*SpendLedger, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("spend ledger path is empty")
	}
	bin := strings.TrimSpace(os.Getenv(SpendLedgerSQLiteBinEnv))
	if bin == "" {
		bin = "sqlite3"
	}
	ledger := &SpendLedger{
		path:      trimmed,
		sqliteBin: bin,
	}
	if err := ledger.ensureSchema(context.Background()); err != nil {
		return nil, err
	}
	return ledger, nil
}

// Path returns the filesystem path of the SQLite spend ledger.
func (l *SpendLedger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// sqlTextLiteral encodes s as a SQLite hex blob cast to TEXT, eliminating any
// possibility of SQL injection regardless of characters in s.
func sqlTextLiteral(s string) string {
	if s == "" {
		return "''"
	}
	return "CAST(X'" + hex.EncodeToString([]byte(s)) + "' AS TEXT)"
}

func sqlFloatLiteral(v float64) (string, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "", errors.New("non-finite float in spend ledger")
	}
	return strconv.FormatFloat(v, 'g', 17, 64), nil
}

func (l *SpendLedger) execSQL(ctx context.Context, script string) (string, error) {
	if l == nil {
		return "", errors.New("spend ledger is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, spendLedgerExecTimeout)
	defer cancel()

	// #nosec G204 -- sqliteBin is either operator-configured MANVI_SQLITE_BINARY or fixed "sqlite3".
	cmd := exec.CommandContext(runCtx, l.sqliteBin, "-bail", "-batch", "-noheader", "-separator", "|", l.path)
	cmd.Env = childenv.Inherit()
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("spend ledger sqlite error: %s", msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (l *SpendLedger) ensureSchema(ctx context.Context) error {
	l.initMu.Lock()
	defer l.initMu.Unlock()
	if l.inited {
		return nil
	}
	dir := filepath.Dir(l.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create spend ledger directory: %w", err)
	}

	// Read current user_version first and fail closed on unknown schema versions.
	verOut, err := l.execSQL(ctx, fmt.Sprintf(".timeout %d\nPRAGMA user_version;\n", SpendLedgerBusyTimeoutMs))
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(verOut), "\n")
	rawVer := strings.TrimSpace(lines[len(lines)-1])
	version, err := strconv.Atoi(rawVer)
	if err != nil {
		return fmt.Errorf("spend ledger invalid user_version %q: %w", rawVer, err)
	}
	if version != 0 && version != SpendLedgerSchemaVersion {
		return fmt.Errorf("spend ledger schema version mismatch: found %d, expected %d", version, SpendLedgerSchemaVersion)
	}

	nowMs := max(0, time.Now().UnixMilli())
	initSQL := fmt.Sprintf(`.timeout %d
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
BEGIN IMMEDIATE;
CREATE TABLE IF NOT EXISTS host_budget_totals (
	scope_kind TEXT NOT NULL,
	scope_key TEXT NOT NULL,
	committed_nano INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (scope_kind, scope_key)
);
CREATE TABLE IF NOT EXISTS host_reservations (
	attempt_id INTEGER PRIMARY KEY AUTOINCREMENT,
	reserved_nano_usd INTEGER NOT NULL,
	session_id TEXT NOT NULL,
	day_utc TEXT NOT NULL,
	created_at_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS budget_pools (
	group_id TEXT PRIMARY KEY,
	max_budget_usd REAL NOT NULL,
	spent_usd REAL NOT NULL DEFAULT 0.0,
	exhausted INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS labs_grant_state (
	grant_id TEXT PRIMARY KEY,
	grant_ceiling_nano INTEGER NOT NULL,
	spent_nano INTEGER NOT NULL DEFAULT 0,
	remaining_nano INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS envelope_consumptions (
	root_task_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	request_id TEXT NOT NULL,
	delta INTEGER NOT NULL DEFAULT 1,
	spend_nano INTEGER NOT NULL DEFAULT 0,
	recorded_at_ms INTEGER NOT NULL,
	PRIMARY KEY (root_task_id, kind, request_id)
);
INSERT OR IGNORE INTO labs_grant_state (grant_id, grant_ceiling_nano, spent_nano, remaining_nano, updated_at_ms)
VALUES ('default', %d, 0, %d, %d);
PRAGMA user_version = %d;
COMMIT;
`, SpendLedgerBusyTimeoutMs, DefaultLabsGrantNanoUSD, DefaultLabsGrantNanoUSD, nowMs, SpendLedgerSchemaVersion)

	if _, err := l.execSQL(ctx, initSQL); err != nil {
		return err
	}
	// Best-effort tighten permissions to 0600 on Unix.
	_ = os.Chmod(l.path, 0o600)
	l.inited = true
	return nil
}

// ReserveEnvelopeConsumption atomically checks and records envelope consumption
// inside a SQLite BEGIN IMMEDIATE transaction keyed by (root_task_id, kind, request_id).
// If the request was already recorded, it returns Already=true with existing totals.
// If the count ceiling or USD ceiling would be exceeded, it rolls back and returns an error.
func (l *SpendLedger) ReserveEnvelopeConsumption(
	ctx context.Context,
	rootTaskID, kind, requestID string,
	maxCount uint32,
	estimatedNano, ceilingNano uint64,
	nowMs uint64,
) (EnvelopeReservationResult, error) {
	if err := l.ensureSchema(ctx); err != nil {
		return EnvelopeReservationResult{}, err
	}
	if strings.TrimSpace(rootTaskID) == "" || strings.TrimSpace(kind) == "" || strings.TrimSpace(requestID) == "" {
		return EnvelopeReservationResult{}, errors.New("envelope reservation requires root_task_id, kind, and request_id")
	}

	rtLit := sqlTextLiteral(rootTaskID)
	kindLit := sqlTextLiteral(kind)
	reqLit := sqlTextLiteral(requestID)

	// Clamp uint64 values to int64 max for SQLite INTEGER columns.
	estInt := clampUint64ToInt64(estimatedNano)
	ceilInt := clampUint64ToInt64(ceilingNano)
	nowInt := clampUint64ToInt64(nowMs)

	// Single atomic BEGIN IMMEDIATE transaction:
	// 1. Check if (root_task_id, kind, request_id) already exists.
	// 2. Compute current count for (root_task_id, kind) and total spend_nano for root_task_id.
	// 3. Insert only when NOT already present AND count < maxCount AND (ceiling == 0 OR spend + estimated <= ceiling).
	// 4. Report status ('already' | 'reserved' | 'count_exceeded' | 'usd_exceeded') plus totals before/after.
	script := fmt.Sprintf(`.timeout %d
BEGIN IMMEDIATE;
CREATE TEMP TABLE _env_ctx AS
SELECT
	EXISTS(
		SELECT 1 FROM envelope_consumptions
		WHERE root_task_id = %s AND kind = %s AND request_id = %s
	) AS already,
	COALESCE((
		SELECT SUM(delta) FROM envelope_consumptions
		WHERE root_task_id = %s AND kind = %s
	), 0) AS kind_count,
	COALESCE((
		SELECT SUM(spend_nano) FROM envelope_consumptions
		WHERE root_task_id = %s
	), 0) AS total_spend;
INSERT INTO envelope_consumptions (root_task_id, kind, request_id, delta, spend_nano, recorded_at_ms)
SELECT %s, %s, %s, 1, %d, %d
FROM _env_ctx
WHERE already = 0
  AND kind_count < %d
  AND (%d = 0 OR (total_spend < %d AND total_spend + %d <= %d));
SELECT
	CASE
		WHEN already = 1 THEN 'already'
		WHEN changes() > 0 THEN 'reserved'
		WHEN kind_count >= %d THEN 'count_exceeded'
		ELSE 'usd_exceeded'
	END || '|' || kind_count || '|' || total_spend
FROM _env_ctx;
DROP TABLE _env_ctx;
COMMIT;
`,
		SpendLedgerBusyTimeoutMs,
		rtLit, kindLit, reqLit,
		rtLit, kindLit,
		rtLit,
		rtLit, kindLit, reqLit, estInt, nowInt,
		uint64(maxCount),
		ceilInt, ceilInt, estInt, ceilInt,
		uint64(maxCount),
	)

	out, err := l.execSQL(ctx, script)
	if err != nil {
		return EnvelopeReservationResult{}, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	parts := strings.Split(last, "|")
	if len(parts) != 3 {
		return EnvelopeReservationResult{}, fmt.Errorf("unexpected spend ledger reservation output: %q", last)
	}
	status := parts[0]
	kindCount, err1 := strconv.ParseUint(parts[1], 10, 32)
	totalSpend, err2 := strconv.ParseUint(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return EnvelopeReservationResult{}, fmt.Errorf("malformed spend ledger reservation counts: %q", last)
	}

	switch status {
	case "already":
		if uint32(kindCount) > maxCount {
			return EnvelopeReservationResult{}, fmt.Errorf("budget envelope %s ceiling reached for task %q (%d of %d consumed)", kind, rootTaskID, kindCount, maxCount)
		}
		if ceilingNano > 0 && totalSpend > ceilingNano {
			return EnvelopeReservationResult{}, fmt.Errorf("budget envelope USD ceiling exceeded for task %q (consumed=%d, estimated=0, ceiling=%d nano)", rootTaskID, totalSpend, ceilingNano)
		}
		return EnvelopeReservationResult{
			Already:           true,
			ConsumedCount:     uint32(kindCount),
			ConsumedSpendNano: totalSpend,
		}, nil
	case "reserved":
		return EnvelopeReservationResult{
			Already:           false,
			ConsumedCount:     uint32(kindCount),
			ConsumedSpendNano: totalSpend,
		}, nil
	case "count_exceeded":
		return EnvelopeReservationResult{}, fmt.Errorf("budget envelope %s ceiling reached for task %q (%d of %d consumed)", kind, rootTaskID, kindCount, maxCount)
	case "usd_exceeded":
		return EnvelopeReservationResult{}, fmt.Errorf("budget envelope USD ceiling exceeded for task %q (consumed=%d, estimated=%d, ceiling=%d nano)", rootTaskID, totalSpend, estimatedNano, ceilingNano)
	default:
		return EnvelopeReservationResult{}, fmt.Errorf("unknown spend ledger reservation status: %q", status)
	}
}

// RollbackEnvelopeConsumption removes a previously reserved (root_task_id, kind, request_id)
// row when downstream authorization (such as gitpulse-relay or attenuation) fails.
func (l *SpendLedger) RollbackEnvelopeConsumption(ctx context.Context, rootTaskID, kind, requestID string) error {
	if l == nil {
		return nil
	}
	if err := l.ensureSchema(ctx); err != nil {
		return err
	}
	script := fmt.Sprintf(`.timeout %d
BEGIN IMMEDIATE;
DELETE FROM envelope_consumptions
WHERE root_task_id = %s AND kind = %s AND request_id = %s;
COMMIT;
`, SpendLedgerBusyTimeoutMs, sqlTextLiteral(rootTaskID), sqlTextLiteral(kind), sqlTextLiteral(requestID))
	_, err := l.execSQL(ctx, script)
	return err
}

// PoolRegister atomically creates or updates a row in `budget_pools`.
func (l *SpendLedger) PoolRegister(ctx context.Context, groupID string, maxBudgetUSD float64, nowMs int64) (PersistedBudgetPool, error) {
	if err := l.ensureSchema(ctx); err != nil {
		return PersistedBudgetPool{}, err
	}
	maxLit, err := sqlFloatLiteral(maxBudgetUSD)
	if err != nil {
		return PersistedBudgetPool{}, err
	}
	gidLit := sqlTextLiteral(groupID)
	script := fmt.Sprintf(`.timeout %d
BEGIN IMMEDIATE;
INSERT INTO budget_pools (group_id, max_budget_usd, spent_usd, exhausted, updated_at_ms)
VALUES (%s, %s, 0.0, 0, %d)
ON CONFLICT(group_id) DO UPDATE SET
	max_budget_usd = excluded.max_budget_usd,
	exhausted = CASE WHEN budget_pools.spent_usd >= excluded.max_budget_usd THEN 1 ELSE 0 END,
	updated_at_ms = excluded.updated_at_ms;
SELECT group_id || '|' || printf('%%.17g', max_budget_usd) || '|' || printf('%%.17g', spent_usd) || '|' || exhausted
FROM budget_pools WHERE group_id = %s;
COMMIT;
`, SpendLedgerBusyTimeoutMs, gidLit, maxLit, nowMs, gidLit)

	out, err := l.execSQL(ctx, script)
	if err != nil {
		return PersistedBudgetPool{}, err
	}
	return parsePersistedPoolLine(out)
}

// PoolRecordSpend atomically increments spent_usd and updates exhausted in `budget_pools`.
func (l *SpendLedger) PoolRecordSpend(ctx context.Context, groupID string, deltaUSD float64, nowMs int64) (PersistedBudgetPool, bool, error) {
	if err := l.ensureSchema(ctx); err != nil {
		return PersistedBudgetPool{}, false, err
	}
	deltaLit, err := sqlFloatLiteral(deltaUSD)
	if err != nil {
		return PersistedBudgetPool{}, false, err
	}
	gidLit := sqlTextLiteral(groupID)
	script := fmt.Sprintf(`.timeout %d
BEGIN IMMEDIATE;
UPDATE budget_pools
SET spent_usd = spent_usd + %s,
	exhausted = CASE WHEN (spent_usd + %s) >= max_budget_usd THEN 1 ELSE exhausted END,
	updated_at_ms = %d
WHERE group_id = %s;
SELECT group_id || '|' || printf('%%.17g', max_budget_usd) || '|' || printf('%%.17g', spent_usd) || '|' || exhausted
FROM budget_pools WHERE group_id = %s;
COMMIT;
`, SpendLedgerBusyTimeoutMs, deltaLit, deltaLit, nowMs, gidLit, gidLit)

	out, err := l.execSQL(ctx, script)
	if err != nil {
		return PersistedBudgetPool{}, false, err
	}
	if strings.TrimSpace(out) == "" {
		return PersistedBudgetPool{}, false, nil
	}
	pool, err := parsePersistedPoolLine(out)
	if err != nil {
		return PersistedBudgetPool{}, false, err
	}
	return pool, true, nil
}

// PoolGet reads one row from `budget_pools`. Returns (zero, false, nil) if not found.
func (l *SpendLedger) PoolGet(ctx context.Context, groupID string) (PersistedBudgetPool, bool, error) {
	if err := l.ensureSchema(ctx); err != nil {
		return PersistedBudgetPool{}, false, err
	}
	gidLit := sqlTextLiteral(groupID)
	script := fmt.Sprintf(`.timeout %d
SELECT group_id || '|' || printf('%%.17g', max_budget_usd) || '|' || printf('%%.17g', spent_usd) || '|' || exhausted
FROM budget_pools WHERE group_id = %s;
`, SpendLedgerBusyTimeoutMs, gidLit)

	out, err := l.execSQL(ctx, script)
	if err != nil {
		return PersistedBudgetPool{}, false, err
	}
	if strings.TrimSpace(out) == "" {
		return PersistedBudgetPool{}, false, nil
	}
	pool, err := parsePersistedPoolLine(out)
	if err != nil {
		return PersistedBudgetPool{}, false, err
	}
	return pool, true, nil
}

// PoolRelease deletes a row from `budget_pools`.
func (l *SpendLedger) PoolRelease(ctx context.Context, groupID string) error {
	if err := l.ensureSchema(ctx); err != nil {
		return err
	}
	gidLit := sqlTextLiteral(groupID)
	script := fmt.Sprintf(`.timeout %d
BEGIN IMMEDIATE;
DELETE FROM budget_pools WHERE group_id = %s;
COMMIT;
`, SpendLedgerBusyTimeoutMs, gidLit)
	_, err := l.execSQL(ctx, script)
	return err
}

// PoolLoadAll loads every active budget pool row from SQLite.
func (l *SpendLedger) PoolLoadAll(ctx context.Context) ([]PersistedBudgetPool, error) {
	if err := l.ensureSchema(ctx); err != nil {
		return nil, err
	}
	script := fmt.Sprintf(`.timeout %d
SELECT group_id || '|' || printf('%%.17g', max_budget_usd) || '|' || printf('%%.17g', spent_usd) || '|' || exhausted
FROM budget_pools ORDER BY group_id;
`, SpendLedgerBusyTimeoutMs)

	out, err := l.execSQL(ctx, script)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	pools := make([]PersistedBudgetPool, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		p, err := parsePersistedPoolLine(line)
		if err != nil {
			return nil, err
		}
		pools = append(pools, p)
	}
	return pools, nil
}

func parsePersistedPoolLine(raw string) (PersistedBudgetPool, error) {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	parts := strings.Split(last, "|")
	if len(parts) != 4 {
		return PersistedBudgetPool{}, fmt.Errorf("malformed budget_pools row: %q", last)
	}
	maxUSD, err1 := strconv.ParseFloat(parts[1], 64)
	spentUSD, err2 := strconv.ParseFloat(parts[2], 64)
	exhaustedInt, err3 := strconv.Atoi(parts[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return PersistedBudgetPool{}, fmt.Errorf("malformed budget_pools values: %q", last)
	}
	return PersistedBudgetPool{
		GroupID:      parts[0],
		MaxBudgetUSD: maxUSD,
		SpentUSD:     spentUSD,
		Exhausted:    exhaustedInt != 0,
	}, nil
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
