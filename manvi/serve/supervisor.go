package serve

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// WorkKind classifies active work leases tracked by a WorkGuard.
type WorkKind string

const (
	WorkKindManaged     WorkKind = "managed"
	WorkKindVerify      WorkKind = "verifications"
	WorkKindScan        WorkKind = "scans"
	WorkKindEnhancement WorkKind = "enhancements"
	WorkKindReaper      WorkKind = "reapers"
	WorkKindFollowQueue WorkKind = "follow_queues"
)

// DefaultDrainTimeout bounds how long Supervisor waits for runners, pools, and
// storage to close during the draining phase before forcing socket teardown.
const DefaultDrainTimeout = 30 * time.Second

// WorkGuard tracks active work leases across all daemon runners and notifies
// idle supervision immediately whenever a lease is acquired or released.
//
// All methods on *WorkGuard are nil-safe so unit tests and stdio mode do not
// require a Supervisor.
type WorkGuard struct {
	mu      sync.Mutex
	counts  map[WorkKind]int
	total   int
	seq     uint64
	changed chan struct{}
}

// NewWorkGuard creates a WorkGuard ready to track work leases.
func NewWorkGuard() *WorkGuard {
	return &WorkGuard{
		counts:  make(map[WorkKind]int),
		changed: make(chan struct{}, 1),
	}
}

// Acquire records one active work lease of the given kind and signals idle
// supervision.
func (g *WorkGuard) Acquire(kind WorkKind) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.counts[kind]++
	g.total++
	g.seq++
	g.mu.Unlock()
	g.signal()
}

// Release ends one active work lease of the given kind and signals idle
// supervision. Extra releases for a zero count are ignored defensively.
func (g *WorkGuard) Release(kind WorkKind) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.counts[kind] > 0 {
		g.counts[kind]--
		if g.counts[kind] == 0 {
			delete(g.counts, kind)
		}
		if g.total > 0 {
			g.total--
		}
		g.seq++
	}
	g.mu.Unlock()
	g.signal()
}

func (g *WorkGuard) signal() {
	select {
	case g.changed <- struct{}{}:
	default:
	}
}

// ActiveCount returns the total number of active leases across all work kinds.
func (g *WorkGuard) ActiveCount() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total
}

// Count returns the active lease count for a single work kind.
func (g *WorkGuard) Count(kind WorkKind) int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[kind]
}

// Seq returns a monotonically increasing sequence number incremented on every
// lease acquisition or release.
func (g *WorkGuard) Seq() uint64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq
}

// Changed returns a channel signaled (coalesced) on every lease transition.
func (g *WorkGuard) Changed() <-chan struct{} {
	if g == nil {
		return nil
	}
	return g.changed
}

// BackgroundStatus returns active counts for non-managed background work kinds.
func (g *WorkGuard) BackgroundStatus() *ServeBackgroundStatus {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	st := &ServeBackgroundStatus{
		Verifications: g.counts[WorkKindVerify],
		Scans:         g.counts[WorkKindScan],
		Enhancements:  g.counts[WorkKindEnhancement],
		Reapers:       g.counts[WorkKindReaper],
		FollowQueues:  g.counts[WorkKindFollowQueue],
	}
	g.mu.Unlock()
	st.Total = st.Verifications + st.Scans + st.Enhancements + st.Reapers + st.FollowQueues
	return st
}

// SupervisorConfig configures a socket-mode daemon Supervisor.
type SupervisorConfig struct {
	// Socket configures the underlying unix SocketServer.
	Socket SocketConfig
	// Managed, Verify, Scan, Enhancement, Devmap, and Store are the long-lived
	// daemon resources whose lifecycle Supervisor owns and tears down during the
	// draining phase. Any of them may be nil when not enabled.
	Managed     *ManagedRunner
	Verify      *VerifyRunner
	Scan        *ScanRunner
	Enhancement *EnhancementRunner
	Devmap      *WarmDevmapPool
	Store       *store.Client
	// WorkGuard optionally supplies a pre-created WorkGuard. If nil, Supervisor
	// creates one and attaches it to every configured runner.
	WorkGuard *WorkGuard
	// DrainTimeout bounds runner, pool, and store teardown during shutdown.
	// Zero defaults to DefaultDrainTimeout.
	DrainTimeout time.Duration
}

// Supervisor owns the socket server and all background runners, pools, and
// storage handles for socket-served mode, coordinating work leases, event-driven
// idle exit, and dependency-ordered draining teardown.
type Supervisor struct {
	cfg    SupervisorConfig
	guard  *WorkGuard
	server *SocketServer
}

// NewSupervisor wires WorkGuard across all configured runners, binds the unix
// socket under its exclusive lockfile, and returns a Supervisor ready to Run.
func NewSupervisor(ctx context.Context, cfg SupervisorConfig) (*Supervisor, error) {
	guard := cfg.WorkGuard
	if guard == nil {
		guard = NewWorkGuard()
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = DefaultDrainTimeout
	}
	if cfg.Managed != nil {
		cfg.Managed.SetWorkGuard(guard)
	}
	if cfg.Verify != nil {
		cfg.Verify.SetWorkGuard(guard)
	}
	if cfg.Scan != nil {
		cfg.Scan.SetWorkGuard(guard)
	}
	if cfg.Enhancement != nil {
		cfg.Enhancement.SetWorkGuard(guard)
	}

	sup := &Supervisor{
		cfg:   cfg,
		guard: guard,
	}

	socketCfg := cfg.Socket
	if socketCfg.Managed == nil {
		socketCfg.Managed = cfg.Managed
	}
	socketCfg.WorkGuard = guard
	socketCfg.OnDrain = sup.drain

	srv, err := ListenSocket(ctx, socketCfg)
	if err != nil {
		return nil, err
	}
	sup.server = srv
	return sup, nil
}

// WorkGuard returns the supervisor's work lease tracker.
func (s *Supervisor) WorkGuard() *WorkGuard { return s.guard }

// Server returns the underlying SocketServer.
func (s *Supervisor) Server() *SocketServer { return s.server }

// Path returns the bound unix socket path.
func (s *Supervisor) Path() string { return s.server.Path() }

// OwnerID returns the server's owner identity.
func (s *Supervisor) OwnerID() string { return s.server.OwnerID() }

// Run serves clients until ctx ends, the server exits idle, or the listener
// fails. During shutdown, the socket stays bound in draining mode while all
// owned runners, pools, and storage close in dependency order before the socket
// is unlinked and the lockfile is released.
func (s *Supervisor) Run(ctx context.Context) error {
	return s.server.Serve(ctx)
}

// drain closes all owned resources in dependency order, bounded by DrainTimeout
// so a hung runner cannot hold the socket open indefinitely.
func (s *Supervisor) drain(context.Context) error {
	done := make(chan error, 1)
	go func() {
		done <- s.closeOwned()
	}()
	timer := time.NewTimer(s.cfg.DrainTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("daemon drain timed out after %s; forcing socket teardown", s.cfg.DrainTimeout)
	}
}

func (s *Supervisor) closeOwned() error {
	var err error
	// Phase 1: Close runners that depend on Managed leases, Devmap, and Store.
	var wg sync.WaitGroup
	var mu sync.Mutex
	addErr := func(e error) {
		if e == nil {
			return
		}
		mu.Lock()
		err = errors.Join(err, e)
		mu.Unlock()
	}
	closeAsync := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			addErr(fn())
		}()
	}
	if s.cfg.Verify != nil {
		closeAsync(s.cfg.Verify.Close)
	}
	if s.cfg.Scan != nil {
		closeAsync(s.cfg.Scan.Close)
	}
	if s.cfg.Enhancement != nil {
		closeAsync(s.cfg.Enhancement.Close)
	}
	wg.Wait()

	// Phase 2: Close ManagedRunner (stops jobs and reapers, writes final states to Store).
	if s.cfg.Managed != nil {
		err = errors.Join(err, s.cfg.Managed.Close())
	}

	// Phase 3: Close WarmDevmapPool now that Verify and Scan are finished.
	if s.cfg.Devmap != nil {
		err = errors.Join(err, s.cfg.Devmap.Close())
	}

	// Phase 4: Close Store last so all runner flushes to --workbench-db complete first.
	if s.cfg.Store != nil {
		s.cfg.Store.Close()
	}
	return err
}
