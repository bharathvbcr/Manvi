// Package budget caps what a provider account can spend, across every model and
// every concurrent session that shares one ledger file.
//
// Every HTTP attempt reserves a conservative bound before it is sent. Only two
// things reduce a reservation: proof that nothing was sent, and authoritative
// usage from the provider. Everything else — a lost stream, a rejected or
// unclassifiable attempt, a crash — keeps it, because the provider may have
// billed it. The ledger therefore over-reports spend rather than under-reports
// it, and it governs its own tally, not the account balance the provider holds:
// spend made outside this ledger is invisible to it.
package budget

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

const (
	schemaVersion = 3
	// SchemaVersion is the current on-disk budget ledger schema version.
	SchemaVersion = schemaVersion
	// maxInFlight bounds concurrent unresolved attempts, which is also the
	// bound on what a crash can leave behind in the file.
	maxInFlight = 256
	// maxLedgerBytes rejects a file no valid ledger could grow to: settled
	// attempts are folded into totals, so size tracks only what is in flight.
	maxLedgerBytes = 1 << 20
	// maxLimitNanoUSD is the upper bound on any single configured cap ($1M).
	maxLimitNanoUSD = 1_000_000_000_000_000
	// resolveTimeout bounds the ledger write that resolves an attempt. Those
	// writes run after the request's own context may be gone, and a reservation
	// must never be refunded merely because a deadline elapsed — a write that
	// times out leaves the reservation in place.
	resolveTimeout = 30 * time.Second
)

// lockWait bounds how long one ledger operation waits for another to release
// the file. A variable so a test can shorten it.
var lockWait = resolveTimeout

const (
	stateReserved = "reserved" // admitted, HTTP outcome not yet classified
	stateAccepted = "accepted" // the server answered; awaiting usage
)

// ErrExhausted reports that an attempt's reservation would exceed the limit.
var ErrExhausted = errors.New("budget exhausted")

// Attempt is one in-flight HTTP attempt holding a reservation.
type Attempt struct {
	ID              uint64 `json:"id"`
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model"`
	State           string `json:"state"`
	ReservedNanoUSD int64  `json:"reserved_nano_usd"`
	PID             int    `json:"pid"`
	StartedUnix     int64  `json:"started_unix"`
	// Owner is a token drawn at random when the owning process started, and
	// OwnerStart that process's own start time. Together they say whose record
	// this is without trusting the pid, which the system hands to a later
	// process once the first is gone. Records written before they existed carry
	// neither, and are judged by pid and StartedUnix alone.
	Owner      string `json:"owner,omitempty"`
	OwnerStart int64  `json:"owner_start,omitempty"`
	// Day is the UTC calendar date ("YYYY-MM-DD") when this attempt was reserved.
	Day string `json:"day,omitempty"`
	// RunID identifies the run/session that owns this attempt.
	RunID string `json:"run_id,omitempty"`
	// Durable marks a long-lived asynchronous reservation (such as an AWS
	// Bedrock Batch job) that intentionally outlives the submitting process and
	// must not be reclaimed by PID-based liveness checks.
	Durable bool `json:"durable,omitempty"`
	// RemoteJobID identifies the remote asynchronous job (for example a Bedrock
	// batch job ARN) bound to this attempt.
	RemoteJobID string `json:"remote_job_id,omitempty"`
	// ServiceTier records the pricing tier for this attempt (e.g. "flex", "batch").
	ServiceTier string `json:"service_tier,omitempty"`
}

// Bucket tracks settled spend and retained reservations for one slice of the
// ledger (a UTC calendar day, a run, or a provider).
type Bucket struct {
	SpentNanoUSD     int64 `json:"spent_nano_usd"`
	RetainedNanoUSD  int64 `json:"retained_nano_usd"`
	Settled          int64 `json:"settled"`
	RetainedAttempts int64 `json:"retained_attempts"`
}

// CommittedNanoUSD is the bucket's settled plus retained spend.
func (b Bucket) CommittedNanoUSD() int64 {
	return b.SpentNanoUSD + b.RetainedNanoUSD
}

// Snapshot is the persisted ledger.
type Snapshot struct {
	SchemaVersion int `json:"schema_version"`
	// SpentNanoUSD is priced from authoritative provider usage.
	SpentNanoUSD int64 `json:"spent_nano_usd"`
	// RetainedNanoUSD is reservations kept because the charge could not be
	// proven either way. It is an upper bound on real spend, not a measurement.
	RetainedNanoUSD  int64 `json:"retained_nano_usd"`
	Settled          int64 `json:"settled"`
	RetainedAttempts int64 `json:"retained_attempts"`
	// RefusedAttempts counts attempts the provider rejected with a status it
	// declares unbilled; their reservations were released.
	RefusedAttempts int64 `json:"refused_attempts,omitempty"`
	// Overruns counts settled attempts whose real charge exceeded their
	// reservation. The charge is recorded in full either way; a non-zero count
	// means the reservation bound was too tight and the limit could have been
	// passed by the difference.
	Overruns  int64             `json:"overruns"`
	NextID    uint64            `json:"next_id"`
	InFlight  []Attempt         `json:"in_flight"`
	Daily     map[string]Bucket `json:"daily,omitempty"`
	Runs      map[string]Bucket `json:"runs,omitempty"`
	Providers map[string]Bucket `json:"providers,omitempty"`
}

// InFlightNanoUSD totals the reservations still awaiting resolution.
func (s Snapshot) InFlightNanoUSD() int64 {
	var total int64
	for _, a := range s.InFlight {
		total += a.ReservedNanoUSD
	}
	return total
}

// CommittedNanoUSD is everything counted against the limit.
func (s Snapshot) CommittedNanoUSD() int64 {
	return s.SpentNanoUSD + s.RetainedNanoUSD + s.InFlightNanoUSD()
}

// DayCommittedNanoUSD returns the spend, retained, and in-flight reservations
// recorded against a UTC calendar date ("YYYY-MM-DD").
func (s Snapshot) DayCommittedNanoUSD(day string) int64 {
	total := s.Daily[day].CommittedNanoUSD()
	for _, a := range s.InFlight {
		if a.Day == day {
			total += a.ReservedNanoUSD
		}
	}
	return total
}

// RunCommittedNanoUSD returns the spend, retained, and in-flight reservations
// recorded against runID.
func (s Snapshot) RunCommittedNanoUSD(runID string) int64 {
	total := s.Runs[runID].CommittedNanoUSD()
	for _, a := range s.InFlight {
		if a.RunID == runID {
			total += a.ReservedNanoUSD
		}
	}
	return total
}

// ProviderCommittedNanoUSD returns the spend, retained, and in-flight
// reservations recorded against provider.
func (s Snapshot) ProviderCommittedNanoUSD(provider string) int64 {
	total := s.Providers[provider].CommittedNanoUSD()
	for _, a := range s.InFlight {
		if a.Provider == provider {
			total += a.ReservedNanoUSD
		}
	}
	return total
}

func cloneBuckets(m map[string]Bucket) map[string]Bucket {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]Bucket, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s Snapshot) clone() Snapshot {
	s.InFlight = append([]Attempt(nil), s.InFlight...)
	s.Daily = cloneBuckets(s.Daily)
	s.Runs = cloneBuckets(s.Runs)
	s.Providers = cloneBuckets(s.Providers)
	return s
}

func recordBucketSpend(m *map[string]Bucket, key string, charge int64) {
	if key == "" {
		return
	}
	if *m == nil {
		*m = map[string]Bucket{}
	}
	b := (*m)[key]
	b.SpentNanoUSD += charge
	b.Settled++
	(*m)[key] = b
}

func recordBucketRetain(m *map[string]Bucket, key string, amount int64) {
	if key == "" {
		return
	}
	if *m == nil {
		*m = map[string]Bucket{}
	}
	b := (*m)[key]
	b.RetainedNanoUSD += amount
	b.RetainedAttempts++
	(*m)[key] = b
}

func (s *Snapshot) recordAttemptSpend(a Attempt, charge int64) {
	recordBucketSpend(&s.Daily, a.Day, charge)
	recordBucketSpend(&s.Runs, a.RunID, charge)
	recordBucketSpend(&s.Providers, a.Provider, charge)
}

func (s *Snapshot) recordAttemptRetain(a Attempt, amount int64) {
	recordBucketRetain(&s.Daily, a.Day, amount)
	recordBucketRetain(&s.Runs, a.RunID, amount)
	recordBucketRetain(&s.Providers, a.Provider, amount)
}

func (s Snapshot) find(id uint64) int {
	for i, a := range s.InFlight {
		if a.ID == id {
			return i
		}
	}
	return -1
}

func (s *Snapshot) remove(i int) Attempt {
	a := s.InFlight[i]
	s.InFlight = append(s.InFlight[:i], s.InFlight[i+1:]...)
	return a
}

func validateBuckets(name string, m map[string]Bucket) error {
	for k, b := range m {
		if k == "" {
			return fmt.Errorf("budget: empty %s bucket key", name)
		}
		if b.SpentNanoUSD < 0 || b.RetainedNanoUSD < 0 || b.Settled < 0 || b.RetainedAttempts < 0 {
			return fmt.Errorf("budget: negative total in %s bucket %q", name, k)
		}
		if b.SpentNanoUSD > math.MaxInt64-b.RetainedNanoUSD {
			return fmt.Errorf("budget: total overflows in %s bucket %q", name, k)
		}
	}
	return nil
}

func validate(s Snapshot) error {
	if s.SchemaVersion != schemaVersion {
		return fmt.Errorf("budget: ledger schema %d, want %d", s.SchemaVersion, schemaVersion)
	}
	if s.SpentNanoUSD < 0 || s.RetainedNanoUSD < 0 || s.Settled < 0 || s.RetainedAttempts < 0 || s.RefusedAttempts < 0 || s.Overruns < 0 {
		return errors.New("budget: negative ledger total")
	}
	if len(s.InFlight) > maxInFlight {
		return fmt.Errorf("budget: %d in-flight attempts exceeds %d", len(s.InFlight), maxInFlight)
	}
	total := s.SpentNanoUSD
	if total > math.MaxInt64-s.RetainedNanoUSD {
		return errors.New("budget: ledger total overflows")
	}
	total += s.RetainedNanoUSD
	seen := map[uint64]bool{}
	for _, a := range s.InFlight {
		if a.ID == 0 || a.ID >= s.NextID || seen[a.ID] {
			return fmt.Errorf("budget: invalid or duplicate attempt id %d", a.ID)
		}
		seen[a.ID] = true
		if a.State != stateReserved && a.State != stateAccepted {
			return fmt.Errorf("budget: attempt %d has invalid state %q", a.ID, a.State)
		}
		if len(a.Owner) > maxOwnerTokenLen {
			return fmt.Errorf("budget: attempt %d has an owner token of %d bytes, over %d", a.ID, len(a.Owner), maxOwnerTokenLen)
		}
		if len(a.RemoteJobID) > 512 {
			return fmt.Errorf("budget: attempt %d has a remote job id of %d bytes, over 512", a.ID, len(a.RemoteJobID))
		}
		if a.ReservedNanoUSD <= 0 || a.Model == "" {
			return fmt.Errorf("budget: attempt %d must name its model and hold a reservation", a.ID)
		}
		if total > math.MaxInt64-a.ReservedNanoUSD {
			return errors.New("budget: ledger total overflows")
		}
		total += a.ReservedNanoUSD
	}
	if err := validateBuckets("daily", s.Daily); err != nil {
		return err
	}
	if err := validateBuckets("runs", s.Runs); err != nil {
		return err
	}
	if err := validateBuckets("providers", s.Providers); err != nil {
		return err
	}
	return nil
}

// Limits configures the spend caps a Ledger enforces atomically on every
// reservation. At least one cap must be positive; zero leaves that axis
// uncapped.
type Limits struct {
	// LifetimeNanoUSD caps cumulative spend across the entire ledger.
	LifetimeNanoUSD int64
	// DailyNanoUSD caps UTC daily spend ("YYYY-MM-DD").
	DailyNanoUSD int64
	// RunNanoUSD caps spend for RunID.
	RunNanoUSD int64
	// RunID identifies this process or session's run bucket. Empty defaults to
	// the current process's run ID so multiple providers in one process share
	// the same per-run budget.
	RunID string
	// Now returns the current time for UTC day bucketing. Nil uses time.Now.
	Now func() time.Time
	// PricePolicy optionally overrides the inner provider's published price
	// table for every budget.Provider metering against this Ledger. When nil,
	// budget.Provider falls back to Inner.PriceOf unchanged.
	PricePolicy PricePolicy
}

// ProcessRunID returns the default per-process run identifier shared across
// providers opened without an explicit RunID.
func ProcessRunID() string {
	return ownerToken
}

func validateLimit(name string, v int64) error {
	if v < 0 || v > maxLimitNanoUSD {
		return fmt.Errorf("budget: %s limit %d nano-USD outside [0, $1M]", name, v)
	}
	return nil
}

// Ledger is a handle on one ledger file. It holds no lock between operations:
// each one locks the file, re-reads it, applies one change and writes it back,
// so any number of processes can share a limit without overspending it.
type Ledger struct {
	// turn serialises this handle's own goroutines ahead of the file lock. A
	// one-slot channel rather than a sync.Mutex because a Mutex cannot be
	// abandoned: a caller whose context ended would otherwise sit in the
	// queue for as long as whoever is ahead of it waits on the file lock.
	turn        chan struct{}
	path        string
	limits      Limits
	runID       string
	now         func() time.Time
	pricePolicy PricePolicy
}

func newLedger(path string, limits Limits) *Ledger {
	runID := limits.RunID
	if runID == "" {
		runID = ProcessRunID()
	}
	nowFn := limits.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Ledger{
		turn:        make(chan struct{}, 1),
		path:        path,
		limits:      limits,
		runID:       runID,
		now:         nowFn,
		pricePolicy: limits.PricePolicy,
	}
}

// takeTurn waits for this handle's other goroutines, no longer than ctx allows.
func (l *Ledger) takeTurn(ctx context.Context) error {
	select {
	case l.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Ledger) releaseTurn() { <-l.turn }

// Open validates the ledger at path, creating its directory if needed. A
// missing file is an empty ledger; a corrupt one is refused rather than reset.
func Open(ctx context.Context, path string, limitNanoUSD int64) (*Ledger, error) {
	if limitNanoUSD <= 0 || limitNanoUSD > maxLimitNanoUSD {
		return nil, fmt.Errorf("budget: limit %d nano-USD outside (0, $1M]", limitNanoUSD)
	}
	return OpenWithLimits(ctx, path, Limits{LifetimeNanoUSD: limitNanoUSD})
}

// OpenWithLimits validates the ledger at path and enforces the configured
// lifetime, UTC daily, and per-run caps atomically under the file lock.
func OpenWithLimits(ctx context.Context, path string, limits Limits) (*Ledger, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("budget: ledger path %q must be absolute", path)
	}
	if err := validateLimit("lifetime", limits.LifetimeNanoUSD); err != nil {
		return nil, err
	}
	if err := validateLimit("daily", limits.DailyNanoUSD); err != nil {
		return nil, err
	}
	if err := validateLimit("per-run", limits.RunNanoUSD); err != nil {
		return nil, err
	}
	if limits.LifetimeNanoUSD == 0 && limits.DailyNanoUSD == 0 && limits.RunNanoUSD == 0 {
		return nil, errors.New("budget: at least one positive limit (lifetime, daily, or per-run) is required")
	}
	// #nosec G703 -- the ledger path is the operator's own, refused above unless absolute.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	l := newLedger(path, limits)
	if _, err := l.Snapshot(ctx); err != nil {
		return nil, err
	}
	return l, nil
}

// Limit is the lifetime cap this handle enforces (or the tightest active cap
// when no lifetime cap is configured).
func (l *Ledger) Limit() int64 {
	if l.limits.LifetimeNanoUSD > 0 {
		return l.limits.LifetimeNanoUSD
	}
	var tightest int64
	for _, v := range []int64{l.limits.DailyNanoUSD, l.limits.RunNanoUSD} {
		if v > 0 && (tightest == 0 || v < tightest) {
			tightest = v
		}
	}
	return tightest
}

// Limits returns the configured lifetime, daily, and per-run caps.
func (l *Ledger) Limits() Limits { return l.limits }

// RunID returns the run bucket identifier this handle records against.
func (l *Ledger) RunID() string { return l.runID }

// Path is the ledger file.
func (l *Ledger) Path() string { return l.path }

// PricePolicy returns the explicit price policy attached to this ledger, if any.
func (l *Ledger) PricePolicy() PricePolicy {
	if l == nil {
		return nil
	}
	return l.pricePolicy
}

// Headroom is what may still be reserved: the tightest remaining allowance
// across all active caps (lifetime, UTC daily, per-run), never below zero.
//
// It reads the file as it stands, so an attempt left in flight by a process
// that has since exited still counts against it. That errs towards refusing a
// little early, which is the direction a cap is allowed to be wrong in.
func (l *Ledger) Headroom(ctx context.Context) (int64, error) {
	s, err := l.Snapshot(ctx)
	if err != nil {
		return 0, err
	}
	day := l.now().UTC().Format("2006-01-02")
	var headroom int64
	have := false
	tighten := func(rem int64) {
		rem = max(rem, 0)
		if !have || rem < headroom {
			headroom = rem
			have = true
		}
	}
	if l.limits.LifetimeNanoUSD > 0 {
		tighten(l.limits.LifetimeNanoUSD - s.CommittedNanoUSD())
	}
	if l.limits.DailyNanoUSD > 0 {
		tighten(l.limits.DailyNanoUSD - s.DayCommittedNanoUSD(day))
	}
	if l.limits.RunNanoUSD > 0 {
		tighten(l.limits.RunNanoUSD - s.RunCommittedNanoUSD(l.runID))
	}
	return headroom, nil
}

// Snapshot reads the current ledger, waiting for the file lock no longer than
// ctx allows or resolveTimeout, whichever ends first.
func (l *Ledger) Snapshot(ctx context.Context) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	var out Snapshot
	err := l.update(ctx, func(s *Snapshot) error { out = s.clone(); return errReadOnly })
	if errors.Is(err, errReadOnly) {
		err = nil
	}
	return out, err
}

// Inspect reads a ledger without enforcing a limit, for reporting.
func Inspect(ctx context.Context, path string) (Snapshot, error) {
	l := newLedger(path, Limits{LifetimeNanoUSD: 1})
	return l.Snapshot(ctx)
}

// ReconcileAt reclaims the dead attempts in the ledger at path without
// enforcing a limit, for an operator command that has none to hand.
func ReconcileAt(ctx context.Context, path string) ([]Attempt, error) {
	l := newLedger(path, Limits{LifetimeNanoUSD: 1})
	return l.Reconcile(ctx)
}

var errReadOnly = errors.New("read only")

func (l *Ledger) update(ctx context.Context, mutate func(*Snapshot) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Every operation holds the lock for one read and one write, so a wait
	// longer than this means a holder is wedged; give up rather than hang a
	// caller whose own context has no deadline. One bound covers the wait for
	// this process's turn and for the file lock behind it, so a queue of
	// callers behind a wedged holder ends together instead of one lockWait each.
	lockCtx, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	if err := l.takeTurn(lockCtx); err != nil {
		return err
	}
	defer l.releaseTurn()
	unlock, err := lockFile(lockCtx, l.path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	// The wait for the lock is where a cancelled caller would otherwise slip
	// through and reserve after it had already given up.
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := load(l.path)
	if err != nil {
		return err
	}
	next := current.clone()
	if err := mutate(&next); err != nil {
		return err
	}
	if err := validate(next); err != nil {
		return err
	}
	return save(l.path, next)
}

func load(path string) (Snapshot, error) {
	// #nosec G304 G703 -- the ledger path Open validated; the operator chose it.
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{SchemaVersion: schemaVersion, NextID: 1, InFlight: []Attempt{}}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	// Read-only: everything this function trusts has been read and checked
	// before the close, so a close error cannot change the answer.
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxLedgerBytes+1))
	if err != nil {
		return Snapshot{}, err
	}
	if len(raw) > maxLedgerBytes {
		return Snapshot{}, fmt.Errorf("budget: ledger %s exceeds %d bytes", path, maxLedgerBytes)
	}
	var s Snapshot
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return Snapshot{}, fmt.Errorf("budget: ledger %s: %w", path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Snapshot{}, fmt.Errorf("budget: ledger %s has trailing data", path)
	}
	upgradedFromV2 := s.SchemaVersion == 2
	if upgradedFromV2 {
		s.SchemaVersion = schemaVersion
	}
	if s.InFlight == nil {
		s.InFlight = []Attempt{}
	}
	if err := validate(s); err != nil {
		return Snapshot{}, fmt.Errorf("budget: ledger %s: %w", path, err)
	}
	if upgradedFromV2 {
		if err := writePreUpgradeBackup(path, raw); err != nil {
			return Snapshot{}, err
		}
	}
	return s, nil
}

// writePreUpgradeBackup writes the raw pre-upgrade ledger bytes to
// <path>.pre-schema-<schemaVersion>.bak if that backup does not already exist.
func writePreUpgradeBackup(path string, raw []byte) error {
	backupPath := fmt.Sprintf("%s.pre-schema-%d.bak", path, schemaVersion)
	// #nosec G304 G703 -- backupPath is derived directly from the validated ledger path.
	f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("budget: create pre-upgrade backup %s: %w", backupPath, err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(backupPath)
		return fmt.Errorf("budget: write pre-upgrade backup %s: %w", backupPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(backupPath)
		return fmt.Errorf("budget: sync pre-upgrade backup %s: %w", backupPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("budget: close pre-upgrade backup %s: %w", backupPath, err)
	}
	if err := syncdir.Dir(filepath.Dir(backupPath)); err != nil {
		return fmt.Errorf("budget: sync dir for pre-upgrade backup %s: %w", backupPath, err)
	}
	return nil
}

// createTemp is os.CreateTemp, replaceable by a test that needs a save to fail
// whoever runs it: a read-only directory does not stop root.
var createTemp = os.CreateTemp

func save(path string, s Snapshot) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := createTemp(filepath.Dir(path), ".budget-*")
	if err != nil {
		return err
	}
	name := f.Name()
	// After a successful rename the temp name is gone and this fails with
	// ENOENT; before one, the failure that got us here is the one returned.
	defer func() { _ = os.Remove(name) }()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close() // the write error is the one to report
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close() // the sync error is the one to report
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// #nosec G703 -- path is the validated ledger path; name is the temp file beside it.
	if err := os.Rename(name, path); err != nil {
		return err
	}
	// The rename is durable only once the directory entry is. Without that a
	// crash can bring back the previous ledger, and with it lose the record of
	// money already spent.
	return syncdir.Dir(filepath.Dir(path))
}

// reclaimDead retains every in-flight attempt whose owning process has exited.
//
// Such an attempt can never be resolved: the only code that would settle or
// release it died with its process. It may have been billed, so it is kept as
// retained spend, never refunded. That leaves the committed total unchanged; what
// it frees is the in-flight slot, which a crashed fan-out would otherwise hold
// until every later reservation failed at maxInFlight.
//
// The current process's own attempts are never touched (see ownerGone), and an
// owner whose liveness cannot be established is treated as alive. Misjudging a live owner as dead costs that
// owner its settlement (the request errors); it never lets spend escape the
// ledger.
func reclaimDead(s *Snapshot, gone func(Attempt) bool) []Attempt {
	var reclaimed []Attempt
	kept := s.InFlight[:0]
	for _, a := range s.InFlight {
		if gone(a) {
			reclaimed = append(reclaimed, a)
			s.RetainedNanoUSD += a.ReservedNanoUSD
			s.RetainedAttempts++
			s.recordAttemptRetain(a, a.ReservedNanoUSD)
			continue
		}
		kept = append(kept, a)
	}
	s.InFlight = kept
	return reclaimed
}

// Reconcile retains the reservations of attempts whose process has exited and
// returns them. Reserve does the same before every admission; this is for an
// operator who wants the ledger's in-flight list to be truthful now.
func (l *Ledger) Reconcile(ctx context.Context) ([]Attempt, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	var reclaimed []Attempt
	err := l.update(ctx, func(s *Snapshot) error {
		reclaimed = reclaimDead(s, ownerGone)
		return nil
	})
	return reclaimed, err
}

func (l *Ledger) reserve(ctx context.Context, model string, amount int64) (uint64, error) {
	return l.reserveFor(ctx, "", model, amount)
}

func (l *Ledger) reserveFor(ctx context.Context, provider, model string, amount int64) (uint64, error) {
	if model == "" || amount <= 0 {
		return 0, errors.New("budget: a reservation needs a model and a positive amount")
	}
	var id uint64
	err := l.update(ctx, func(s *Snapshot) error {
		reclaimDead(s, ownerGone)
		if len(s.InFlight) >= maxInFlight {
			return fmt.Errorf("budget: %d attempts already in flight", maxInFlight)
		}
		now := l.now().UTC()
		day := now.Format("2006-01-02")
		if l.limits.LifetimeNanoUSD > 0 {
			committed := s.CommittedNanoUSD()
			if amount > l.limits.LifetimeNanoUSD-committed {
				return fmt.Errorf("%w: this request may cost up to %s, and %s of the %s limit is already spent or reserved",
					ErrExhausted, USD(amount), USD(committed), USD(l.limits.LifetimeNanoUSD))
			}
		}
		if l.limits.DailyNanoUSD > 0 {
			dayCommitted := s.DayCommittedNanoUSD(day)
			if amount > l.limits.DailyNanoUSD-dayCommitted {
				return fmt.Errorf("%w: this request may cost up to %s, and %s of the %s daily (%s UTC) limit is already spent or reserved",
					ErrExhausted, USD(amount), USD(dayCommitted), USD(l.limits.DailyNanoUSD), day)
			}
		}
		if l.limits.RunNanoUSD > 0 {
			runCommitted := s.RunCommittedNanoUSD(l.runID)
			if amount > l.limits.RunNanoUSD-runCommitted {
				return fmt.Errorf("%w: this request may cost up to %s, and %s of the %s per-run limit is already spent or reserved",
					ErrExhausted, USD(amount), USD(runCommitted), USD(l.limits.RunNanoUSD))
			}
		}
		id = s.NextID
		s.NextID++
		s.InFlight = append(s.InFlight, Attempt{
			ID: id, Provider: provider, Model: model, State: stateReserved, ReservedNanoUSD: amount,
			PID: os.Getpid(), StartedUnix: now.Unix(),
			Owner: ownerToken, OwnerStart: ownStartUnix(),
			Day: day, RunID: l.runID,
		})
		return nil
	})
	return id, err
}

// resolveContext bounds the recording of an attempt that was already sent.
//
// It keeps ctx's values but not its cancellation: the attempt is billed whether
// or not anyone is still waiting for it, and ctx is often the very cancellation
// that ended the stream, so the record must still be written. resolveTimeout
// bounds the wait instead.
func resolveContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
}

// transportResult records how an attempt's HTTP exchange ended. refund is the
// provider's own statement that a rejected attempt's status proves it was
// refused before any billable work; without it a rejection keeps its
// reservation.
func (l *Ledger) transportResult(ctx context.Context, id uint64, r transport.AttemptResult, refund bool) error {
	ctx, cancel := resolveContext(ctx)
	defer cancel()
	return l.update(ctx, func(s *Snapshot) error {
		i := s.find(id)
		if i < 0 {
			return fmt.Errorf("budget: no in-flight attempt %d", id)
		}
		if s.InFlight[i].State != stateReserved {
			return fmt.Errorf("budget: attempt %d already has a transport result", id)
		}
		switch r.State {
		case transport.AttemptNotSent:
			s.remove(i)
		case transport.AttemptRejected:
			if refund {
				s.remove(i)
				s.RefusedAttempts++
				return nil
			}
			a := s.remove(i)
			s.RetainedNanoUSD += a.ReservedNanoUSD
			s.RetainedAttempts++
			s.recordAttemptRetain(a, a.ReservedNanoUSD)
		case transport.AttemptAccepted:
			s.InFlight[i].State = stateAccepted
		case transport.AttemptUnknown:
			a := s.remove(i)
			s.RetainedNanoUSD += a.ReservedNanoUSD
			s.RetainedAttempts++
			s.recordAttemptRetain(a, a.ReservedNanoUSD)
		default:
			return fmt.Errorf("budget: invalid transport state %q", r.State)
		}
		return nil
	})
}

func (l *Ledger) settle(ctx context.Context, id uint64, charge int64) error {
	if charge < 0 {
		return errors.New("budget: negative charge")
	}
	ctx, cancel := resolveContext(ctx)
	defer cancel()
	return l.update(ctx, func(s *Snapshot) error {
		i := s.find(id)
		if i < 0 || s.InFlight[i].State != stateAccepted {
			return fmt.Errorf("budget: attempt %d is not an accepted in-flight attempt", id)
		}
		if charge > math.MaxInt64-s.CommittedNanoUSD() {
			return errors.New("budget: charge overflows ledger total")
		}
		a := s.remove(i)
		s.SpentNanoUSD += charge
		s.Settled++
		s.recordAttemptSpend(a, charge)
		if charge > a.ReservedNanoUSD {
			s.Overruns++
		}
		return nil
	})
}

// retain moves an attempt's reservation to the retained total. It is
// idempotent: an attempt already resolved is left alone.
func (l *Ledger) retain(ctx context.Context, id uint64) error { return l.retainAt(ctx, id, -1) }

// retainAt retains an attempt at bound instead of its reservation, when a
// tighter upper bound on its charge is known; a negative bound means the
// reservation. The bound is recorded even when it exceeds the reservation,
// because it is the better-founded of the two.
func (l *Ledger) retainAt(ctx context.Context, id uint64, bound int64) error {
	ctx, cancel := resolveContext(ctx)
	defer cancel()
	return l.update(ctx, func(s *Snapshot) error {
		i := s.find(id)
		if i < 0 {
			return nil
		}
		a := s.remove(i)
		amount := a.ReservedNanoUSD
		if bound >= 0 {
			amount = bound
		}
		if amount > math.MaxInt64-s.CommittedNanoUSD() {
			return errors.New("budget: retained amount overflows ledger total")
		}
		s.RetainedNanoUSD += amount
		s.RetainedAttempts++
		s.recordAttemptRetain(a, amount)
		return nil
	})
}

// BatchReserveRequest describes a long-lived asynchronous batch job reservation.
type BatchReserveRequest struct {
	Provider      string
	Model         string
	ServiceTier   string
	AmountNanoUSD int64
	RemoteJobID   string
}

// ReserveBatch reserves budget for a long-lived asynchronous batch job.
// The resulting Attempt is marked Durable so PID-based liveness reclamation
// will not prematurely retire it when the submitting CLI process exits.
func (l *Ledger) ReserveBatch(ctx context.Context, req BatchReserveRequest) (uint64, error) {
	if req.Model == "" || req.AmountNanoUSD <= 0 {
		return 0, errors.New("budget: a batch reservation needs a model and a positive amount")
	}
	if len(req.RemoteJobID) > 512 {
		return 0, fmt.Errorf("budget: remote job id length %d exceeds 512", len(req.RemoteJobID))
	}
	var id uint64
	err := l.update(ctx, func(s *Snapshot) error {
		reclaimDead(s, ownerGone)
		if len(s.InFlight) >= maxInFlight {
			return fmt.Errorf("budget: %d attempts already in flight", maxInFlight)
		}
		now := l.now().UTC()
		day := now.Format("2006-01-02")
		if l.limits.LifetimeNanoUSD > 0 {
			committed := s.CommittedNanoUSD()
			if req.AmountNanoUSD > l.limits.LifetimeNanoUSD-committed {
				return fmt.Errorf("%w: this batch job may cost up to %s, and %s of the %s limit is already spent or reserved",
					ErrExhausted, USD(req.AmountNanoUSD), USD(committed), USD(l.limits.LifetimeNanoUSD))
			}
		}
		if l.limits.DailyNanoUSD > 0 {
			dayCommitted := s.DayCommittedNanoUSD(day)
			if req.AmountNanoUSD > l.limits.DailyNanoUSD-dayCommitted {
				return fmt.Errorf("%w: this batch job may cost up to %s, and %s of the %s daily (%s UTC) limit is already spent or reserved",
					ErrExhausted, USD(req.AmountNanoUSD), USD(dayCommitted), USD(l.limits.DailyNanoUSD), day)
			}
		}
		if l.limits.RunNanoUSD > 0 {
			runCommitted := s.RunCommittedNanoUSD(l.runID)
			if req.AmountNanoUSD > l.limits.RunNanoUSD-runCommitted {
				return fmt.Errorf("%w: this batch job may cost up to %s, and %s of the %s per-run limit is already spent or reserved",
					ErrExhausted, USD(req.AmountNanoUSD), USD(runCommitted), USD(l.limits.RunNanoUSD))
			}
		}
		state := stateReserved
		if req.RemoteJobID != "" {
			state = stateAccepted
		}
		id = s.NextID
		s.NextID++
		s.InFlight = append(s.InFlight, Attempt{
			ID: id, Provider: req.Provider, Model: req.Model, State: state,
			ReservedNanoUSD: req.AmountNanoUSD,
			PID:             os.Getpid(), StartedUnix: now.Unix(),
			Owner: ownerToken, OwnerStart: ownStartUnix(),
			Day: day, RunID: l.runID,
			Durable: true, RemoteJobID: req.RemoteJobID, ServiceTier: req.ServiceTier,
		})
		return nil
	})
	return id, err
}

// AcceptBatch binds a remote batch job identifier (e.g. AWS job ARN) to an
// in-flight durable batch reservation and marks it accepted.
func (l *Ledger) AcceptBatch(ctx context.Context, attemptID uint64, remoteJobID string) error {
	if remoteJobID == "" {
		return errors.New("budget: remote job id required")
	}
	if len(remoteJobID) > 512 {
		return fmt.Errorf("budget: remote job id length %d exceeds 512", len(remoteJobID))
	}
	ctx, cancel := resolveContext(ctx)
	defer cancel()
	return l.update(ctx, func(s *Snapshot) error {
		i := s.find(attemptID)
		if i < 0 {
			return fmt.Errorf("budget: no in-flight batch attempt %d", attemptID)
		}
		if !s.InFlight[i].Durable {
			return fmt.Errorf("budget: attempt %d is not a durable batch reservation", attemptID)
		}
		s.InFlight[i].State = stateAccepted
		s.InFlight[i].RemoteJobID = remoteJobID
		return nil
	})
}

// SettleBatch settles a durable batch reservation out-of-band with its final
// billed charge. Any worker process may call this after the submitting process
// has exited.
func (l *Ledger) SettleBatch(ctx context.Context, attemptID uint64, chargeNanoUSD int64) error {
	if chargeNanoUSD < 0 {
		return errors.New("budget: negative charge")
	}
	ctx, cancel := resolveContext(ctx)
	defer cancel()
	return l.update(ctx, func(s *Snapshot) error {
		i := s.find(attemptID)
		if i < 0 {
			return fmt.Errorf("budget: no in-flight batch attempt %d", attemptID)
		}
		if !s.InFlight[i].Durable {
			return fmt.Errorf("budget: attempt %d is not a durable batch reservation", attemptID)
		}
		if chargeNanoUSD > math.MaxInt64-s.CommittedNanoUSD() {
			return errors.New("budget: charge overflows ledger total")
		}
		a := s.remove(i)
		s.SpentNanoUSD += chargeNanoUSD
		s.Settled++
		s.recordAttemptSpend(a, chargeNanoUSD)
		if chargeNanoUSD > a.ReservedNanoUSD {
			s.Overruns++
		}
		return nil
	})
}

// ReleaseBatch releases an unbilled durable batch reservation (for example when
// job submission failed before AWS accepted it). It is idempotent if already resolved.
func (l *Ledger) ReleaseBatch(ctx context.Context, attemptID uint64) error {
	ctx, cancel := resolveContext(ctx)
	defer cancel()
	return l.update(ctx, func(s *Snapshot) error {
		i := s.find(attemptID)
		if i < 0 {
			return nil
		}
		if !s.InFlight[i].Durable {
			return fmt.Errorf("budget: attempt %d is not a durable batch reservation", attemptID)
		}
		s.remove(i)
		s.RefusedAttempts++
		return nil
	})
}

// RetainBatch moves a durable batch reservation to retained spend when final
// usage cannot be determined. A negative bound retains the full reservation.
func (l *Ledger) RetainBatch(ctx context.Context, attemptID uint64, boundNanoUSD int64) error {
	return l.retainAt(ctx, attemptID, boundNanoUSD)
}

// Reserve implements Authorizer against the local file-backed ledger.
func (l *Ledger) Reserve(ctx context.Context, req ReserveRequest) (uint64, error) {
	return l.reserveFor(ctx, req.Provider, req.Model, req.AmountNanoUSD)
}

// TransportResult implements Authorizer against the local file-backed ledger.
func (l *Ledger) TransportResult(ctx context.Context, id uint64, r transport.AttemptResult, refund bool) error {
	return l.transportResult(ctx, id, r, refund)
}

// Settle implements Authorizer against the local file-backed ledger.
func (l *Ledger) Settle(ctx context.Context, req SettleRequest) (int64, error) {
	if err := l.settle(ctx, req.AttemptID, req.ChargeNanoUSD); err != nil {
		return 0, err
	}
	return req.ChargeNanoUSD, nil
}

// Retain implements Authorizer against the local file-backed ledger.
func (l *Ledger) Retain(ctx context.Context, req RetainRequest) error {
	return l.retainAt(ctx, req.AttemptID, req.BoundNanoUSD)
}

// USD renders nano-USD as dollars.
func USD(nano int64) string {
	sign := ""
	if nano < 0 {
		sign, nano = "-", -nano
	}
	cents := (nano + 5_000_000) / 10_000_000
	return fmt.Sprintf("%s$%d.%02d", sign, cents/100, cents%100)
}
