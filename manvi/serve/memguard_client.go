package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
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
	Type           string  `json:"type"`
	Level          int     `json:"level"`
	Pressure       int     `json:"pressure"`
	PressureOK     *bool   `json:"pressure_ok"`
	SwapFrac       float64 `json:"swap_frac"`
	SwapFracLimit  float64 `json:"swap_frac_limit"`
	SwapHot        bool    `json:"swap_hot"`
	JobID          string  `json:"job_id"`
	PGID           int     `json:"pgid"`
	PID            int     `json:"pid"`
	Name           string  `json:"name"`
	FootprintBytes uint64  `json:"footprint_bytes"`
	Reason         string  `json:"reason"`
	DrainMS        int64   `json:"drain_ms"`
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

// MemguardClient maintains an optional, non-blocking connection to memguard's
// local Unix domain socket. It tracks host memory pressure and swap status for
// run admission control, registers active managed process groups, and forwards
// pre-termination warnings to ManagedRunner so runs can drain cleanly.
type MemguardClient struct {
	socketPath string
	log        io.Writer

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu            sync.Mutex
	closed        bool
	connected     bool
	pressureLevel int
	swapHot       bool
	swapFrac      float64
	swapFracLimit float64
	onPreTerm     func(MemguardPreTerminate)
	regs          map[string]memguardReg // jobID -> reg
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
		regs:          make(map[string]memguardReg),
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

// PressureDetails returns the latest observed pressure level, swap fraction,
// swap limit, swap-hot flag, and connection state.
func (c *MemguardClient) PressureDetails() (level int, swapFrac, swapFracLimit float64, swapHot, connected bool) {
	if c == nil {
		return memguardPressureNormal, 0, 0, false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pressureLevel, c.swapFrac, c.swapFracLimit, c.swapHot, c.connected
}

// AdmissionError returns a retryable E_BUSY error when memguard reports warning
// or critical memory pressure or elevated swap usage, pausing new managed runs
// until pressure returns to normal. When unconfigured or disconnected, it
// returns nil so Manvi remains usable standalone.
func (c *MemguardClient) AdmissionError() *Error {
	return c.AdmissionErrorWithForge(false, "")
}

// AdmissionErrorWithForge evaluates memguard admission while honoring Forge
// offload availability for warning-level pressure. Critical memory pressure
// (level >= 4) always blocks with retryable E_BUSY regardless of Forge status;
// warning pressure (level == 2) or elevated swap is admitted only when
// forgeAvailable is true.
func (c *MemguardClient) AdmissionErrorWithForge(forgeAvailable bool, forgeReason string) *Error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	connected := c.connected
	level := c.pressureLevel
	swapHot := c.swapHot
	swapFrac := c.swapFrac
	swapLimit := c.swapFracLimit
	c.mu.Unlock()

	if !connected {
		return nil
	}
	if level >= memguardPressureCritical {
		return &Error{
			Code: ErrBusy,
			Message: fmt.Sprintf(
				"new managed runs are paused while host memory pressure is critical (level=%d); retry once pressure returns to normal",
				level,
			),
			Retryable: true,
		}
	}
	if level >= memguardPressureWarning {
		if forgeAvailable {
			return nil
		}
		msg := fmt.Sprintf(
			"new managed runs are paused while host memory pressure is elevated (level=%d); retry once pressure returns to normal",
			level,
		)
		if strings.TrimSpace(forgeReason) != "" {
			msg = fmt.Sprintf("%s (forge offload unavailable: %s)", msg, strings.TrimSpace(forgeReason))
		}
		return &Error{
			Code:      ErrBusy,
			Message:   msg,
			Retryable: true,
		}
	}
	if swapHot {
		if forgeAvailable {
			return nil
		}
		msg := fmt.Sprintf(
			"new managed runs are paused while host swap usage is elevated (swap_frac=%.3f, limit=%.3f); retry once swap pressure clears",
			swapFrac, swapLimit,
		)
		if strings.TrimSpace(forgeReason) != "" {
			msg = fmt.Sprintf("%s (forge offload unavailable: %s)", msg, strings.TrimSpace(forgeReason))
		}
		return &Error{
			Code:      ErrBusy,
			Message:   msg,
			Retryable: true,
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
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.regs[jobID] = reg
	sendCh := c.send
	c.mu.Unlock()

	c.enqueue(sendCh, memguardMsg{
		Type:    "register",
		JobID:   reg.jobID,
		PGID:    reg.pgid,
		DrainMS: reg.drainMS,
	})
}

// Unregister removes a finished managed job's registration and notifies
// memguard without blocking.
func (c *MemguardClient) Unregister(jobID string, pgid int) {
	if c == nil || (strings.TrimSpace(jobID) == "" && pgid <= 0) {
		return
	}
	c.mu.Lock()
	if prev, ok := c.regs[jobID]; ok {
		if pgid <= 0 {
			pgid = prev.pgid
		}
		delete(c.regs, jobID)
	}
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
		backoff = memguardMinReconnect
		c.serveConn(conn)
	}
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
	c.conn = nil
	c.send = nil
	c.mu.Unlock()

	_ = conn.Close()
	close(connDone)
	<-writeDone
}

func (c *MemguardClient) handleEvent(ev memguardEvent) {
	switch ev.Type {
	case "pressure":
		c.mu.Lock()
		if ev.Level > 0 {
			c.pressureLevel = ev.Level
		}
		c.swapHot = ev.SwapHot
		c.swapFrac = ev.SwapFrac
		c.swapFracLimit = ev.SwapFracLimit
		c.mu.Unlock()
	case "state":
		c.mu.Lock()
		if (ev.PressureOK == nil || *ev.PressureOK) && ev.Pressure > 0 {
			c.pressureLevel = ev.Pressure
		}
		c.swapHot = ev.SwapHot
		c.swapFrac = ev.SwapFrac
		c.swapFracLimit = ev.SwapFracLimit
		c.mu.Unlock()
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
