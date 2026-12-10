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

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func dependencyError(operation string, err error) *Error {
	retryable := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	return &Error{Code: ErrDependency, Message: fmt.Sprintf("%s unavailable: %v", operation, err), Retryable: retryable}
}

const (
	// maxWarmDevmapPoolEntries bounds how many `devmap mcp` children the pool
	// keeps warm at once.
	maxWarmDevmapPoolEntries = 16
	// warmDevmapIdleTTL is how long a warm client may go without a call before
	// the pool closes its child.
	warmDevmapIdleTTL = 10 * time.Minute
	// maxWarmDevmapEvictErrors bounds the close errors the pool remembers for
	// Close to report; further ones are counted, not kept.
	maxWarmDevmapEvictErrors = 8
)

// errDevmapPoolClosed is what a call through a handle answers once the pool is
// closed.
var errDevmapPoolClosed = errors.New("the devmap pool is closed")

// WarmDevmapPool maintains a bounded per-root pool of warm `devmap mcp` stdio
// clients (`P0.3`) as an LRU with idle expiry.
type WarmDevmapPool struct {
	binary      string
	now         func() time.Time
	closeClient func(*mapclient.Client) error

	mu           sync.Mutex
	closed       bool
	clients      map[rootIdent]*PooledDevmap
	reaper       *time.Timer
	pendingClose []*PooledDevmap
	evictErrs    []error
	evictDropped int
	subsystems   subsystemCache
}

// PooledDevmap is the handle ForRoot returns: a client for one root whose every
// call is counted while it runs. It satisfies DevmapClient and ScanDevmap.
type PooledDevmap struct {
	pool   *WarmDevmapPool
	root   string
	id     rootIdent
	client *mapclient.Client
	pooled bool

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
		default:
			stale = append(stale, w)
		}
	}
	return stale
}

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

func (p *WarmDevmapPool) takePendingLocked() []*PooledDevmap {
	dropped := p.pendingClose
	p.pendingClose = nil
	return dropped
}

// ForRoot returns a warm `devmap` client scoped to root (canonicalized when
// resolvable).
func (p *WarmDevmapPool) ForRoot(root string) *PooledDevmap {
	canon, id, usable := resolveRoot(root)
	stale := p.staleEntries()
	p.mu.Lock()
	p.dropStaleLocked(stale)
	w := p.entryLocked(canon, id, usable)
	dropped := p.takePendingLocked()
	p.armReaperLocked()
	p.mu.Unlock()
	p.retire(dropped)
	return w
}

func (p *WarmDevmapPool) entryLocked(canon string, id rootIdent, usable bool) *PooledDevmap {
	if p.closed || !usable {
		return p.unpooled(canon)
	}
	if existing, ok := p.clients[id]; ok {
		return existing
	}
	if len(p.clients) >= maxWarmDevmapPoolEntries && !p.evictOldestIdleLocked() {
		return p.unpooled(canon)
	}
	c := mapclient.New(p.binary, canon)
	c.EnableWarmMCP()
	w := &PooledDevmap{pool: p, root: canon, id: id, client: c, pooled: true, lastUsed: p.now()}
	p.clients[id] = w
	return w
}

func (p *WarmDevmapPool) unpooled(canon string) *PooledDevmap {
	return &PooledDevmap{pool: p, root: canon, client: mapclient.New(p.binary, canon)}
}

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

func (w *PooledDevmap) lease() (*mapclient.Client, func()) {
	if !w.pooled {
		return w.client, func() {}
	}
	p := w.pool
	p.mu.Lock()
	stale := w.evicted
	p.mu.Unlock()
	var canon string
	var id rootIdent
	var usable bool
	if stale {
		canon, id, usable = resolveRoot(w.root)
	}
	idle := p.staleEntries()
	p.mu.Lock()
	p.dropStaleLocked(idle)
	target := w
	if w.evicted || p.clients[w.id] != w {
		if !stale {
			canon, id, usable = w.root, w.id, true
		}
		target = p.entryLocked(canon, id, usable)
	}
	if !target.pooled {
		dropped := p.takePendingLocked()
		p.mu.Unlock()
		p.retire(dropped)
		return target.client, func() {}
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
			_ = target.client.Close()
		}
	}
}

func (w *PooledDevmap) open() (*mapclient.Client, func(), error) {
	w.pool.mu.Lock()
	closed := w.pool.closed
	w.pool.mu.Unlock()
	if closed {
		return nil, nil, errDevmapPoolClosed
	}
	c, done := w.lease()
	return c, done, nil
}

// Status is the DevmapClient and ScanDevmap status call, counted as in flight.
func (w *PooledDevmap) Status(ctx context.Context) (*mapclient.Status, error) {
	c, done, err := w.open()
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Status(ctx)
}

// Dead is the ScanDevmap dead-symbol call, counted as in flight.
func (w *PooledDevmap) Dead(ctx context.Context) (mapclient.Result[mapclient.DeadSymbol], error) {
	c, done, err := w.open()
	if err != nil {
		return mapclient.Result[mapclient.DeadSymbol]{}, err
	}
	defer done()
	return c.Dead(ctx)
}

// Advanced is the DevmapClient and ScanDevmap advanced query, counted as in flight.
func (w *PooledDevmap) Advanced(ctx context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	c, done, err := w.open()
	if err != nil {
		return mapclient.AdvancedResult{}, err
	}
	defer done()
	return c.Advanced(ctx, q)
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

// DevmapClient is the narrow code-intelligence service used internally by
// scan and verify runners.
type DevmapClient interface {
	Status(context.Context) (*mapclient.Status, error)
	Advanced(context.Context, mapclient.AdvancedQuery) (mapclient.AdvancedResult, error)
}
