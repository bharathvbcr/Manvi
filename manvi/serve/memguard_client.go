package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

const (
	memguardPressureNormal   = 1
	memguardPressureWarning  = 2
	memguardPressureCritical = 4

	memguardDefaultDrain  = 3 * time.Second
	memguardMaxDrain      = 5 * time.Second
	memguardDialTimeout   = time.Second
	memguardWriteTimeout  = 2 * time.Second
	memguardMaxLineBytes  = 16 << 10
	memguardSendQueueSize = 64
	memguardMinReconnect  = 100 * time.Millisecond
	memguardMaxReconnect  = 2 * time.Second
)

// MemguardPreTerminate is the pre-termination warning received from memguard
// before it escalates a registered process group to SIGTERM/SIGKILL.
type MemguardPreTerminate struct {
	JobID          string `json:"job_id"`
	PGID           int    `json:"pgid"`
	PID            int    `json:"pid"`
	Name           string `json:"name"`
	FootprintBytes uint64 `json:"footprint_bytes"`
	Reason         string `json:"reason"`
	DrainMS        int64  `json:"drain_ms"`
}

type memguardEvent struct {
	Type           string                      `json:"type"`
	SchemaVersion  int                         `json:"schema_version"`
	Tier           hosttelemetry.Tier          `json:"tier"`
	RawTier        hosttelemetry.Tier          `json:"raw_tier"`
	Reasons        []string                    `json:"reasons"`
	Level          int                         `json:"level"`
	Pressure       int                         `json:"pressure"`
	PressureOK     *bool                       `json:"pressure_ok"`
	SwapFrac       float64                     `json:"swap_frac"`
	SwapFracLimit  float64                     `json:"swap_frac_limit"`
	SwapHot        bool                        `json:"swap_hot"`
	JobID          string                      `json:"job_id"`
	PGID           int                         `json:"pgid"`
	PID            int                         `json:"pid"`
	Name           string                      `json:"name"`
	FootprintBytes uint64                      `json:"footprint_bytes"`
	Reason         string                      `json:"reason"`
	DrainMS        int64                       `json:"drain_ms"`
	Snapshot       *hosttelemetry.HostSnapshot `json:"snapshot,omitempty"`
}

// MemguardTierSnapshot is the latest daemon-computed tier state observed from
// memguard's Unix domain socket.
type MemguardTierSnapshot struct {
	Connected bool
	HasTier   bool
	Tier      hosttelemetry.Tier
	RawTier   hosttelemetry.Tier
	Reasons   []string
	SchemaErr string
}

type memguardMsg struct {
	Type    string `json:"type"`
	JobID   string `json:"job_id"`
	PGID    int    `json:"pgid"`
	DrainMS int64  `json:"drain_ms,omitempty"`
}

type memguardReg struct {
	jobID   string
	pgid    int
	drainMS int64
}

type memguardRegKey struct {
	jobID string
	pgid  int
}

// Memguard peer verification outcomes reported by MemguardStatus.Peer.
const (
	MemguardPeerPending    = "pending"    // no connection has been verified yet
	MemguardPeerVerified   = "verified"   // the socket's server runs as root or as this user
	MemguardPeerUnverified = "unverified" // the platform cannot report the peer; the connection was used unverified
	MemguardPeerRefused    = "refused"    // the server is another user (or its credentials could not be read): disconnected, so no memguard gate applies
)

// errMemguardPeerCredUnsupported is what memguardPeerUID returns on platforms
// with no unix-socket peer credentials.
var errMemguardPeerCredUnsupported = errors.New("unix socket peer credentials unavailable on this platform")

// MemguardStatus is the memguard client's state as host.resources.status
// reports it. A refused peer leaves the client disconnected, which admission
// reads as "no memguard gate", so the refusal is reported here rather than
// only logged.
type MemguardStatus struct {
	Socket     string `json:"socket"`
	Connected  bool   `json:"connected"`
	Peer       string `json:"peer"`
	PeerDetail string `json:"peer_detail,omitempty"`
}

// MemguardClient maintains an optional, non-blocking connection to memguard's
// local Unix domain socket. It tracks host memory pressure and swap status for
// run admission control, registers active managed process groups, and forwards
// pre-termination warnings to ManagedRunner so runs can drain cleanly.
type MemguardClient struct {
	socketPath string
	log        io.Writer
	peerUID    func(*net.UnixConn) (uint32, error)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu            sync.Mutex
	closed        bool
	connected     bool
	peer          string // one of the MemguardPeer* values
	peerDetail    string
	pressureLevel int
	swapHot       bool
	swapFrac      float64
	swapFracLimit float64
	hasTier       bool
	tier          hosttelemetry.Tier
	rawTier       hosttelemetry.Tier
	reasons       []string
	schemaErr     string
	lastSnapshot  *hosttelemetry.HostSnapshot
	onPreTerm     func(MemguardPreTerminate)
	regs          map[memguardRegKey]memguardReg // (jobID, pgid) -> reg
	// send is the current connection's outbound queue. It is never closed:
	// Register and Unregister read it under mu and then send without the lock,
	// so closing it on disconnect would panic a caller that still holds it.
	// The writer goroutine is stopped through its own done channel instead,
	// and lines left in an abandoned queue are dropped with it.
	send chan []byte
	conn net.Conn
}

// NewMemguardClient starts an asynchronous client that connects to memguard at
// socketPath and reconnects with bounded backoff if memguard restarts.
func NewMemguardClient(socketPath string, logOut io.Writer) *MemguardClient {
	if logOut == nil {
		logOut = io.Discard
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &MemguardClient{
		socketPath:    strings.TrimSpace(socketPath),
		log:           logOut,
		ctx:           ctx,
		cancel:        cancel,
		pressureLevel: memguardPressureNormal,
		regs:          make(map[memguardRegKey]memguardReg),
		peerUID:       memguardPeerUID,
	}
	if c.socketPath != "" {
		c.wg.Add(1)
		go c.run()
	}
	return c
}

// SetPreTerminateHandler installs the callback invoked when memguard emits a
// pre_terminate notice for a registered job group.
func (c *MemguardClient) SetPreTerminateHandler(fn func(MemguardPreTerminate)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onPreTerm = fn
	c.mu.Unlock()
}

// Connected reports whether the client currently holds an active socket
// connection to memguard.
func (c *MemguardClient) Connected() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// Status reports the socket, whether it is connected, and how the server at
// the other end was verified.
func (c *MemguardClient) Status() MemguardStatus {
	if c == nil {
		return MemguardStatus{Peer: MemguardPeerPending}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	peer := c.peer
	if peer == "" {
		peer = MemguardPeerPending
	}
	return MemguardStatus{Socket: c.socketPath, Connected: c.connected, Peer: peer, PeerDetail: c.peerDetail}
}

// PressureState returns the latest observed pressure level, swap-hot flag, and
// whether the client is currently connected.
func (c *MemguardClient) PressureState() (level int, swapHot bool, connected bool) {
	if c == nil {
		return memguardPressureNormal, false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pressureLevel, c.swapHot, c.connected
}

// TierState returns the latest daemon-computed tier state observed over IPC.
func (c *MemguardClient) TierState() MemguardTierSnapshot {
	if c == nil {
		return MemguardTierSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return MemguardTierSnapshot{
		Connected: c.connected,
		HasTier:   c.hasTier,
		Tier:      c.tier,
		RawTier:   c.rawTier,
		Reasons:   slices.Clone(c.reasons),
		SchemaErr: c.schemaErr,
	}
}

// LatestSnapshot returns the most recent HostSnapshot received over the
// peer-verified memguard Unix socket while connected.
func (c *MemguardClient) LatestSnapshot() (hosttelemetry.HostSnapshot, bool) {
	if c == nil {
		return hosttelemetry.HostSnapshot{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.connected || c.lastSnapshot == nil {
		return hosttelemetry.HostSnapshot{}, false
	}
	return c.lastSnapshot.Clone(), true
}

// AdmissionOperation identifies which serve operation is being gated by
// memguard or HostResourceSteward so refusal wording names the blocked action.
type AdmissionOperation string

const (
	AdmissionOpLaunch   AdmissionOperation = "launch"
	AdmissionOpContinue AdmissionOperation = "continue"
	AdmissionOpMavi     AdmissionOperation = "mavi"
)

func admissionOpSubject(op AdmissionOperation) string {
	switch op {
	case AdmissionOpContinue:
		return "managed run continuations"
	case AdmissionOpMavi:
		return "Mavi sessions"
	default:
		return "new managed runs"
	}
}

func memguardPressureSeverity(level int) string {
	switch {
	case level >= memguardPressureCritical:
		return "critical"
	case level >= memguardPressureWarning:
		return "warning"
	default:
		return "normal"
	}
}

// AdmissionError returns a retryable E_BUSY error when memguard reports warning
// or critical memory pressure or elevated swap usage, pausing new managed runs
// until pressure returns to normal. When unconfigured or disconnected, it
// returns nil so Manvi remains usable standalone.
func (c *MemguardClient) AdmissionError() *Error {
	return c.AdmissionErrorFor(AdmissionOpLaunch)
}

// AdmissionErrorFor is AdmissionError tailored to the caller operation.
func (c *MemguardClient) AdmissionErrorFor(op AdmissionOperation) *Error {
	return c.formatAdmission(op, false, false, "")
}

// AdmissionErrorWithForge is AdmissionError when Forge-aware admission is on
// (MANVI_FORGE_OFFLOAD and MANVI_FORGE_PRESSURE_ADMIT both set): warning
// pressure or hot swap is admitted while forgeAvailable is true, because the
// heavy work is meant to run on Forge. Critical pressure is refused whatever
// Forge says. A refusal names why Forge did not admit it.
func (c *MemguardClient) AdmissionErrorWithForge(forgeAvailable bool, forgeReason string) *Error {
	return c.AdmissionErrorWithForgeFor(AdmissionOpLaunch, forgeAvailable, forgeReason)
}

// AdmissionErrorWithForgeFor is AdmissionErrorWithForge tailored to op.
func (c *MemguardClient) AdmissionErrorWithForgeFor(op AdmissionOperation, forgeAvailable bool, forgeReason string) *Error {
	return c.formatAdmission(op, true, forgeAvailable, forgeReason)
}

func (c *MemguardClient) formatAdmission(op AdmissionOperation, withForge, forgeAvailable bool, forgeReason string) *Error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	connected := c.connected
	level := c.pressureLevel
	swapHot := c.swapHot
	swapFrac := c.swapFrac
	swapLimit := c.swapFracLimit
	hasTier := c.hasTier
	tier := c.tier
	reasons := slices.Clone(c.reasons)
	schemaErr := c.schemaErr
	c.mu.Unlock()

	if !connected {
		return nil
	}
	subject := admissionOpSubject(op)
	if schemaErr != "" {
		return &Error{
			Code: ErrBusy,
			Message: fmt.Sprintf(
				"memguard IPC contract error (%s); %s are paused until memguard and Manvi versions match",
				schemaErr, subject,
			),
			Retryable: true,
		}
	}
	if hasTier {
		if tier != hosttelemetry.TierSevere {
			return nil
		}
		msg := fmt.Sprintf("%s are paused while host resource pressure is severe; retry once pressure clears", subject)
		if len(reasons) > 0 {
			msg = fmt.Sprintf("%s (%s)", msg, strings.Join(reasons, "; "))
		}
		if withForge {
			msg += " (forge offload does not admit critical memory pressure)"
		}
		return &Error{
			Code:         ErrBusy,
			Message:      msg,
			Retryable:    true,
			Reason:       ReasonMemguardPressure,
			RetryAfterMs: retryAfterPressureMs,
		}
	}
	if level >= memguardPressureWarning {
		if withForge && level < memguardPressureCritical && forgeAvailable {
			return nil
		}
		severity := memguardPressureSeverity(level)
		msg := fmt.Sprintf(
			"%s are paused while host memory pressure is %s; retry once pressure returns to normal",
			subject, severity,
		)
		if withForge {
			if level >= memguardPressureCritical {
				msg += " (forge offload does not admit critical memory pressure)"
			} else if r := strings.TrimSpace(forgeReason); r != "" {
				msg += " (forge offload unavailable: " + r + ")"
			}
		}
		return &Error{
			Code:         ErrBusy,
			Message:      msg,
			Retryable:    true,
			Reason:       ReasonMemguardPressure,
			RetryAfterMs: retryAfterPressureMs,
		}
	}
	if swapHot {
		if withForge && forgeAvailable {
			return nil
		}
		msg := fmt.Sprintf(
			"%s are paused while host swap usage is elevated (swap_frac=%.3f, limit=%.3f); retry once swap pressure clears",
			subject, swapFrac, swapLimit,
		)
		if withForge {
			if r := strings.TrimSpace(forgeReason); r != "" {
				msg += " (forge offload unavailable: " + r + ")"
			}
		}
		return &Error{
			Code:         ErrBusy,
			Message:      msg,
			Retryable:    true,
			Reason:       ReasonMemguardSwap,
			RetryAfterMs: retryAfterPressureMs,
		}
	}
	return nil
}

// Register records an active managed job's process group and non-blockingly
// sends a registration message to memguard.
func (c *MemguardClient) Register(jobID string, pgid int, drainFor time.Duration) {
	if c == nil || strings.TrimSpace(jobID) == "" || pgid <= 0 {
		return
	}
	if drainFor <= 0 {
		drainFor = memguardDefaultDrain
	}
	if drainFor > memguardMaxDrain {
		drainFor = memguardMaxDrain
	}
	reg := memguardReg{jobID: jobID, pgid: pgid, drainMS: drainFor.Milliseconds()}
	key := memguardRegKey{jobID: jobID, pgid: pgid}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.regs[key] = reg
	sendCh := c.send
	c.mu.Unlock()

	c.enqueue(sendCh, memguardMsg{
		Type:    "register",
		JobID:   reg.jobID,
		PGID:    reg.pgid,
		DrainMS: reg.drainMS,
	})
}

// Unregister removes one (jobID, pgid) registration and notifies memguard
// without blocking. Both are required: memguard reads an unregister without a
// pgid as "every group of this job", so a child group's unregister sent
// without its pgid would also drop the worker's own registration, and one
// without a job id could drop another job's group that reused the number.
func (c *MemguardClient) Unregister(jobID string, pgid int) {
	jobID = strings.TrimSpace(jobID)
	if c == nil || jobID == "" || pgid <= 0 {
		return
	}
	c.mu.Lock()
	delete(c.regs, memguardRegKey{jobID: jobID, pgid: pgid})
	sendCh := c.send
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}
	c.enqueue(sendCh, memguardMsg{
		Type:  "unregister",
		JobID: jobID,
		PGID:  pgid,
	})
}

// Close terminates the client background loop and closes any open socket.
func (c *MemguardClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	conn := c.conn
	c.mu.Unlock()

	c.cancel()
	if conn != nil {
		_ = conn.Close()
	}
	c.wg.Wait()
	return nil
}

func (c *MemguardClient) logf(format string, args ...any) {
	if c == nil || c.log == nil {
		return
	}
	_, _ = fmt.Fprintf(c.log, "manvi memguard: "+format+"\n", args...)
}

func (c *MemguardClient) enqueue(ch chan []byte, msg memguardMsg) {
	if ch == nil {
		return
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return
	}
	line = append(line, '\n')
	select {
	case ch <- line:
	default:
	}
}

func (c *MemguardClient) run() {
	defer c.wg.Done()
	backoff := memguardMinReconnect
	for {
		if c.ctx.Err() != nil {
			return
		}
		conn, err := (&net.Dialer{Timeout: memguardDialTimeout}).DialContext(c.ctx, "unix", c.socketPath)
		if err != nil {
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, memguardMaxReconnect)
			continue
		}
		if err := c.verifyPeer(conn); err != nil {
			_ = conn.Close()
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, memguardMaxReconnect)
			continue
		}
		backoff = memguardMinReconnect
		c.serveConn(conn)
	}
}

// verifyPeer accepts a memguard server running as root or as this user. It
// records the outcome for Status and logs only when the outcome changes, so a
// refused socket retried on backoff does not repeat the same line forever. A
// platform with no peer credentials is used unverified and says so once.
func (c *MemguardClient) verifyPeer(conn net.Conn) error {
	peerFn := c.peerUID
	if peerFn == nil {
		peerFn = memguardPeerUID
	}
	var (
		state  string
		detail string
		err    error
	)
	if uconn, ok := conn.(*net.UnixConn); !ok {
		err = fmt.Errorf("expected unix socket connection, got %T", conn)
	} else if uid, perr := peerFn(uconn); errors.Is(perr, errMemguardPeerCredUnsupported) {
		state, detail = MemguardPeerUnverified, perr.Error()
	} else if perr != nil {
		err = fmt.Errorf("verify server peer credentials: %w", perr)
	} else if selfUID := uint32(os.Geteuid()); uid != 0 && uid != selfUID {
		err = fmt.Errorf("server runs as uid %d (expected root or %d)", uid, selfUID)
	} else {
		state = MemguardPeerVerified
	}
	if err != nil {
		state, detail = MemguardPeerRefused, err.Error()
	}
	c.mu.Lock()
	changed := c.peer != state || c.peerDetail != detail
	c.peer, c.peerDetail = state, detail
	c.mu.Unlock()
	if changed {
		switch state {
		case MemguardPeerRefused:
			c.logf("refusing untrusted memguard socket %s: %v (memguard admission is off until it is fixed)", c.socketPath, err)
		case MemguardPeerUnverified:
			c.logf("memguard socket %s used without verifying its server: %s", c.socketPath, detail)
		}
	}
	return err
}

func (c *MemguardClient) serveConn(conn net.Conn) {
	sendCh := make(chan []byte, memguardSendQueueSize)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.Close()
		return
	}
	c.conn = conn
	c.send = sendCh
	c.connected = true
	regs := make([]memguardReg, 0, len(c.regs))
	for _, r := range c.regs {
		regs = append(regs, r)
	}
	c.mu.Unlock()

	// Re-register any active managed jobs on connect/reconnect.
	for _, r := range regs {
		c.enqueue(sendCh, memguardMsg{
			Type:    "register",
			JobID:   r.jobID,
			PGID:    r.pgid,
			DrainMS: r.drainMS,
		})
	}

	connDone := make(chan struct{})
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-connDone:
				return
			case line := <-sendCh:
				_ = conn.SetWriteDeadline(time.Now().Add(memguardWriteTimeout))
				if _, err := conn.Write(line); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, memguardMaxLineBytes), memguardMaxLineBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev memguardEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		c.handleEvent(ev)
	}

	c.mu.Lock()
	c.connected = false
	c.pressureLevel = memguardPressureNormal
	c.swapHot = false
	c.hasTier = false
	c.tier = ""
	c.rawTier = ""
	c.reasons = nil
	c.schemaErr = ""
	c.lastSnapshot = nil
	c.conn = nil
	c.send = nil
	c.mu.Unlock()

	_ = conn.Close()
	close(connDone)
	<-writeDone
}

func (c *MemguardClient) applyTierContractLocked(ev memguardEvent) (logErr string, ok bool) {
	if err := hosttelemetry.ValidateTierContract(ev.SchemaVersion, ev.Tier, ev.RawTier); err != nil {
		msg := err.Error()
		changed := c.schemaErr != msg
		c.schemaErr = msg
		c.hasTier = false
		c.tier = ""
		c.rawTier = ""
		c.reasons = nil
		if changed {
			return msg, false
		}
		return "", false
	}
	c.schemaErr = ""
	if ev.SchemaVersion == hosttelemetry.SnapshotSchemaVersion {
		c.hasTier = true
		c.tier = ev.Tier
		if ev.RawTier != "" {
			c.rawTier = ev.RawTier
		} else {
			c.rawTier = ev.Tier
		}
		c.reasons = slices.Clone(ev.Reasons)
	} else {
		c.hasTier = false
		c.tier = ""
		c.rawTier = ""
		c.reasons = nil
	}
	return "", true
}

func (c *MemguardClient) handleEvent(ev memguardEvent) {
	switch ev.Type {
	case "snapshot":
		if ev.Snapshot != nil {
			cp := ev.Snapshot.Clone()
			c.mu.Lock()
			c.lastSnapshot = &cp
			c.mu.Unlock()
		}
	case "pressure":
		c.mu.Lock()
		logErr, ok := c.applyTierContractLocked(ev)
		if ok {
			if ev.Level > 0 {
				c.pressureLevel = ev.Level
			}
			c.swapHot = ev.SwapHot
			c.swapFrac = ev.SwapFrac
			c.swapFracLimit = ev.SwapFracLimit
		}
		c.mu.Unlock()
		if logErr != "" {
			c.logf("refusing unsupported memguard event schema (version=%d, tier=%q): %s", ev.SchemaVersion, ev.Tier, logErr)
		}
	case "state":
		c.mu.Lock()
		logErr, ok := c.applyTierContractLocked(ev)
		if ok {
			if (ev.PressureOK == nil || *ev.PressureOK) && ev.Pressure > 0 {
				c.pressureLevel = ev.Pressure
			}
			c.swapHot = ev.SwapHot
			c.swapFrac = ev.SwapFrac
			c.swapFracLimit = ev.SwapFracLimit
		}
		c.mu.Unlock()
		if logErr != "" {
			c.logf("refusing unsupported memguard event schema (version=%d, tier=%q): %s", ev.SchemaVersion, ev.Tier, logErr)
		}
	case "pre_terminate":
		c.mu.Lock()
		handler := c.onPreTerm
		c.mu.Unlock()
		if handler != nil {
			handler(MemguardPreTerminate{
				JobID:          ev.JobID,
				PGID:           ev.PGID,
				PID:            ev.PID,
				Name:           ev.Name,
				FootprintBytes: ev.FootprintBytes,
				Reason:         ev.Reason,
				DrainMS:        ev.DrainMS,
			})
		}
	}
}
