package serve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

const (
	// maxWarmDevmapPoolEntries bounds how many `devmap mcp` children the pool
	// keeps warm at once.
	maxWarmDevmapPoolEntries = 16
	// warmDevmapIdleTTL is how long a warm client may go without a call before
	// the pool closes its child. The pool is otherwise only bounded by count, so
	// a long-lived sidecar that saw a root once kept its process for good.
	warmDevmapIdleTTL = 10 * time.Minute
	// maxWarmDevmapEvictErrors bounds the close errors the pool remembers for
	// Close to report; further ones are counted, not kept.
	maxWarmDevmapEvictErrors = 8
)

// errDevmapPoolClosed is what a call through a handle answers once the pool is
// closed. A closed pool must not start another child, and the only client it
// could hand out then is one nothing would ever close.
var errDevmapPoolClosed = errors.New("the devmap pool is closed")

// WarmDevmapPool maintains a bounded per-root pool of warm `devmap mcp` stdio
// clients (`P0.3`) as an LRU with idle expiry.
//
// At most maxWarmDevmapPoolEntries roots hold a warm session, keyed by the
// directory's identity (rootIdent) rather than its spelling. A new root
// arriving at a full pool evicts the least recently used client that has no
// call in flight; when every client is mid-call it receives an unpooled CLI
// client instead, so a session with an RPC in flight is never closed under it.
// A client idle for warmDevmapIdleTTL, or whose root is gone, is no longer a
// directory or is now a different directory, is dropped. Every dropped client
// is Closed before the call that dropped it returns.
type WarmDevmapPool struct {
	// Chosen says the person named the binary; set it before the first ForRoot.
	Chosen bool
	// Refused, when set, says why the person's setting runs nothing; set it
	// before the first ForRoot (or use NewWarmDevmapPoolComponent).
	Refused string

	binary    string
	component hostprogram.Component
	// now is the pool's clock and closeClient how it retires a client; both are
	// fields so a test can drive idle expiry without sleeping and count closes.
	now         func() time.Time
	closeClient func(*mapclient.Client) error

	mu      sync.Mutex
	closed  bool
	clients map[rootIdent]*PooledDevmap
	reaper  *time.Timer
	// pendingClose holds clients already removed from clients whose child has
	// not been closed yet, so a close happens outside the lock but never gets lost.
	pendingClose []*PooledDevmap
	evictErrs    []error
	evictDropped int
	subsystems   subsystemCache
}

// PooledDevmap is the handle ForRoot returns: a client for one root whose every
// call is counted while it runs, which is what lets the pool tell an idle
// client from one it must not close. It satisfies DevmapClient and ScanDevmap.
type PooledDevmap struct {
	pool   *WarmDevmapPool
	root   string
	id     rootIdent
	client *mapclient.Client
	// resolveErr holds any refusal or lookup error returned by Component.For so
	// open returns it directly instead of invoking mapclient on a synthetic path.
	resolveErr error
	// pooled is false for the unpooled CLI client an overflowing pool or an
	// unusable root gets; such a handle owns no child and is never counted.
	pooled bool

	// The fields below are guarded by pool.mu.
	inflight int
	lastUsed time.Time
	evicted  bool
}

// NewWarmDevmapPool builds a bounded warm `devmap mcp` client pool for binary.
func NewWarmDevmapPool(binary string) *WarmDevmapPool {
	return &WarmDevmapPool{
		binary:      binary,
		now:         time.Now,
		closeClient: (*mapclient.Client).Close,
		clients:     make(map[rootIdent]*PooledDevmap),
	}
}

// NewWarmDevmapPoolComponent builds a bounded warm `devmap mcp` client pool
// for a resolved hostprogram.Component, preserving Chosen, Rejected, and Refused.
func NewWarmDevmapPoolComponent(c hostprogram.Component) *WarmDevmapPool {
	p := NewWarmDevmapPool(c.Path)
	p.Chosen = c.Chosen
	p.Refused = c.Refused
	p.component = c
	return p
}

func (p *WarmDevmapPool) resolveComponent() hostprogram.Component {
	c := p.component
	if c.Path == "" {
		c.Path = p.binary
	}
	if p.Chosen {
		c.Chosen = true
	}
	if p.Refused != "" {
		c.Refused = p.Refused
	}
	return c
}

// resolveRoot canonicalizes root and reads its identity. usable is false when
// root is not an existing directory, and such a root is never pooled. The
// filesystem is touched here, outside p.mu, so a slow disk stalls the caller
// and never the pool.
func resolveRoot(root string) (canon string, id rootIdent, usable bool) {
	canon = root
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != "" {
		canon = resolved
	}
	info, err := os.Stat(canon)
	if err != nil || !info.IsDir() {
		return canon, rootIdent{}, false
	}
	return canon, identOf(info, canon), true
}

// staleEntries stats, without holding p.mu, every idle pooled root and returns
// those that are gone, no longer a directory, or no longer the directory the
// client was started in. dropStaleLocked confirms each under the lock.
func (p *WarmDevmapPool) staleEntries() []*PooledDevmap {
	p.mu.Lock()
	snapshot := make([]*PooledDevmap, 0, len(p.clients))
	for _, w := range p.clients {
		if w.inflight == 0 {
			snapshot = append(snapshot, w)
		}
	}
	p.mu.Unlock()
	var stale []*PooledDevmap
	for _, w := range snapshot {
		info, err := os.Stat(w.root)
		switch {
		case err == nil && info.IsDir() && identOf(info, w.root) == w.id:
		case err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			// An unreadable root is not evidence it is gone.
		default:
			stale = append(stale, w)
		}
	}
	return stale
}

// dropStaleLocked evicts the entries staleEntries named that are still pooled
// and still idle, and every idle one past the TTL. The caller holds p.mu.
func (p *WarmDevmapPool) dropStaleLocked(stale []*PooledDevmap) {
	if p.closed {
		return
	}
	for _, w := range stale {
		if p.clients[w.id] == w && w.inflight == 0 {
			p.evictLocked(w)
		}
	}
	now := p.now()
	for _, w := range p.clients {
		// A clock that stepped backwards must not make a client look newer than
		// now forever.
		if w.lastUsed.After(now) {
			w.lastUsed = now
		}
		if w.inflight == 0 && now.Sub(w.lastUsed) >= warmDevmapIdleTTL {
			p.evictLocked(w)
		}
	}
}

func (p *WarmDevmapPool) evictLocked(w *PooledDevmap) {
	delete(p.clients, w.id)
	w.evicted = true
	p.pendingClose = append(p.pendingClose, w)
}

// takePendingLocked returns every client awaiting a close. The caller holds
// p.mu and passes the result to retire after unlocking.
func (p *WarmDevmapPool) takePendingLocked() []*PooledDevmap {
	dropped := p.pendingClose
	p.pendingClose = nil
	return dropped
}

// ForRoot returns a warm `devmap` client scoped to root (canonicalized when
// resolvable).
func (p *WarmDevmapPool) ForRoot(ctx context.Context, root string) *PooledDevmap {
	canon, id, usable := resolveRoot(root)
	// Judged out here: it reads the filesystem.
	program, resolveErr, judged := p.program(ctx, canon)
	stale := p.staleEntries()
	p.mu.Lock()
	p.dropStaleLocked(stale)
	w := p.entryLocked(canon, program, resolveErr, id, usable && judged)
	dropped := p.takePendingLocked()
	p.armReaperLocked()
	p.mu.Unlock()
	p.retire(dropped)
	return w
}

// entryLocked is the pooled handle for the root, evicting the least recently
// used idle one to make room. The caller holds p.mu.
func (p *WarmDevmapPool) entryLocked(canon, program string, resolveErr error, id rootIdent, usable bool) *PooledDevmap {
	if p.closed || !usable {
		return p.unpooled(canon, program, resolveErr)
	}
	if existing, ok := p.clients[id]; ok {
		return existing
	}
	// A refusal owns no child, so it takes no slot, and it is judged afresh on
	// the next request: a kept one would outlive the reason for it.
	if resolveErr != nil {
		return p.unpooled(canon, program, resolveErr)
	}
	if len(p.clients) >= maxWarmDevmapPoolEntries && !p.evictOldestIdleLocked() {
		return p.unpooled(canon, program, resolveErr)
	}
	c := mapclient.New(program, canon)
	c.EnableWarmMCP()
	w := &PooledDevmap{pool: p, root: canon, id: id, client: c, pooled: true, lastUsed: p.now()}
	p.clients[id] = w
	return w
}

// program is the devmap to run for root, together with any refusal or lookup
// error from hostprogram.Component.For. judged is false when the caller's
// context ended, or the lookup ran out of time, before there was an answer: the
// pool keeps no client for that, so the next request asks again.
func (p *WarmDevmapPool) program(ctx context.Context, root string) (path string, err error, judged bool) {
	path, err = p.resolveComponent().For(ctx, root)
	return path, err, !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (p *WarmDevmapPool) unpooled(canon, program string, resolveErr error) *PooledDevmap {
	return &PooledDevmap{pool: p, root: canon, client: mapclient.New(program, canon), resolveErr: resolveErr}
}

// evictOldestIdleLocked evicts the least recently used client with no call in
// flight and reports whether it made room.
func (p *WarmDevmapPool) evictOldestIdleLocked() bool {
	var oldest *PooledDevmap
	for _, w := range p.clients {
		if w.inflight == 0 && (oldest == nil || w.lastUsed.Before(oldest.lastUsed)) {
			oldest = w
		}
	}
	if oldest == nil {
		return false
	}
	p.evictLocked(oldest)
	return true
}

// retire closes dropped clients outside the lock, since closing waits on a
// child process. A failure is kept, bounded, for Close to report.
func (p *WarmDevmapPool) retire(dropped []*PooledDevmap) {
	var errs []error
	for _, w := range dropped {
		if err := p.closeClient(w.client); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return
	}
	p.mu.Lock()
	for _, err := range errs {
		if len(p.evictErrs) < maxWarmDevmapEvictErrors {
			p.evictErrs = append(p.evictErrs, err)
		} else {
			p.evictDropped++
		}
	}
	p.mu.Unlock()
}

// armReaperLocked schedules the next idle sweep while any client is pooled, so
// an expired client is closed even when no further request arrives.
func (p *WarmDevmapPool) armReaperLocked() {
	if p.reaper != nil || p.closed || len(p.clients) == 0 {
		return
	}
	p.reaper = time.AfterFunc(warmDevmapIdleTTL, p.reap)
}

func (p *WarmDevmapPool) reap() {
	stale := p.staleEntries()
	p.mu.Lock()
	p.reaper = nil
	p.dropStaleLocked(stale)
	dropped := p.takePendingLocked()
	p.armReaperLocked()
	p.mu.Unlock()
	p.retire(dropped)
}

// lease marks one call as in flight on the client for w's root and returns it
// with the function that ends the call. A handle the pool has since evicted
// resolves to the root's current handle first, so a call never runs on a client
// that was closed, which would restart its child with nothing left to close it.
//
// When the call ends on a client the pool has since been closed under, the
// client is closed once more: a call that was in flight at Close may have made
// mapclient start a replacement child, and nothing else would stop it.
func (w *PooledDevmap) lease(ctx context.Context) (*mapclient.Client, func()) {
	c, done, _ := w.leaseWithErr(ctx)
	return c, done
}

func (w *PooledDevmap) leaseWithErr(ctx context.Context) (*mapclient.Client, func(), error) {
	if !w.pooled {
		return w.client, func() {}, w.resolveErr
	}
	p := w.pool
	p.mu.Lock()
	stale := w.evicted
	p.mu.Unlock()
	var canon string
	var id rootIdent
	var usable bool
	program := w.client.Binary
	resolveErr := w.resolveErr
	if stale {
		var judged bool
		canon, id, usable = resolveRoot(w.root)
		program, resolveErr, judged = p.program(ctx, canon)
		usable = usable && judged
	}
	idle := p.staleEntries()
	p.mu.Lock()
	p.dropStaleLocked(idle)
	target := w
	if w.evicted || p.clients[w.id] != w {
		if !stale {
			canon, id, usable = w.root, w.id, true
		}
		target = p.entryLocked(canon, program, resolveErr, id, usable)
	}
	if !target.pooled {
		dropped := p.takePendingLocked()
		p.mu.Unlock()
		p.retire(dropped)
		return target.client, func() {}, target.resolveErr
	}
	target.inflight++
	target.lastUsed = p.now()
	dropped := p.takePendingLocked()
	p.armReaperLocked()
	p.mu.Unlock()
	p.retire(dropped)
	return target.client, func() {
		p.mu.Lock()
		target.inflight--
		target.lastUsed = p.now()
		reclose := target.evicted && target.inflight == 0 && p.closed
		p.mu.Unlock()
		if reclose {
			// Idempotent, and deliberately not p.closeClient: the first close
			// was already counted, and this one only stops a restarted child.
			_ = target.client.Close()
		}
	}, nil
}

func (w *PooledDevmap) open(ctx context.Context) (*mapclient.Client, func(), error) {
	w.pool.mu.Lock()
	closed := w.pool.closed
	w.pool.mu.Unlock()
	if closed {
		return nil, nil, errDevmapPoolClosed
	}
	c, done, err := w.leaseWithErr(ctx)
	if err != nil {
		return nil, nil, err
	}
	return c, done, nil
}

// Status is the DevmapClient and ScanDevmap status call, counted as in flight.
func (w *PooledDevmap) Status(ctx context.Context) (*mapclient.Status, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Status(ctx)
}

// Dead is the ScanDevmap dead-symbol call, counted as in flight.
func (w *PooledDevmap) Dead(ctx context.Context) (mapclient.DeadResult, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return mapclient.DeadResult{}, err
	}
	defer done()
	return c.Dead(ctx)
}

// DeadForPaths runs `devmap dead --path <file>...` scoped to the given
// repository-relative path prefixes, counted as in flight.
func (w *PooledDevmap) DeadForPaths(ctx context.Context, paths []string, budget int) (mapclient.DeadResult, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return mapclient.DeadResult{}, err
	}
	defer done()
	return devmapext.DeadForPaths(ctx, c, paths, budget)
}

// Deps returns outbound dependency edges for a file or symbol, counted as in flight.
func (w *PooledDevmap) Deps(ctx context.Context, file string) (mapclient.Result[mapclient.Edge], error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return mapclient.Result[mapclient.Edge]{}, err
	}
	defer done()
	return c.Deps(ctx, file)
}

// Seed runs `devmap seed` to provision or synchronize a linked worktree's index
// from a registered donor checkout, counted as in flight.
func (w *PooledDevmap) Seed(ctx context.Context, opts mapclient.SeedOptions) (*mapclient.SeedReport, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Seed(ctx, opts)
}

// Build runs `devmap build` for this root, counted as in flight.
func (w *PooledDevmap) Build(ctx context.Context, timeout time.Duration) (*mapclient.BuildReport, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Build(ctx, timeout)
}

// BuildSeedFrom runs `devmap build --seed-from <seedFrom>` for this root,
// counted as in flight.
func (w *PooledDevmap) BuildSeedFrom(ctx context.Context, seedFrom string, timeout time.Duration) (*mapclient.BuildReport, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.BuildSeedFrom(ctx, seedFrom, timeout)
}

// Advanced is the DevmapClient and ScanDevmap advanced query, counted as in flight.
func (w *PooledDevmap) Advanced(ctx context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return mapclient.AdvancedResult{}, err
	}
	defer done()
	return c.Advanced(ctx, q)
}

// Extended runs one of devmapext's extended queries (blast, suspects, ...)
// against this root's client, counted as in flight. q must already have been
// through devmapext.Validate.
func (w *PooledDevmap) Extended(ctx context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	c, done, err := w.open(ctx)
	if err != nil {
		return mapclient.AdvancedResult{}, err
	}
	defer done()
	return devmapext.Run(ctx, c, q)
}

// Close terminates every pooled warm `devmap mcp` subprocess and reports any
// close failure the pool kept while evicting.
func (p *WarmDevmapPool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	if p.reaper != nil {
		p.reaper.Stop()
		p.reaper = nil
	}
	toClose := p.takePendingLocked()
	for _, w := range p.clients {
		w.evicted = true
		toClose = append(toClose, w)
	}
	p.clients = nil
	joined := errors.Join(p.evictErrs...)
	if p.evictDropped > 0 {
		joined = errors.Join(joined, fmt.Errorf("and %d more devmap close errors", p.evictDropped))
	}
	p.evictErrs, p.evictDropped = nil, 0
	p.mu.Unlock()

	for _, w := range toClose {
		joined = errors.Join(joined, p.closeClient(w.client))
	}
	return joined
}

// SubsystemsForRoot returns the cached subsystem map (code_graph.json) for
// root when present, or an untyped nil when the repository has none.
func (p *WarmDevmapPool) SubsystemsForRoot(root string) policy.SubsystemMap {
	if p == nil {
		return nil
	}
	return p.subsystems.load(root)
}

// DevmapClient is the narrow code-intelligence service internal host-plane
// callers (refine, verify) need.
type DevmapClient interface {
	Status(context.Context) (*mapclient.Status, error)
	Advanced(context.Context, mapclient.AdvancedQuery) (mapclient.AdvancedResult, error)
}

func dependencyError(operation string, err error) *Error {
	retryable := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	return &Error{Code: ErrDependency, Message: fmt.Sprintf("%s unavailable: %v", operation, err), Retryable: retryable}
}
