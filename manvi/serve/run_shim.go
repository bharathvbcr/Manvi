package serve

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// ErrShimUnsupportedPlatform is returned when per-run supervisor shims are
// requested on a platform that lacks kernel peer-UID Unix socket checks or
// process start-time verification.
var ErrShimUnsupportedPlatform = errors.New("per-run supervisor shims are not supported on this platform: kernel peer-UID Unix sockets and process_start identity checks are required")

const (
	defaultShimBufferEvents  = 1024
	defaultShimBufferBytes   = 4 << 20 // 4 MiB hard cap during daemon downtime
	defaultShimExitRetention = 5 * time.Minute
	shimMaxLineBytes         = 4 << 20
	shimDefaultNextWaitMS    = 250
)

// checkShimPlatformSupportWith evaluates platform readiness from explicit
// capability inputs so unsupported-platform fail-closed behavior is directly
// testable on Linux and macOS.
func checkShimPlatformSupportWith(unixSupported, peerSupported bool, procStartErr error) error {
	if !unixSupported || !peerSupported {
		return ErrShimUnsupportedPlatform
	}
	if errors.Is(procStartErr, codingagent.ErrProcessStartUnsupported) {
		return fmt.Errorf("%w: %v", ErrShimUnsupportedPlatform, procStartErr)
	}
	return nil
}

// CheckShimPlatformSupport verifies that this OS supports kernel peer-UID Unix
// domain sockets and process_start liveness verification.
func CheckShimPlatformSupport() error {
	_, err := codingagent.ProcessStart(os.Getpid())
	return checkShimPlatformSupportWith(shimUnixSupported, peerCredSupported, err)
}

// ShimLaunchConfig is passed on stdin (one JSON line) to `manvi _run-shim`.
type ShimLaunchConfig struct {
	RunID           string              `json:"run_id"`
	OwnerID         string              `json:"owner_id"`
	SessionID       string              `json:"session_id"`
	SocketPath      string              `json:"socket_path"`
	Options         codingagent.Options `json:"options"`
	BufferMaxEvents int                 `json:"buffer_max_events,omitempty"`
	BufferMaxBytes  int                 `json:"buffer_max_bytes,omitempty"`
	ExitRetentionMS int64               `json:"exit_retention_ms,omitempty"`
}

// ShimReady is written as one JSON line to stdout by `manvi _run-shim` once
// the provider process has started and the Unix socket is bound and secured.
type ShimReady struct {
	OK            bool   `json:"ok"`
	Error         string `json:"error,omitempty"`
	ShimPID       int    `json:"shim_pid,omitempty"`
	ShimStart     string `json:"shim_start,omitempty"`
	ProviderPID   int    `json:"provider_pid,omitempty"`
	ProviderStart string `json:"provider_start,omitempty"`
	SocketPath    string `json:"socket_path,omitempty"`
}

// ShimStatus is the live state snapshot returned by the shim `status` RPC so a
// restarted daemon can adopt an in-flight run without restarting the provider.
type ShimStatus struct {
	RunID         string                `json:"run_id"`
	OwnerID       string                `json:"owner_id"`
	SessionID     string                `json:"session_id"`
	ShimPID       int                   `json:"shim_pid"`
	ShimStart     string                `json:"shim_start"`
	ProviderPID   int                   `json:"provider_pid"`
	ProviderStart string                `json:"provider_start"`
	Initialized   bool                  `json:"initialized"`
	Effective     codingagent.Effective `json:"effective"`
	TurnStarted   bool                  `json:"turn_started"`
	LastSeq       uint64                `json:"last_seq"`
	DroppedEvents uint64                `json:"dropped_events"`
	Exited        bool                  `json:"exited"`
	Exit          codingagent.Exit      `json:"exit"`
	CloseErr      string                `json:"close_err,omitempty"`
}

type shimBufferedEvent struct {
	Seq   uint64             `json:"seq"`
	Event *codingagent.Event `json:"event,omitempty"`
	Err   string             `json:"err,omitempty"`
	EOF   bool               `json:"eof,omitempty"`
	size  int
}

type shimRequest struct {
	ID       uint64                `json:"id"`
	Op       string                `json:"op"`
	Text     string                `json:"text,omitempty"`
	AfterSeq uint64                `json:"after_seq,omitempty"`
	WaitMS   int64                 `json:"wait_ms,omitempty"`
	Request  *codingagent.Request  `json:"request,omitempty"`
	Response *codingagent.Response `json:"response,omitempty"`
}

type shimResponse struct {
	ID        uint64                 `json:"id"`
	OK        bool                   `json:"ok"`
	Error     string                 `json:"error,omitempty"`
	ErrKind   string                 `json:"err_kind,omitempty"`
	Status    *ShimStatus            `json:"status,omitempty"`
	Effective *codingagent.Effective `json:"effective,omitempty"`
	Event     *shimBufferedEvent     `json:"event,omitempty"`
	Exit      *codingagent.Exit      `json:"exit,omitempty"`
}

// detachableSession is implemented by shim-backed sessions so ManagedRunner can
// detach cleanly on SIGTERM/SIGINT upgrades without terminating the provider.
type detachableSession interface {
	Detach() error
	ShimStatus(ctx context.Context) (ShimStatus, error)
	LastSeq() uint64
	SocketPath() string
	ShimPID() int
	ShimStart() string
	ProviderStart() string
}

// ShimServer hosts one ManagedSession inside a per-run supervisor shim process
// and serves peer-UID-authenticated Unix socket clients across daemon restarts.
type ShimServer struct {
	cfg           ShimLaunchConfig
	session       ManagedSession
	listener      *net.UnixListener
	socketPath    string
	made          os.FileInfo
	uid           uint32
	shimPID       int
	shimStart     string
	providerPID   int
	providerStart string
	maxEvents     int
	maxBytes      int
	exitRetention time.Duration
	peer          func(*net.UnixConn) (uint32, error)

	ctx    context.Context
	cancel context.CancelFunc

	mu            sync.Mutex
	initialized   bool
	effective     codingagent.Effective
	turnStarted   bool
	pumpStarted   bool
	buf           []shimBufferedEvent
	bufBytes      int
	lastSeq       uint64
	dropped       uint64
	notify        chan struct{}
	exited        bool
	exit          codingagent.Exit
	closeErr      string
	closeCalled   bool
	cleanupOnce   sync.Once
	shutdownTimer *time.Timer
}

// NewShimServer binds and secures the per-run Unix socket (mode 0700 dir, mode
// 0600 socket, no symlinks, peer-UID verified) for an already-started session.
func NewShimServer(ctx context.Context, cfg ShimLaunchConfig, session ManagedSession) (*ShimServer, error) {
	if err := CheckShimPlatformSupport(); err != nil {
		return nil, err
	}
	if session == nil {
		return nil, errors.New("shim server requires a managed session")
	}
	uid := uint32(os.Geteuid()) // #nosec G115 -- peerCredSupported platforms have no negative uid
	sockPath, err := checkedSocketPath(cfg.SocketPath, uid)
	if err != nil {
		return nil, err
	}
	if err := clearStaleSocket(ctx, sockPath, uid); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen shim socket %s: %w", sockPath, err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(sockPath, socketFileMode); err != nil {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("restrict shim socket %s: %w", sockPath, err)
	}
	info, err := os.Lstat(sockPath)
	if err != nil {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("inspect shim socket %s: %w", sockPath, err)
	}
	owner, ok := fileOwner(info)
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != socketFileMode || !ok || owner != uid {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("%s is not the 0600 socket this shim just bound", sockPath)
	}
	maxEvents := cfg.BufferMaxEvents
	if maxEvents <= 0 {
		maxEvents = defaultShimBufferEvents
	}
	maxBytes := cfg.BufferMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultShimBufferBytes
	}
	retention := defaultShimExitRetention
	if cfg.ExitRetentionMS > 0 {
		retention = time.Duration(cfg.ExitRetentionMS) * time.Millisecond
	}
	shimPID := os.Getpid()
	var shimStart string
	if st, serr := codingagent.ProcessStart(shimPID); serr == nil {
		shimStart = strconv.FormatInt(st, 10)
	}
	provPID := session.PID()
	var provStart string
	if provPID > 0 {
		if st, serr := codingagent.ProcessStart(provPID); serr == nil {
			provStart = strconv.FormatInt(st, 10)
		}
	}
	sctx, cancel := context.WithCancel(ctx)
	s := &ShimServer{
		cfg:           cfg,
		session:       session,
		listener:      listener,
		socketPath:    sockPath,
		made:          info,
		uid:           uid,
		shimPID:       shimPID,
		shimStart:     shimStart,
		providerPID:   provPID,
		providerStart: provStart,
		maxEvents:     maxEvents,
		maxBytes:      maxBytes,
		exitRetention: retention,
		peer:          peerUID,
		ctx:           sctx,
		cancel:        cancel,
		notify:        make(chan struct{}),
	}
	return s, nil
}

// Ready returns the startup announcement for this shim.
func (s *ShimServer) Ready() ShimReady {
	return ShimReady{
		OK:            true,
		ShimPID:       s.shimPID,
		ShimStart:     s.shimStart,
		ProviderPID:   s.providerPID,
		ProviderStart: s.providerStart,
		SocketPath:    s.socketPath,
	}
}

// Serve accepts peer-UID-authenticated connections until the shim is explicitly
// closed or its provider exits and the retention grace period elapses.
func (s *ShimServer) Serve() error {
	defer s.cleanup()
	go s.watchProviderDone()
	go func() {
		<-s.ctx.Done()
		_ = s.listener.Close()
	}()
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || s.ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handleConn(conn)
	}
}

// Close terminates the underlying provider session and stops the shim listener.
func (s *ShimServer) Close() (codingagent.Exit, error) {
	exit, err := s.closeSession()
	s.cancel()
	_ = s.listener.Close()
	s.cleanup()
	return exit, err
}

func (s *ShimServer) cleanup() {
	s.cleanupOnce.Do(func() {
		s.mu.Lock()
		if s.shutdownTimer != nil {
			s.shutdownTimer.Stop()
			s.shutdownTimer = nil
		}
		s.mu.Unlock()
		if s.made != nil {
			if info, err := os.Lstat(s.socketPath); err == nil && os.SameFile(info, s.made) {
				_ = os.Remove(s.socketPath)
			}
		}
	})
}

func (s *ShimServer) watchProviderDone() {
	done := s.session.Done()
	if done == nil {
		return
	}
	select {
	case <-done:
		// Provider exited on its own. Record exit status and keep the shim
		// socket open for exitRetention so a restarting daemon can replay
		// buffered events and read the exit receipt.
		s.mu.Lock()
		alreadyClosed := s.closeCalled
		s.mu.Unlock()
		if !alreadyClosed {
			_, _ = s.closeSession()
			s.mu.Lock()
			if s.shutdownTimer == nil {
				s.shutdownTimer = time.AfterFunc(s.exitRetention, func() {
					s.cancel()
				})
			}
			s.mu.Unlock()
		}
	case <-s.ctx.Done():
	}
}

func (s *ShimServer) closeSession() (codingagent.Exit, error) {
	s.mu.Lock()
	if s.closeCalled {
		exit := s.exit
		var err error
		if s.closeErr != "" {
			err = errors.New(s.closeErr)
		}
		s.mu.Unlock()
		return exit, err
	}
	s.closeCalled = true
	s.mu.Unlock()

	exit, err := s.session.Close()

	s.mu.Lock()
	s.exited = true
	s.exit = exit
	if err != nil {
		s.closeErr = err.Error()
	}
	ch := s.notify
	s.notify = make(chan struct{})
	s.mu.Unlock()
	close(ch)
	return exit, err
}

func (s *ShimServer) startPumpLocked() {
	if s.pumpStarted {
		return
	}
	s.pumpStarted = true
	go s.pump()
}

func (s *ShimServer) pump() {
	for {
		ev, err := s.session.Next(s.ctx)
		if err != nil {
			entry := shimBufferedEvent{EOF: errors.Is(err, io.EOF)}
			if !entry.EOF {
				entry.Err = err.Error()
			}
			entry.size = len(entry.Err) + 64
			s.appendEvent(entry)
			return
		}
		evCopy := ev
		encoded, _ := json.Marshal(evCopy)
		s.appendEvent(shimBufferedEvent{
			Event: &evCopy,
			size:  len(encoded) + 64,
		})
	}
}

func (s *ShimServer) appendEvent(ev shimBufferedEvent) {
	s.mu.Lock()
	s.lastSeq++
	ev.Seq = s.lastSeq
	s.buf = append(s.buf, ev)
	s.bufBytes += ev.size
	for len(s.buf) > s.maxEvents || (s.bufBytes > s.maxBytes && len(s.buf) > 1) {
		s.bufBytes -= s.buf[0].size
		s.buf = s.buf[1:]
		s.dropped++
	}
	ch := s.notify
	s.notify = make(chan struct{})
	s.mu.Unlock()
	close(ch)
}

func (s *ShimServer) statusSnapshot() ShimStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ShimStatus{
		RunID:         s.cfg.RunID,
		OwnerID:       s.cfg.OwnerID,
		SessionID:     s.cfg.SessionID,
		ShimPID:       s.shimPID,
		ShimStart:     s.shimStart,
		ProviderPID:   s.providerPID,
		ProviderStart: s.providerStart,
		Initialized:   s.initialized,
		Effective:     s.effective,
		TurnStarted:   s.turnStarted,
		LastSeq:       s.lastSeq,
		DroppedEvents: s.dropped,
		Exited:        s.exited,
		Exit:          s.exit,
		CloseErr:      s.closeErr,
	}
}

func (s *ShimServer) nextEvent(ctx context.Context, afterSeq uint64, wait time.Duration) (*shimBufferedEvent, bool) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		for i := range s.buf {
			if s.buf[i].Seq > afterSeq {
				ev := s.buf[i]
				s.mu.Unlock()
				return &ev, true
			}
		}
		if s.exited && len(s.buf) == 0 {
			s.mu.Unlock()
			return &shimBufferedEvent{Seq: afterSeq + 1, EOF: true}, true
		}
		ch := s.notify
		s.mu.Unlock()
		select {
		case <-ch:
		case <-deadline.C:
			return nil, false
		case <-ctx.Done():
			return nil, false
		case <-s.ctx.Done():
			return &shimBufferedEvent{Seq: afterSeq + 1, EOF: true}, true
		}
	}
}

func (s *ShimServer) handleConn(conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()
	uid, err := s.peer(conn)
	if err != nil || uid != s.uid {
		return
	}
	reader := bufio.NewReaderSize(conn, 64<<10)
	enc := json.NewEncoder(conn)
	for {
		line, err := readBoundedLine(reader, shimMaxLineBytes)
		if err != nil {
			// Client disconnected (daemon crashed or detached). Do NOT touch the provider!
			return
		}
		var req shimRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(shimResponse{ID: req.ID, OK: false, Error: err.Error()})
			return
		}
		resp, shouldExit := s.dispatch(req)
		if err := enc.Encode(resp); err != nil {
			return
		}
		if shouldExit {
			s.cancel()
			return
		}
	}
}

func (s *ShimServer) dispatch(req shimRequest) (shimResponse, bool) {
	resp := shimResponse{ID: req.ID, OK: true}
	switch req.Op {
	case "status":
		st := s.statusSnapshot()
		resp.Status = &st
		return resp, false
	case "initialize":
		s.mu.Lock()
		already := s.initialized
		eff := s.effective
		s.mu.Unlock()
		if already {
			resp.Effective = &eff
			return resp, false
		}
		if err := s.session.Initialize(s.ctx); err != nil {
			return shimErrorResp(req.ID, err), false
		}
		eff = s.session.Effective()
		s.mu.Lock()
		s.initialized = true
		s.effective = eff
		s.mu.Unlock()
		resp.Effective = &eff
		return resp, false
	case "start_turn":
		s.mu.Lock()
		started := s.turnStarted
		s.mu.Unlock()
		if started {
			return resp, false
		}
		if err := s.session.StartTurn(s.ctx, req.Text); err != nil {
			return shimErrorResp(req.ID, err), false
		}
		s.mu.Lock()
		s.turnStarted = true
		s.startPumpLocked()
		s.mu.Unlock()
		return resp, false
	case "continue_turn":
		if err := s.session.ContinueTurn(s.ctx, req.Text); err != nil {
			return shimErrorResp(req.ID, err), false
		}
		return resp, false
	case "validate_response":
		if req.Request == nil || req.Response == nil {
			return shimResponse{ID: req.ID, OK: false, Error: "validate_response requires request and response"}, false
		}
		if err := s.session.ValidateResponse(*req.Request, *req.Response); err != nil {
			return shimErrorResp(req.ID, err), false
		}
		return resp, false
	case "respond":
		if req.Request == nil || req.Response == nil {
			return shimResponse{ID: req.ID, OK: false, Error: "respond requires request and response"}, false
		}
		if err := s.session.Respond(s.ctx, *req.Request, *req.Response); err != nil {
			return shimErrorResp(req.ID, err), false
		}
		return resp, false
	case "next":
		wait := time.Duration(req.WaitMS) * time.Millisecond
		if wait <= 0 || wait > 2*time.Second {
			wait = shimDefaultNextWaitMS * time.Millisecond
		}
		ev, ok := s.nextEvent(s.ctx, req.AfterSeq, wait)
		if ok {
			resp.Event = ev
		}
		return resp, false
	case "close":
		exit, err := s.closeSession()
		resp.Exit = &exit
		if err != nil {
			resp.OK = false
			resp.Error = err.Error()
		}
		return resp, true
	default:
		return shimResponse{ID: req.ID, OK: false, Error: fmt.Sprintf("unknown shim op %q", req.Op)}, false
	}
}

func shimErrorResp(id uint64, err error) shimResponse {
	resp := shimResponse{ID: id, OK: false, Error: err.Error()}
	switch {
	case errors.Is(err, io.EOF):
		resp.ErrKind = "eof"
	case errors.Is(err, codingagent.ErrContinueUnsupported):
		resp.ErrKind = "continue_unsupported"
	case codingagent.ContinueRefused(err):
		resp.ErrKind = "continue_refused"
	case errors.Is(err, codingagent.ErrCallbackWithdrawn):
		resp.ErrKind = "callback_withdrawn"
	case errors.Is(err, context.Canceled):
		resp.ErrKind = "canceled"
	}
	return resp
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		out = append(out, frag...)
		if len(out) > limit {
			return nil, fmt.Errorf("shim frame exceeds %d bytes", limit)
		}
		if !isPrefix {
			return out, nil
		}
	}
}

// ShimClient connects to a per-run ShimServer over its Unix socket and
// implements ManagedSession + detachableSession.
type ShimClient struct {
	socketPath    string
	shimPID       int
	shimStart     string
	providerPID   int
	providerStart string

	ctrlMu   sync.Mutex
	ctrlConn *net.UnixConn
	ctrlRd   *bufio.Reader
	ctrlEnc  *json.Encoder

	nextMu   sync.Mutex
	nextConn *net.UnixConn
	nextRd   *bufio.Reader
	nextEnc  *json.Encoder

	reqSeq    atomic.Uint64
	lastSeq   atomic.Uint64
	detached  atomic.Bool
	closed    atomic.Bool
	effMu     sync.RWMutex
	effective codingagent.Effective
	done      chan struct{}
	doneOnce  sync.Once
}

// DialShim connects to an existing per-run supervisor shim socket, verifies
// the peer UID matches the current effective UID, and fetches its live status.
func DialShim(ctx context.Context, socketPath string, afterSeq uint64) (*ShimClient, ShimStatus, error) {
	if err := CheckShimPlatformSupport(); err != nil {
		return nil, ShimStatus{}, err
	}
	c := &ShimClient{
		socketPath: socketPath,
		done:       make(chan struct{}),
	}
	c.lastSeq.Store(afterSeq)
	st, err := c.ShimStatus(ctx)
	if err != nil {
		_ = c.Detach()
		return nil, ShimStatus{}, err
	}
	c.shimPID = st.ShimPID
	c.shimStart = st.ShimStart
	c.providerPID = st.ProviderPID
	c.providerStart = st.ProviderStart
	c.effMu.Lock()
	c.effective = st.Effective
	c.effMu.Unlock()
	if st.Exited {
		c.markDone()
	}
	return c, st, nil
}

// StartShimProcess spawns `selfProgram _run-shim --socket <path>` in its own
// detached process group, writes cfg to stdin, waits for ShimReady on stdout,
// and connects a ShimClient.
func StartShimProcess(ctx context.Context, selfProgram string, cfg ShimLaunchConfig) (*ShimClient, ShimReady, error) {
	if err := CheckShimPlatformSupport(); err != nil {
		return nil, ShimReady{}, err
	}
	if selfProgram == "" {
		return nil, ShimReady{}, errors.New("shim launcher requires the manvi executable path")
	}
	cmd := exec.Command(selfProgram, "_run-shim", "--socket", cfg.SocketPath)
	// The shim starts a provider, which is never given the host's model keys
	// (codingagent launches it on childenv.Inherit), so neither is the shim.
	cmd.Env = childenv.Inherit()
	configureShimDetachedGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, ShimReady{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, ShimReady{}, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, ShimReady{}, fmt.Errorf("start run shim: %w", err)
	}
	// Release the child process reference once we've read its ready line so the
	// shim outlives manvi serve without being tied to this process's Wait.
	payload, err := json.Marshal(cfg)
	if err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, ShimReady{}, err
	}
	payload = append(payload, '\n')
	if _, err := stdin.Write(payload); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, ShimReady{}, fmt.Errorf("write shim config: %w", err)
	}
	_ = stdin.Close()

	type readyRes struct {
		ready ShimReady
		err   error
	}
	ch := make(chan readyRes, 1)
	go func() {
		rd := bufio.NewReaderSize(stdout, 16<<10)
		line, rerr := readBoundedLine(rd, 64<<10)
		_ = stdout.Close()
		if rerr != nil {
			ch <- readyRes{err: fmt.Errorf("read shim ready: %w", rerr)}
			return
		}
		var ready ShimReady
		if uerr := json.Unmarshal(line, &ready); uerr != nil {
			ch <- readyRes{err: fmt.Errorf("decode shim ready: %w", uerr)}
			return
		}
		if !ready.OK {
			ch <- readyRes{err: errors.New(ready.Error)}
			return
		}
		ch <- readyRes{ready: ready}
	}()

	var ready ShimReady
	select {
	case res := <-ch:
		if res.err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, ShimReady{}, res.err
		}
		ready = res.ready
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, ShimReady{}, ctx.Err()
	}

	// Reap the shim process asynchronously if it exits while we are still alive
	// (prevents zombies during normal operation), without killing it on ctx cancel.
	go func() { _ = cmd.Wait() }()

	client, _, err := DialShim(ctx, ready.SocketPath, 0)
	if err != nil {
		return nil, ShimReady{}, err
	}
	return client, ready, nil
}

func (c *ShimClient) dial(ctx context.Context) (*net.UnixConn, *bufio.Reader, *json.Encoder, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	raw, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return nil, nil, nil, err
	}
	uconn, ok := raw.(*net.UnixConn)
	if !ok {
		_ = raw.Close()
		return nil, nil, nil, errors.New("expected unix socket connection")
	}
	uid := uint32(os.Geteuid()) // #nosec G115 -- peerCredSupported platforms have no negative uid
	peer, err := peerUID(uconn)
	if err != nil || peer != uid {
		_ = uconn.Close()
		return nil, nil, nil, errors.New("shim socket peer UID verification failed")
	}
	return uconn, bufio.NewReaderSize(uconn, 64<<10), json.NewEncoder(uconn), nil
}

func (c *ShimClient) callCtrl(ctx context.Context, req shimRequest) (shimResponse, error) {
	c.ctrlMu.Lock()
	defer c.ctrlMu.Unlock()
	if c.ctrlConn == nil {
		conn, rd, enc, err := c.dial(ctx)
		if err != nil {
			return shimResponse{}, err
		}
		c.ctrlConn, c.ctrlRd, c.ctrlEnc = conn, rd, enc
	}
	req.ID = c.reqSeq.Add(1)
	if dl, ok := ctx.Deadline(); ok {
		_ = c.ctrlConn.SetDeadline(dl)
		defer func() { _ = c.ctrlConn.SetDeadline(time.Time{}) }()
	}
	if err := c.ctrlEnc.Encode(req); err != nil {
		c.resetCtrlLocked()
		return shimResponse{}, err
	}
	line, err := readBoundedLine(c.ctrlRd, shimMaxLineBytes)
	if err != nil {
		c.resetCtrlLocked()
		return shimResponse{}, err
	}
	var resp shimResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		c.resetCtrlLocked()
		return shimResponse{}, err
	}
	return resp, nil
}

func (c *ShimClient) resetCtrlLocked() {
	if c.ctrlConn != nil {
		_ = c.ctrlConn.Close()
		c.ctrlConn = nil
		c.ctrlRd = nil
		c.ctrlEnc = nil
	}
}

func (c *ShimClient) resetNextLocked() {
	if c.nextConn != nil {
		_ = c.nextConn.Close()
		c.nextConn = nil
		c.nextRd = nil
		c.nextEnc = nil
	}
}

func (c *ShimClient) markDone() {
	c.doneOnce.Do(func() { close(c.done) })
}

func (c *ShimClient) PID() int              { return c.providerPID }
func (c *ShimClient) SocketPath() string    { return c.socketPath }
func (c *ShimClient) ShimPID() int          { return c.shimPID }
func (c *ShimClient) ShimStart() string     { return c.shimStart }
func (c *ShimClient) ProviderStart() string { return c.providerStart }
func (c *ShimClient) LastSeq() uint64       { return c.lastSeq.Load() }
func (c *ShimClient) Done() <-chan struct{} { return c.done }

func (c *ShimClient) Effective() codingagent.Effective {
	c.effMu.RLock()
	defer c.effMu.RUnlock()
	return c.effective
}

func (c *ShimClient) ShimStatus(ctx context.Context) (ShimStatus, error) {
	resp, err := c.callCtrl(ctx, shimRequest{Op: "status"})
	if err != nil {
		return ShimStatus{}, err
	}
	if !resp.OK || resp.Status == nil {
		return ShimStatus{}, decodeShimError(resp)
	}
	return *resp.Status, nil
}

func (c *ShimClient) Initialize(ctx context.Context) error {
	resp, err := c.callCtrl(ctx, shimRequest{Op: "initialize"})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeShimError(resp)
	}
	if resp.Effective != nil {
		c.effMu.Lock()
		c.effective = *resp.Effective
		c.effMu.Unlock()
	}
	return nil
}

func (c *ShimClient) StartTurn(ctx context.Context, text string) error {
	resp, err := c.callCtrl(ctx, shimRequest{Op: "start_turn", Text: text})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeShimError(resp)
	}
	return nil
}

func (c *ShimClient) ContinueTurn(ctx context.Context, text string) error {
	resp, err := c.callCtrl(ctx, shimRequest{Op: "continue_turn", Text: text})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeShimError(resp)
	}
	return nil
}

func (c *ShimClient) ValidateResponse(req codingagent.Request, resp codingagent.Response) error {
	r, err := c.callCtrl(context.Background(), shimRequest{Op: "validate_response", Request: &req, Response: &resp})
	if err != nil {
		return err
	}
	if !r.OK {
		return decodeShimError(r)
	}
	return nil
}

func (c *ShimClient) Respond(ctx context.Context, req codingagent.Request, resp codingagent.Response) error {
	r, err := c.callCtrl(ctx, shimRequest{Op: "respond", Request: &req, Response: &resp})
	if err != nil {
		return err
	}
	if !r.OK {
		return decodeShimError(r)
	}
	return nil
}

func (c *ShimClient) Next(ctx context.Context) (codingagent.Event, error) {
	for {
		if c.detached.Load() {
			return codingagent.Event{}, context.Canceled
		}
		if err := ctx.Err(); err != nil {
			return codingagent.Event{}, err
		}
		ev, got, err := c.pollNext(ctx)
		if err != nil {
			if c.detached.Load() {
				return codingagent.Event{}, context.Canceled
			}
			return codingagent.Event{}, err
		}
		if !got {
			continue
		}
		if ev.Seq > c.lastSeq.Load() {
			c.lastSeq.Store(ev.Seq)
		}
		if ev.EOF {
			c.markDone()
			return codingagent.Event{}, io.EOF
		}
		if ev.Err != "" {
			return codingagent.Event{}, errors.New(ev.Err)
		}
		if ev.Event != nil {
			return *ev.Event, nil
		}
	}
}

// shimReplySlack is how long past the caller's deadline a reply may still come.
// The shim answers at the deadline, so this only has to notice a dead one.
const shimReplySlack = 2 * time.Second

// nextDeadline is ctx's deadline error when err is the socket timeout that
// pollNext set from it. A caller that polls in slices must read that as "no
// event yet" and not as a broken shim; lastSeq has not moved, so nothing is lost.
func nextDeadline(ctx context.Context, err error) error {
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return context.DeadlineExceeded
	}
	return err
}

func (c *ShimClient) pollNext(ctx context.Context) (*shimBufferedEvent, bool, error) {
	c.nextMu.Lock()
	defer c.nextMu.Unlock()
	if c.detached.Load() {
		return nil, false, context.Canceled
	}
	if c.nextConn == nil {
		conn, rd, enc, err := c.dial(ctx)
		if err != nil {
			return nil, false, err
		}
		c.nextConn, c.nextRd, c.nextEnc = conn, rd, enc
	}
	waitMS := int64(shimDefaultNextWaitMS)
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl).Milliseconds()
		if rem <= 0 {
			return nil, false, context.DeadlineExceeded
		}
		if rem < waitMS {
			waitMS = rem
		}
		_ = c.nextConn.SetDeadline(dl.Add(shimReplySlack))
		defer func() {
			if c.nextConn != nil {
				_ = c.nextConn.SetDeadline(time.Time{})
			}
		}()
	}
	req := shimRequest{
		ID:       c.reqSeq.Add(1),
		Op:       "next",
		AfterSeq: c.lastSeq.Load(),
		WaitMS:   waitMS,
	}
	if err := c.nextEnc.Encode(req); err != nil {
		c.resetNextLocked()
		return nil, false, nextDeadline(ctx, err)
	}
	line, err := readBoundedLine(c.nextRd, shimMaxLineBytes)
	if err != nil {
		c.resetNextLocked()
		return nil, false, nextDeadline(ctx, err)
	}
	var resp shimResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		c.resetNextLocked()
		return nil, false, err
	}
	if !resp.OK {
		return nil, false, decodeShimError(resp)
	}
	if resp.Event == nil {
		return nil, false, nil
	}
	return resp.Event, true, nil
}

// Detach closes the client's Unix socket connections without sending a close
// RPC, leaving the supervisor shim and its managed provider running undisturbed.
func (c *ShimClient) Detach() error {
	c.detached.Store(true)
	c.ctrlMu.Lock()
	c.resetCtrlLocked()
	c.ctrlMu.Unlock()
	c.nextMu.Lock()
	c.resetNextLocked()
	c.nextMu.Unlock()
	return nil
}

// Close sends the explicit close RPC to the shim, terminating the provider
// process group and returning its Exit receipt.
func (c *ShimClient) Close() (codingagent.Exit, error) {
	c.closed.Store(true)
	c.nextMu.Lock()
	c.resetNextLocked()
	c.nextMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), codingagent.CloseBudget()+2*time.Second)
	defer cancel()
	resp, err := c.callCtrl(ctx, shimRequest{Op: "close"})

	c.ctrlMu.Lock()
	c.resetCtrlLocked()
	c.ctrlMu.Unlock()
	c.markDone()

	if err != nil {
		return codingagent.Exit{}, err
	}
	var exit codingagent.Exit
	if resp.Exit != nil {
		exit = *resp.Exit
	}
	if !resp.OK {
		return exit, decodeShimError(resp)
	}
	return exit, nil
}

func decodeShimError(resp shimResponse) error {
	switch resp.ErrKind {
	case "eof":
		return io.EOF
	case "continue_unsupported":
		return codingagent.ErrContinueUnsupported
	case "callback_withdrawn":
		return codingagent.ErrCallbackWithdrawn
	case "canceled":
		return context.Canceled
	default:
		if resp.Error == "" {
			return errors.New("shim request failed")
		}
		return errors.New(resp.Error)
	}
}

// shimSocketPath returns a short, deterministic, collision-resistant socket
// path under shimDir that stays within maxSocketPath (100 bytes).
func shimSocketPath(shimDir, runID string) (string, error) {
	sum := sha256.Sum256([]byte(runID))
	name := "s-" + hex.EncodeToString(sum[:8]) + ".sock"
	p := filepath.Join(shimDir, name)
	if len(p) > maxSocketPath {
		return "", fmt.Errorf("shim socket path %q exceeds %d bytes", p, maxSocketPath)
	}
	return p, nil
}
