package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Socket-served mode: `manvi serve --listen <path>`.
//
// The stdio server lives and dies with the program that spawned it, and so do
// the managed jobs it hosts. A host that wants to leave jobs running when it
// quits, and find them again when it starts, needs a server that does not
// depend on it. This is that server: the same framed NDJSON protocol, spoken
// over a unix socket, with the managed runner (and the provider processes it
// owns) kept across the clients that come and go.
//
// What a client sees is exactly what a stdio host sees: one New(conn, opts)
// server per connection, so each connection has its own chat state and lane
// pool and the wire is unchanged. What is shared is what the host-plane modules
// close over: the managed runner and the store. A connection ending cancels only
// that connection's requests; managed jobs run on their own contexts and carry
// on.
//
// Output a job produces while no client is attached is not buffered here. The
// server never pushes a line the host did not ask for (protocol.go), and a job's
// text and tool snapshot are checkpointed into its run record by its own drive
// loop (runs.protocol), bounded by maxManagedOutput, whether or not anyone is
// connected. A reconnecting host reads the record. There is no in-memory backlog
// for a disconnected client to overflow.
//
// Security model.
//
//   - The socket lives in a directory this process owns and only it can enter
//     (mode 0700, owned by the effective uid), and is itself mode 0600. An
//     existing directory is checked, never repaired: chmod-ing a directory the
//     operator pointed us at would change something that is not ours.
//   - The socket path and its directory must not be symbolic links, and the path
//     must name a socket (or nothing). A regular file at the path is never
//     removed. A socket at the path is removed only when nothing answers on it.
//   - Every accepted connection is checked against the kernel's record of the
//     peer's uid (SO_PEERCRED / LOCAL_PEERCRED) and closed unless it is this
//     process's own uid. A platform that cannot report it refuses to serve:
//     authenticating nobody is not a fallback.
//   - The peer uid is the only authentication. Every process running as this user
//     can drive the server, as every such process can already drive a stdio
//     server it spawned or read the profile database the server writes.
//
// Controlling client. Exactly one connection controls the server at a time:
// only it can send ops, so there are never two writers.
//
//   - A connection that arrives while the slot is free becomes the controller at
//     once; no handshake is needed, and a stdio host's bytes work unchanged.
//   - A connection that arrives while there is a controller is a waiting
//     connection. It is answered E_CONTROLLER_BUSY (retryable) to everything
//     except serve.status, which reports who the server is and which jobs are
//     live, and serve.takeover. It is closed after waitingIdle with no request.
//   - The controller leaving frees the slot: closing the connection (or the
//     process dying, which the kernel closes for it) is a handover, and the next
//     client to connect controls. The slot is not free until the previous
//     controller's connection has been fully served out, so a new client never
//     runs beside a request the old one left in flight; requests it left are
//     given disconnectGrace to answer a half-closed peer and are then cancelled.
//   - serve.takeover is the explicit replacement of a live controller: the
//     current controller is cancelled and its connection closed, the server waits
//     (bounded by takeoverWait) for that to finish, and only then does the caller
//     become the controller. If it does not finish in time the takeover is
//     refused, retryably, and nothing changes hands: failing closed beats two
//     writers. Two takeovers racing are decided by whichever claims the slot
//     first; the other is told the server is busy.
//
// Jobs keep running while no client is attached. The server ends only on
// SIGINT/SIGTERM, on an idle exit (no client and no live managed job for
// IdleExit), or on a listener failure; a client disconnecting is not one of them.
// serve.stop_all is the explicit way to end every job.

// MaxIdleExit bounds the idle period. An unbounded idle server is a daemon
// nobody asked for.
const MaxIdleExit = 24 * time.Hour

const (
	socketFileMode = 0o600
	socketDirMode  = 0o700
	// maxSocketPath keeps the address inside sockaddr_un.sun_path, which is 104
	// bytes on macOS and 108 on Linux, NUL included.
	maxSocketPath = 100
	// maxSocketConns bounds the connections held at once: the controller and the
	// waiting. Past it a connection is closed without a word.
	maxSocketConns = 8
	// maxWaitingLine bounds a line from a connection that is not the controller;
	// the only requests it can make are tiny.
	maxWaitingLine = 4 << 10
	// shutdownWait bounds how long shutdown waits for connection handlers.
	shutdownWait = 10 * time.Second
)

var (
	// disconnectGrace is how long the requests a vanished controller left in
	// flight may still be answered before they are cancelled. Tests shorten it.
	disconnectGrace = 5 * time.Second
	// takeoverWait bounds how long a takeover waits for the previous controller to
	// be served out.
	takeoverWait = 10 * time.Second
	// socketWriteStall bounds one write to a client. A controller that stops
	// reading would otherwise hold the slot, and a lane, for ever.
	socketWriteStall = 30 * time.Second
	// waitingIdle is how long a waiting connection may sit without a request.
	waitingIdle = 30 * time.Second
	// idlePollInterval overrides watchIdle's tick interval when positive. Tests
	// set it to verify sub-millisecond connections against a 1-second poll.
	idlePollInterval time.Duration
	// socketLockWait bounds how long ListenSocket waits for an exiting daemon
	// whose listener is already closed to finish OnShutdown and release the
	// sibling lockfile. Kept shorter than host startup deadlines (10s).
	socketLockWait = 5 * time.Second
	// socketLockPollInterval is the delay between lock acquisition retries
	// during a bounded shutdown handoff wait.
	socketLockPollInterval = 25 * time.Millisecond
)

var (
	errIdleExit       = errors.New("no client and no live managed job for the idle period")
	errSocketLockHeld = errors.New("socket lock is held")
)

type socketLockHeldError struct {
	socketPath string
	lockPath   string
}

func (e *socketLockHeldError) Error() string {
	return fmt.Sprintf("%s is already being served (lock %s is held)", e.socketPath, e.lockPath)
}

func (e *socketLockHeldError) Is(target error) bool {
	return target == errSocketLockHeld
}

// SocketConfig configures ListenSocket.
type SocketConfig struct {
	// Path is the absolute path of the socket.
	Path string
	// Options configures the server each connection gets. Its Modules are shared
	// by every connection, so the runners they hold outlive any one of them. It
	// must not contain a ControlModule: the socket server adds its own.
	Options Options
	// Managed is the runner whose jobs keep the server alive and which
	// serve.status and serve.stop_all report on. Nil for a server that hosts none.
	Managed *ManagedRunner
	// Scheduler is the session schedule runner whose pending/active wake-ups
	// keep the server alive and which serve.status and serve.stop_all report on.
	Scheduler *ScheduleRunner
	// BackgroundActivity, when set, returns the number of active background
	// operations (managed jobs, reapers, armed follow-up queues, verifications,
	// scans, or enhancements) that should keep the server alive. When nil, the
	// server falls back to Managed.ActiveCount().
	BackgroundActivity func() int
	// OnShutdown, when set, runs during server shutdown after listeners and
	// client connections have stopped and before the socket file is unlinked
	// and the sibling lockfile is released.
	OnShutdown func() error
	// IdleExit is how long the server waits with no client and no live managed
	// job before it exits. Required, positive, at most MaxIdleExit.
	IdleExit time.Duration
	// Log receives one line per notable event (a refused peer, a takeover, the
	// reason the server stopped). Nil discards them.
	Log io.Writer

	// peer reads a connection's peer uid; tests replace it.
	peer func(*net.UnixConn) (uint32, error)
}

// CombineBackgroundActivity returns a BackgroundActivity callback aggregating
// active background work across all workbench runners. Any nil runner is ignored.
func CombineBackgroundActivity(managed *ManagedRunner, verify *VerifyRunner, scan *ScanRunner, enhancements *EnhancementRunner) func() int {
	return func() int {
		return managed.ActiveCount() + verify.ActiveCount() + scan.ActiveCount() + enhancements.ActiveCount()
	}
}

// SocketServer is a bound socket and the controller state of the server on it.
type SocketServer struct {
	cfg         SocketConfig
	listener    *net.UnixListener
	lock        *socketLock
	path        string
	made        os.FileInfo
	owner       string
	pid         int
	uid         uint32
	opts        Options
	server      *Server
	cleanupOnce sync.Once

	mu           sync.Mutex
	ctrl         *controller
	queue        []*waiter
	conns        map[net.Conn]struct{}
	connSeq      uint64
	lastActivity time.Time
	closing      bool
	wg           sync.WaitGroup
}

// controller is the one connection that controls the server.
type controller struct {
	conn               net.Conn
	ctx                context.Context
	cancel             context.CancelFunc
	done               chan struct{}
	draining           bool
	disconnectDraining bool
	takeoverDraining   bool
}

// waiter is a non-controlling connection queued for FIFO handover promotion.
type waiter struct {
	conn     net.Conn
	promoted chan struct{}
	ctrl     *controller // guarded by SocketServer.mu
}

// ErrSocketUnsupported is returned when socket-served mode (--listen or
// --attach) is invoked on a platform that cannot verify peer credentials on
// Unix sockets.
var ErrSocketUnsupported = errors.New("socket-served mode is not available on this platform: it cannot check who connects, and a socket that authenticates nobody is not offered")

// CheckSocketPlatform reports whether this platform supports peer-credential
// authenticated Unix sockets for socket-served mode.
func CheckSocketPlatform() error {
	if !peerCredSupported {
		return ErrSocketUnsupported
	}
	return nil
}

// ListenSocket checks the path and its directory, binds the socket and returns
// the server. Nothing is accepted until Serve. Every refusal happens here, before
// anything exists on disk that the refusal would have to clean up. ctx bounds the
// one connection it makes, to ask whether a socket already at the path is served.
func ListenSocket(ctx context.Context, cfg SocketConfig) (*SocketServer, error) {
	if err := CheckSocketPlatform(); err != nil {
		return nil, err
	}
	if cfg.peer == nil {
		cfg.peer = peerUID
	}
	if cfg.IdleExit <= 0 || cfg.IdleExit > MaxIdleExit {
		return nil, fmt.Errorf("the idle exit is between 1ns and %s, not %s", MaxIdleExit, cfg.IdleExit)
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	uid := uint32(os.Geteuid()) // #nosec G115 -- peerCredSupported platforms have no negative uid
	path, err := checkedSocketPath(cfg.Path, uid)
	if err != nil {
		return nil, err
	}
	s := &SocketServer{cfg: cfg, path: path, pid: os.Getpid(), uid: uid, conns: map[net.Conn]struct{}{}}
	s.opts = cfg.Options
	s.opts.Modules = append(append([]Module(nil), cfg.Options.Modules...), ControlModule{Control: s})
	// Build the persistent host-plane Server once for the lifetime of this
	// SocketServer so chat ledgers, calibrators, capability probes, and graph
	// caches survive across controller reconnects and takeovers.
	srv := New(io.Discard, s.opts)
	if srv.configErr != nil {
		return nil, fmt.Errorf("configure host plane: %w", srv.configErr)
	}
	s.server = srv
	if s.owner, err = managedOwnerID(); err != nil {
		return nil, err
	}
	lock, err := acquireSocketLockWithHandoff(ctx, path, uid)
	if err != nil {
		return nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			_ = lock.Release()
		}
	}()
	if err := clearStaleSocket(ctx, path, uid); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	// The unlink on close would remove whatever is at the path, which by then may
	// not be our file; shutdown removes it only after checking.
	listener.SetUnlinkOnClose(false)
	s.listener = listener
	s.lock = lock
	if err := s.secureSocket(); err != nil {
		_ = listener.Close()
		return nil, err
	}
	keepLock = true
	return s, nil
}

// secureSocket sets the socket's mode and records the file so shutdown can tell
// it from a successor's. The directory is 0700, so the window between bind and
// chmod is not reachable by anyone else; this makes the socket's own mode right
// regardless of the umask.
func (s *SocketServer) secureSocket() error {
	if err := os.Chmod(s.path, socketFileMode); err != nil {
		return fmt.Errorf("restrict %s: %w", s.path, err)
	}
	info, err := os.Lstat(s.path)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", s.path, err)
	}
	owner, ok := fileOwner(info)
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != socketFileMode || !ok || owner != s.uid {
		_ = os.Remove(s.path)
		return fmt.Errorf("%s is not the 0600 socket this process just bound", s.path)
	}
	s.made = info
	return nil
}

// checkedSocketPath validates the requested path and its directory and returns
// the path to bind: the directory resolved, the socket's own name unchanged.
func checkedSocketPath(raw string, uid uint32) (string, error) {
	if raw == "" || !filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
		return "", errors.New("the socket path is an absolute path")
	}
	path := filepath.Clean(raw)
	dir, name := filepath.Split(path)
	dir = filepath.Clean(dir)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("%s does not name a socket file", raw)
	}
	if err := checkSocketDir(dir, uid); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", dir, err)
	}
	path = filepath.Join(resolved, name)
	if len(path) > maxSocketPath {
		return "", fmt.Errorf("the socket path is %d bytes; a unix socket address holds at most %d: use a shorter directory", len(path), maxSocketPath)
	}
	return path, nil
}

// checkSocketDir makes sure dir is a real directory, owned by this uid and
// closed to everyone else, creating it (the last component only, 0700) when it
// is absent. It never changes an existing directory.
func checkSocketDir(dir string, uid uint32) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if mkErr := os.Mkdir(dir, socketDirMode); mkErr != nil {
			return fmt.Errorf("create %s: %w", dir, mkErr)
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", dir, err)
	}
	owner, known := fileOwner(info)
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link: the socket's directory must be a real directory", dir)
	case !info.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case !known || owner != uid:
		return fmt.Errorf("%s is not owned by this user", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s is accessible to other users (mode %04o): make it 0700 or choose another directory", dir, info.Mode().Perm())
	}
	return nil
}

// clearStaleSocket removes a socket nothing answers on, and refuses everything
// else that is in the way: a link, a file that is not a socket, a socket someone
// else owns, a socket that is being served, or one it cannot tell about.
func clearStaleSocket(ctx context.Context, path string, uid uint32) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	owner, known := fileOwner(info)
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link; it is not followed or replaced", path)
	case info.Mode()&os.ModeSocket == 0:
		return fmt.Errorf("%s exists and is not a socket; it is not replaced", path)
	case !known || owner != uid:
		return fmt.Errorf("%s is a socket this user does not own; it is not replaced", path)
	}
	probe, dialErr := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	switch {
	case dialErr == nil:
		_ = probe.Close()
		return fmt.Errorf("%s is already being served", path)
	case !errors.Is(dialErr, syscall.ECONNREFUSED):
		// Anything but a refusal might be a server that is busy or starting. A
		// socket is removed only when that is known not to be so.
		return fmt.Errorf("%s may be served by another process; it is not replaced: %w", path, dialErr)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove the stale socket %s: %w", path, err)
	}
	return nil
}

// acquireSocketLockWithHandoff acquires the sibling lockfile for path. When
// the lock is held (EWOULDBLOCK/EAGAIN), it probes path to distinguish a live
// listening daemon from an exiting daemon whose listener is already closed:
//   - If path accepts a connection, it fails immediately with the lock-held error.
//   - If path refuses connections (ECONNREFUSED) or does not exist (ENOENT), it
//     retries acquireSocketLock on socketLockPollInterval until the lock is
//     acquired, socketLockWait elapses, or ctx cancels.
func acquireSocketLockWithHandoff(ctx context.Context, path string, uid uint32) (*socketLock, error) {
	lock, err := acquireSocketLock(path, uid)
	if err == nil || !errors.Is(err, errSocketLockHeld) {
		return lock, err
	}
	if socketLockWait <= 0 {
		return nil, err
	}

	deadline := time.Now().Add(socketLockWait)
	poll := socketLockPollInterval
	if poll <= 0 {
		poll = 25 * time.Millisecond
	}

	for {
		if !socketListenerAbsent(ctx, path, time.Until(deadline)) {
			return nil, err
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, err
		}
		wait := min(poll, remaining)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, err
		case <-timer.C:
		}

		lock, err = acquireSocketLock(path, uid)
		if err == nil || !errors.Is(err, errSocketLockHeld) {
			return lock, err
		}
	}
}

// socketListenerAbsent probes path to check whether no active daemon is
// accepting connections on the Unix socket. It returns true only when dialing
// reports ECONNREFUSED or ENOENT/fs.ErrNotExist.
func socketListenerAbsent(ctx context.Context, path string, maxWait time.Duration) bool {
	if maxWait <= 0 || ctx.Err() != nil {
		return false
	}
	probe, dialErr := (&net.Dialer{Timeout: min(time.Second, maxWait)}).DialContext(ctx, "unix", path)
	if dialErr == nil {
		_ = probe.Close()
		return false
	}
	return errors.Is(dialErr, syscall.ECONNREFUSED) ||
		errors.Is(dialErr, syscall.ENOENT) ||
		errors.Is(dialErr, fs.ErrNotExist)
}

// Path is the socket's path as bound.
func (s *SocketServer) Path() string { return s.path }

// OwnerID is the server's identity, in the form a managed claim records.
func (s *SocketServer) OwnerID() string { return s.owner }

// Status implements ServerControl for a controlling connection.
func (s *SocketServer) Status(ctx context.Context) ServeStatusResult { return s.status(ctx, true) }

// State implements ServerControl for a controlling connection.
func (s *SocketServer) State(ctx context.Context) ServeStateResult { return s.state(ctx, true) }

func (s *SocketServer) status(ctx context.Context, controller bool) ServeStatusResult {
	s.mu.Lock()
	hasCtrl := s.ctrl != nil
	state := ControllerStateNone
	if s.ctrl != nil {
		if s.ctrl.draining {
			state = ControllerStateDraining
		} else {
			state = ControllerStateActive
		}
	}
	waiting := len(s.queue)
	s.mu.Unlock()
	scheds, approvals := s.cfg.Scheduler.StatusSnapshot(ctx)
	return ServeStatusResult{
		Protocol:          ProtocolVersion,
		OwnerID:           s.owner,
		ProcessID:         s.pid,
		Controller:        controller,
		HasController:     hasCtrl,
		ControllerState:   state,
		WaitingClients:    waiting,
		Jobs:              s.cfg.Managed.Jobs(),
		ArmedFollows:      s.cfg.Managed.ArmedFollows(),
		BlockedCheckouts:  s.cfg.Managed.BlockedCheckouts(),
		ScheduledSessions: scheds,
		PendingApprovals:  approvals,
		IdleExitMS:        s.cfg.IdleExit.Milliseconds(),
	}
}

func (s *SocketServer) state(ctx context.Context, controller bool) ServeStateResult {
	now := time.Now()
	st := s.status(ctx, controller)
	var steward *HostResourceSteward
	if s.server != nil && s.server.resourceSteward != nil {
		steward = s.server.resourceSteward
	} else if s.cfg.Managed != nil {
		steward = s.cfg.Managed.ResourceSteward()
	}
	var hostRes HostResourceStatusResult
	if steward != nil {
		hostRes = steward.Status()
	}
	forgeSt, forgeEnabled := steward.ForgeStatusSnapshot(now)
	forge := ServeForgeState{
		Enabled:        forgeEnabled,
		Available:      forgeSt.Available,
		Tier:           forgeSt.Tier,
		Reason:         forgeSt.Reason,
		FetchedAt:      wireTime(forgeSt.FetchedAt),
		UpdatedAt:      wireTime(forgeSt.UpdatedAt),
		StaleOrMissing: forgeSt.StaleOrMissing,
		SchemaError:    forgeSt.SchemaError,
		SlotsInForce:   maps.Clone(forgeSt.SlotsInForce),
		QueueDepth:     forgeSt.QueueDepth,
		Running:        forgeSt.Running,
	}
	return ServeStateResult{
		SchemaVersion:     ServeStateSchemaVersion,
		Protocol:          st.Protocol,
		CapturedAtUnixMS:  now.UTC().UnixMilli(),
		OwnerID:           st.OwnerID,
		ProcessID:         st.ProcessID,
		Controller:        st.Controller,
		HasController:     st.HasController,
		ControllerState:   st.ControllerState,
		WaitingClients:    st.WaitingClients,
		IdleExitMS:        st.IdleExitMS,
		HostResources:     hostRes,
		Forge:             forge,
		Jobs:              st.Jobs,
		ArmedFollows:      st.ArmedFollows,
		BlockedCheckouts:  st.BlockedCheckouts,
		ScheduledSessions: st.ScheduledSessions,
		PendingApprovals:  st.PendingApprovals,
		LivePrompts:       s.cfg.Managed.LivePrompts(),
	}
}

// StopAll implements ServerControl.
func (s *SocketServer) StopAll(ctx context.Context, wait time.Duration) ServeStopAllResult {
	stopped, pending := s.cfg.Managed.StopAll(ctx, wait)
	if s.cfg.Scheduler != nil {
		sStopped, sPending := s.cfg.Scheduler.StopAll(ctx, wait)
		stopped = append(stopped, sStopped...)
		pending = append(pending, sPending...)
	}
	return ServeStopAllResult{Stopped: stopped, Pending: pending}
}

func (s *SocketServer) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.cfg.Log, "manvi serve: "+format+"\n", args...)
}

// Serve accepts clients until ctx ends, the idle period passes, or the listener
// fails, then closes the socket and removes its file. Managed jobs are not
// touched: the caller owns the runner and closes it.
func (s *SocketServer) Serve(ctx context.Context) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	acceptErr := make(chan error, 1)
	go func() { acceptErr <- s.acceptLoop(ctx) }()
	go s.watchIdle(ctx, stop)
	var err error
	select {
	case <-ctx.Done():
	case err = <-acceptErr:
		stop(err)
	}
	shutdownErr := s.shutdown()
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errIdleExit):
		s.logf("exiting: %v", cause)
	case err != nil:
		s.logf("exiting: %v", err)
	}
	return errors.Join(err, shutdownErr)
}

// Close closes the listener, unlinks the socket if it is still this server's
// file, and releases the sibling lockfile. It is safe to call more than once
// and is intended for callers that obtained a server from ListenSocket without
// running Serve.
func (s *SocketServer) Close() error {
	var closeErr error
	if s.listener != nil {
		if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErr = errors.Join(closeErr, err)
		}
	}
	return errors.Join(closeErr, s.cleanup())
}

func (s *SocketServer) backgroundActivity(ctx context.Context) int {
	if s.cfg.BackgroundActivity != nil {
		return s.cfg.BackgroundActivity() + s.cfg.Scheduler.ActiveCount(ctx)
	}
	return s.cfg.Managed.ActiveCount() + s.cfg.Scheduler.ActiveCount(ctx)
}

func (s *SocketServer) acceptLoop(ctx context.Context) error {
	failures := 0
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			// The listener is closed by shutdown, which is how this loop is told to
			// stop; any other failure is retried a bounded number of times.
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			if failures++; failures > 50 {
				return fmt.Errorf("accept on %s: %w", s.path, err)
			}
			select {
			case <-time.After(time.Duration(failures) * 20 * time.Millisecond):
				continue
			case <-ctx.Done():
				return nil
			}
		}
		failures = 0
		if isPeerAlreadyClosed(conn) {
			_ = conn.Close()
			continue
		}
		s.mu.Lock()
		if s.closing || len(s.conns) >= maxSocketConns {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.connSeq++
		s.lastActivity = time.Now()
		s.wg.Add(1)
		s.mu.Unlock()
		go s.handle(ctx, conn)
	}
}

// watchIdle ends the server once there has been no client and no active
// background work for IdleExit. Any client connection (including one that
// finishes between poll ticks) or active background work resets the clock.
func (s *SocketServer) watchIdle(ctx context.Context, stop context.CancelCauseFunc) {
	tick := min(max(s.cfg.IdleExit/4, 5*time.Millisecond), time.Second)
	if idlePollInterval > 0 {
		tick = idlePollInterval
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var idleSince time.Time
	var seenSeq uint64
	var seenActivity time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// Background work is counted before the lock: new work is started by a
		// client, which holds a connection or advances connSeq/lastActivity.
		active := s.backgroundActivity(ctx)
		s.mu.Lock()
		now := time.Now()
		idle := len(s.conns) == 0 && active == 0
		advanced := s.connSeq != seenSeq || !s.lastActivity.Equal(seenActivity)
		if advanced {
			seenSeq = s.connSeq
			seenActivity = s.lastActivity
		}
		switch {
		case !idle:
			idleSince = time.Time{}
		case advanced:
			if !seenActivity.IsZero() {
				idleSince = seenActivity
			} else {
				idleSince = now
			}
		case idleSince.IsZero():
			idleSince = now
		}
		due := idle && !advanced && !idleSince.IsZero() && now.Sub(idleSince) >= s.cfg.IdleExit
		if due {
			// Under the same lock as the check, so a client that arrives after it
			// is refused rather than accepted into a server that is leaving.
			s.closing = true
		}
		s.mu.Unlock()
		if due {
			stop(errIdleExit)
			return
		}
	}
}

// shutdown stops accepting, ends every connection, runs OnShutdown, and then
// removes the socket file and releases the sibling lockfile.
func (s *SocketServer) shutdown() error {
	s.mu.Lock()
	s.closing = true
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	ctrl := s.ctrl
	s.mu.Unlock()
	_ = s.listener.Close()
	if ctrl != nil {
		ctrl.cancel()
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
	finished := make(chan struct{})
	go func() { s.wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(shutdownWait):
		s.logf("%d connection handlers had not finished after %s; leaving them to the process exit", len(conns), shutdownWait)
	}
	var shutdownErr error
	if s.cfg.OnShutdown != nil {
		shutdownErr = s.cfg.OnShutdown()
	}
	_ = s.cleanup()
	return shutdownErr
}

// cleanup unlinks the socket file (if it is still the one this server bound)
// and releases the sibling lockfile.
func (s *SocketServer) cleanup() error {
	var releaseErr error
	s.cleanupOnce.Do(func() {
		// Only the file this server made: a successor may already be bound at the path.
		if s.made != nil {
			if info, err := os.Lstat(s.path); err == nil && os.SameFile(info, s.made) {
				_ = os.Remove(s.path)
			}
		}
		releaseErr = s.lock.Release()
	})
	return releaseErr
}

// handle serves one accepted connection from its first byte to its last.
func (s *SocketServer) handle(ctx context.Context, conn *net.UnixConn) {
	defer s.wg.Done()
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.connSeq++
		s.lastActivity = time.Now()
		s.mu.Unlock()
	}()
	uid, err := s.cfg.peer(conn)
	if err != nil {
		s.logf("refused a connection whose peer could not be identified: %v", err)
		return
	}
	if uid != s.uid {
		s.logf("refused a connection from uid %d", uid)
		return
	}
	reader := bufio.NewReaderSize(conn, 64<<10)
	ctrl, w := s.claimOrEnqueue(ctx, conn)
	var stream io.Reader = reader
	if ctrl == nil {
		if w == nil {
			return
		}
		ctrl, stream = s.serveWaiting(ctx, w, reader)
		if ctrl == nil {
			return
		}
	}
	s.control(ctx, ctrl, stream)
}

// claimOrEnqueue atomically makes conn the controller when the slot is free
// and no waiters are ahead of it, or appends conn to the FIFO handover queue.
func (s *SocketServer) claimOrEnqueue(ctx context.Context, conn *net.UnixConn) (*controller, *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, nil
	}
	if s.ctrl == nil && len(s.queue) == 0 {
		return s.claimLocked(ctx, conn), nil
	}
	w := &waiter{
		conn:     conn,
		promoted: make(chan struct{}),
	}
	s.queue = append(s.queue, w)
	return nil, w
}

func (s *SocketServer) claimLocked(ctx context.Context, conn net.Conn) *controller {
	cctx, cancel := context.WithCancel(ctx)
	c := &controller{conn: conn, ctx: cctx, cancel: cancel, done: make(chan struct{})}
	s.ctrl = c
	return c
}

func (s *SocketServer) removeWaiterLocked(w *waiter) {
	for i, queued := range s.queue {
		if queued == w {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return
		}
	}
}

func (s *SocketServer) moveWaiterToFrontLocked(w *waiter) {
	for i, queued := range s.queue {
		if queued == w {
			if i == 0 {
				return
			}
			copy(s.queue[1:i+1], s.queue[0:i])
			s.queue[0] = w
			return
		}
	}
	s.queue = append([]*waiter{w}, s.queue...)
}

// promoteNextLocked hands the free controller slot to the head of the FIFO
// queue and wakes its waiting read loop. Caller holds s.mu.
func (s *SocketServer) promoteNextLocked(ctx context.Context) {
	if s.closing || s.ctrl != nil || len(s.queue) == 0 {
		return
	}
	w := s.queue[0]
	s.queue = s.queue[1:]
	c := s.claimLocked(ctx, w.conn)
	w.ctrl = c
	_ = w.conn.SetReadDeadline(time.Unix(1, 0))
	close(w.promoted)
}

func (s *SocketServer) releaseController(ctx context.Context, c *controller) {
	c.cancel()
	s.mu.Lock()
	if s.ctrl == c {
		s.ctrl = nil
		s.promoteNextLocked(ctx)
	}
	s.mu.Unlock()
	close(c.done)
}

func (s *SocketServer) dequeueOrClaim(w *waiter) *controller {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.ctrl != nil {
		return w.ctrl
	}
	s.removeWaiterLocked(w)
	return nil
}

func (s *SocketServer) promotedCtrl(w *waiter) *controller {
	s.mu.Lock()
	defer s.mu.Unlock()
	return w.ctrl
}

// control serves the controlling client until it is gone, then frees the slot
// and promotes the next queued waiter. The slot is freed only after Attach has
// returned, which is after every request the client left in flight has been
// answered or cancelled.
func (s *SocketServer) control(ctx context.Context, c *controller, reader io.Reader) {
	// Clear any waiting or promotion-wakeup deadline before attaching.
	_ = c.conn.SetReadDeadline(time.Time{})
	var grace *time.Timer
	var mu sync.Mutex
	// aborted is set once the response stream has failed and the connection has
	// been closed, so the read side ending as a result does not start a grace
	// period for a client that is already gone.
	var aborted atomic.Bool
	// Read here, not where the stream ends: that is a goroutine Attach does not
	// wait for, and the knob is a variable only so that a test can shorten it.
	wait := disconnectGrace
	watched := &endWatch{r: reader, onEnd: func() {
		// The stream is over, so the requests still running have nobody to
		// answer unless the peer only half-closed. Mark the controller draining
		// and give it the grace before cancelling.
		s.mu.Lock()
		if s.ctrl == c {
			c.draining = true
			if !c.takeoverDraining {
				c.disconnectDraining = true
			}
		}
		s.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		if aborted.Load() {
			return
		}
		grace = time.AfterFunc(wait, c.cancel)
	}}
	// A response stream that fails evicts the controller now: the connection is
	// closed, so the exclusive slot is freed when Attach returns rather than
	// after a client that cannot read it finishes timing out.
	abort := func() {
		aborted.Store(true)
		mu.Lock()
		if grace != nil {
			grace.Stop()
		}
		mu.Unlock()
		_ = c.conn.Close()
	}
	if err := s.server.attach(c.ctx, watched, stallWriter{c.conn}, abort); err != nil && c.ctx.Err() == nil {
		s.logf("the controlling client's stream failed: %v", err)
	}
	mu.Lock()
	if grace != nil {
		grace.Stop()
	}
	mu.Unlock()
	s.releaseController(ctx, c)
}

// serveWaiting answers a connection that is queued for handover. It returns
// the promoted controller and the reader (with any buffered line replayed)
// once the connection becomes the controller via FIFO promotion or
// serve.takeover, or (nil, nil) when the connection is to be closed.
func (s *SocketServer) serveWaiting(ctx context.Context, w *waiter, reader *bufio.Reader) (promoted *controller, stream io.Reader) {
	defer func() {
		if promoted != nil {
			return
		}
		if c := s.dequeueOrClaim(w); c != nil {
			s.releaseController(ctx, c)
		}
	}()
	conn := w.conn
	for {
		s.mu.Lock()
		if w.ctrl != nil {
			c := w.ctrl
			s.mu.Unlock()
			_ = conn.SetReadDeadline(time.Time{})
			return c, reader
		}
		if err := conn.SetReadDeadline(time.Now().Add(waitingIdle)); err != nil {
			s.mu.Unlock()
			return nil, nil
		}
		s.mu.Unlock()

		line, partial, err := readWaitingLine(reader, maxWaitingLine)
		if err != nil {
			if c := s.promotedCtrl(w); c != nil {
				// Promotion interrupted our read via a past deadline. Clear the
				// deadline and replay any partial bytes into Server.Attach.
				if ctx.Err() != nil {
					return nil, nil
				}
				if conn.SetReadDeadline(time.Time{}) != nil {
					return nil, nil
				}
				if len(partial) > 0 {
					return c, io.MultiReader(bytes.NewReader(partial), reader)
				}
				return c, reader
			}
			if oversized := (errLineTooLarge{}); errors.As(err, &oversized) && ctx.Err() == nil {
				// The line was drained to its boundary; refuse it and keep
				// waiting, as the controlling connection does.
				if conn.SetReadDeadline(time.Time{}) == nil && s.reply(conn, Response{
					ID: recoverID(oversized.head),
					Error: &Error{
						Code:    ErrTooLarge,
						Message: fmt.Sprintf("request line exceeds %d bytes", maxWaitingLine),
					},
				}) {
					continue
				}
			}
			return nil, nil
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		// Cleared before anything is answered, so a connection that becomes the
		// controller is not left with the waiting connection's idle deadline.
		if conn.SetReadDeadline(time.Time{}) != nil {
			return nil, nil
		}
		// If we were promoted while reading this line, hand the line directly
		// to Server.Attach so the first request succeeds without E_CONTROLLER_BUSY.
		if c := s.promotedCtrl(w); c != nil {
			return c, replayLine(line, reader)
		}
		if len(line) == 0 {
			continue
		}
		frame, frameErr := decodeWireFrame(line)
		if frameErr != nil || frame.ID == "" {
			if !s.reply(conn, Response{Error: badRequest("a waiting connection sends one request per line with an id")}) {
				return nil, nil
			}
			continue
		}
		req := Request{ID: frame.ID, Op: frame.Op, Params: frame.Params}
		switch req.Op {
		case OpServeStatus:
			if len(req.Params) > 0 {
				if err := validateWireParamsStructure(req.Params, false); err != nil {
					if !s.reply(conn, Response{ID: req.ID, Error: badRequest("%s params: %v", req.Op, err)}) {
						return nil, nil
					}
					continue
				}
			}
			if !s.replyResult(conn, req.ID, s.status(ctx, false)) {
				return nil, nil
			}
		case OpServeState:
			if len(req.Params) > 0 {
				if err := validateWireParamsStructure(req.Params, false); err != nil {
					if !s.reply(conn, Response{ID: req.ID, Error: badRequest("%s params: %v", req.Op, err)}) {
						return nil, nil
					}
					continue
				}
			}
			if !s.replyResult(conn, req.ID, s.state(ctx, false)) {
				return nil, nil
			}
		case OpSessionScheduleList:
			if s.cfg.Scheduler == nil {
				if !s.reply(conn, Response{ID: req.ID, Error: schedulesNotOffered()}) {
					return nil, nil
				}
				continue
			}
			var p SessionScheduleListParams
			if len(req.Params) > 0 {
				if err := decodeParams(req.Params, req.Op, &p); err != nil {
					if !s.reply(conn, Response{ID: req.ID, Error: err}) {
						return nil, nil
					}
					continue
				}
			}
			scheds, e := s.cfg.Scheduler.List(ctx, p)
			if e != nil {
				if !s.reply(conn, Response{ID: req.ID, Error: e}) {
					return nil, nil
				}
				continue
			}
			if !s.replyResult(conn, req.ID, SessionScheduleListResult{Schedules: scheds}) {
				return nil, nil
			}
		case OpSessionApprovalsList:
			if s.cfg.Scheduler == nil {
				if !s.reply(conn, Response{ID: req.ID, Error: schedulesNotOffered()}) {
					return nil, nil
				}
				continue
			}
			var p SessionApprovalsListParams
			if len(req.Params) > 0 {
				if err := decodeParams(req.Params, req.Op, &p); err != nil {
					if !s.reply(conn, Response{ID: req.ID, Error: err}) {
						return nil, nil
					}
					continue
				}
			}
			if !s.replyResult(conn, req.ID, SessionApprovalsListResult{Approvals: s.cfg.Scheduler.ListApprovals(p.SessionID)}) {
				return nil, nil
			}
		case OpServeTakeover:
			if len(req.Params) > 0 {
				if err := validateWireParamsStructure(req.Params, false); err != nil {
					if !s.reply(conn, Response{ID: req.ID, Error: badRequest("%s params: %v", req.Op, err)}) {
						return nil, nil
					}
					continue
				}
			}
			c, tookOver, e := s.takeover(ctx, w)
			if e != nil {
				if !s.reply(conn, Response{ID: req.ID, Error: e}) {
					return nil, nil
				}
				continue
			}
			if !s.replyResult(conn, req.ID, ServeTakeoverResult{Controller: true, TookOver: tookOver}) {
				return nil, nil
			}
			return c, reader
		default:
			// If the previous controller is draining from a disconnect and this
			// connection is next in line, hold the first request briefly until
			// draining completes so a reconnecting host does not need to poll.
			if c, ok := s.waitForDisconnectDrain(ctx, w); ok {
				return c, replayLine(line, reader)
			}
			if !s.reply(conn, Response{ID: req.ID, Error: &Error{
				Code:      ErrControllerBusy,
				Retryable: true,
				Message: "another client controls this server: reconnect when it has gone, or send " + OpServeTakeover +
					" to replace it; " + OpServeStatus + " says who and what is running",
			}}) {
				return nil, nil
			}
		}
	}
}

func replayLine(line []byte, r io.Reader) io.Reader {
	buf := make([]byte, len(line)+1)
	copy(buf, line)
	buf[len(line)] = '\n'
	return io.MultiReader(bytes.NewReader(buf), r)
}

func (s *SocketServer) waitForDisconnectDrain(ctx context.Context, w *waiter) (*controller, bool) {
	s.mu.Lock()
	if w.ctrl != nil {
		c := w.ctrl
		s.mu.Unlock()
		return c, true
	}
	shouldWait := s.ctrl != nil && s.ctrl.disconnectDraining && len(s.queue) > 0 && s.queue[0] == w
	s.mu.Unlock()
	if !shouldWait {
		return nil, false
	}
	timer := time.NewTimer(disconnectGrace + 500*time.Millisecond)
	defer timer.Stop()
	select {
	case <-w.promoted:
		if c := s.promotedCtrl(w); c != nil {
			return c, true
		}
		return nil, false
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

// takeover makes w the controller, replacing the current one. The previous
// controller is marked draining, cancelled, and closed first, and w is placed
// at the front of the handover queue. If draining does not finish within
// takeoverWait, takeover returns an explicit draining error while preserving
// w's priority at the front of the queue.
func (s *SocketServer) takeover(ctx context.Context, w *waiter) (*controller, bool, *Error) {
	s.mu.Lock()
	if w.ctrl != nil {
		c := w.ctrl
		s.mu.Unlock()
		return c, false, nil
	}
	if s.closing {
		s.mu.Unlock()
		return nil, false, &Error{Code: ErrControllerBusy, Message: "the server is shutting down", Retryable: false}
	}
	old := s.ctrl
	if old == nil {
		s.removeWaiterLocked(w)
		c := s.claimLocked(ctx, w.conn)
		w.ctrl = c
		close(w.promoted)
		s.mu.Unlock()
		return c, false, nil
	}
	old.draining = true
	old.takeoverDraining = true
	old.disconnectDraining = false
	s.moveWaiterToFrontLocked(w)
	s.mu.Unlock()

	old.cancel()
	_ = old.conn.Close()

	timer := time.NewTimer(takeoverWait)
	defer timer.Stop()
	select {
	case <-w.promoted:
		if c := s.promotedCtrl(w); c != nil {
			s.logf("a new client took over from the controlling client")
			return c, true, nil
		}
		return nil, false, s.lostHandoverError()
	case <-old.done:
		// promoteNextLocked runs before close(old.done), so w.ctrl is already
		// populated if this caller won the handover.
		if c := s.promotedCtrl(w); c != nil {
			s.logf("a new client took over from the controlling client")
			return c, true, nil
		}
		return nil, false, s.lostHandoverError()
	case <-timer.C:
		return nil, false, &Error{
			Code:      ErrControllerBusy,
			Retryable: true,
			Message:   fmt.Sprintf("the previous controlling client was closed and is still draining after %s; you remain queued with priority for handover", takeoverWait),
		}
	case <-ctx.Done():
		return nil, false, &Error{Code: ErrControllerBusy, Message: "the server is shutting down"}
	}
}

// lostHandoverError explains a takeover that ended without promoting its
// caller: a server that is closing will never hand over, so retrying cannot
// help; otherwise another client took the slot first and a retry may win.
func (s *SocketServer) lostHandoverError() *Error {
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return &Error{Code: ErrControllerBusy, Message: "the server is shutting down", Retryable: false}
	}
	return &Error{Code: ErrControllerBusy, Retryable: true, Message: "another client took the slot first"}
}

// readWaitingLine reads one newline-terminated line up to max bytes. If reading
// fails after partial bytes were already consumed from r (for example because
// promotion set a past read deadline), those bytes are returned in partial so
// the promoted connection can replay them into Server.Attach.
func readWaitingLine(r *bufio.Reader, max int) (line, partial []byte, err error) {
	var buf []byte
	for {
		chunk, readErr := r.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			if errors.Is(readErr, bufio.ErrBufferFull) {
				_ = discardTo(r, '\n')
			}
			head := append(append([]byte(nil), buf...), chunk...)
			if len(head) > idHeadBytes {
				head = head[:idHeadBytes]
			}
			return nil, nil, errLineTooLarge{max: max, head: head}
		}
		buf = append(buf, chunk...)
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if readErr != nil {
			if readErr == io.EOF && len(buf) > 0 {
				return trimNewline(buf), nil, nil
			}
			return nil, buf, readErr
		}
		return trimNewline(buf), nil, nil
	}
}

func (s *SocketServer) reply(conn net.Conn, resp Response) bool {
	encoded, err := json.Marshal(resp)
	if err != nil {
		return false
	}
	_, err = stallWriter{conn}.Write(append(encoded, '\n'))
	return err == nil
}

func (s *SocketServer) replyResult(conn net.Conn, id string, result any) bool {
	encoded, err := json.Marshal(result)
	if err != nil {
		// The reason stays in the log: the wire message names the defect without
		// carrying whatever the encoder quoted from the value (server.go does
		// the same for a lane's result).
		s.logf("encoding the answer to %s: %v", id, err)
		return s.reply(conn, Response{ID: id, Error: &Error{
			Code:    ErrInternal,
			Message: "the harness failed to encode the response; this is a defect in manvi, not in the request",
		}})
	}
	return s.reply(conn, Response{ID: id, OK: true, Result: encoded})
}

// endWatch tells its owner when the stream under it has ended or failed.
type endWatch struct {
	r     io.Reader
	once  sync.Once
	onEnd func()
}

func (e *endWatch) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil {
		e.once.Do(e.onEnd)
	}
	return n, err
}

// stallWriter writes to a client with a deadline on every write, so one that has
// stopped reading ends the connection instead of holding it.
type stallWriter struct{ conn net.Conn }

// A failed write closes the connection: the peer missed part of a line, so
// nothing further written to it could be told apart from a corrupt stream, and
// a client that stalled past the deadline is not coming back.
func (w stallWriter) Write(p []byte) (int, error) {
	if err := w.conn.SetWriteDeadline(time.Now().Add(socketWriteStall)); err != nil {
		_ = w.conn.Close()
		return 0, err
	}
	n, err := w.conn.Write(p)
	if err != nil {
		_ = w.conn.Close()
	}
	return n, err
}
