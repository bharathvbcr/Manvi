package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

const envServeSocket = "MANVI_SERVE_SOCKET"

// defaultServeSocketPath returns the local unix socket path for `manvi serve --listen`.
func defaultServeSocketPath() string {
	if raw := strings.TrimSpace(os.Getenv(envServeSocket)); raw != "" && filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	return filepath.Join(stateDir(), "serve.sock")
}

// daemonServeArgs is the command line, after the executable, of the daemon the
// terminal interface starts. It asks for scheduled sessions by name.
func daemonServeArgs(socketPath string) []string {
	return []string{"serve", clidocs.ServeFlagListen.Flag(), socketPath, clidocs.ServeFlagSchedules.Flag()}
}

// schedulesRefused is the daemon's message when err says it runs no scheduled
// sessions.
func schedulesRefused(err error) (string, bool) {
	var refused *serve.Error
	if errors.As(err, &refused) && refused.Code == serve.ErrUnavailable {
		return refused.Message, true
	}
	return "", false
}

// daemonClient speaks framed NDJSON to a local `manvi serve --listen` unix socket.
type daemonClient struct {
	socketPath string
	seq        atomic.Uint64
	// exe is the binary EnsureDaemon starts; "" is this one. Set in tests.
	exe string
}

func newDaemonClient(socketPath string) *daemonClient {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = defaultServeSocketPath()
	}
	return &daemonClient{socketPath: socketPath}
}

const (
	// defaultDaemonCallTimeout exceeds serve.SocketServer's 5s disconnectGrace + 500ms
	// handover window so a queued client can wait out a draining controller when
	// the caller did not supply a context deadline.
	defaultDaemonCallTimeout = 7 * time.Second
	busyRetryInitialBackoff  = 15 * time.Millisecond
	busyRetryMaxBackoff      = 200 * time.Millisecond
)

func (c *daemonClient) call(ctx context.Context, op string, params any, out any) error {
	if c == nil || c.socketPath == "" {
		return errors.New("daemon socket path is empty")
	}

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("encode %s params: %w", op, err)
		}
		rawParams = b
	}

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(defaultDaemonCallTimeout)
	}

	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	reader := bufio.NewReaderSize(conn, 64<<10)
	backoff := busyRetryInitialBackoff
	for {
		err := c.callOnConn(conn, reader, op, rawParams, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return ctx.Err()
			}
		}
		var srvErr *serve.Error
		if !errors.As(err, &srvErr) || srvErr.Code != serve.ErrControllerBusy {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}
		wait := backoff
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if time.Until(deadline) <= 0 {
			return err
		}
		if backoff < busyRetryMaxBackoff {
			backoff *= 2
			if backoff > busyRetryMaxBackoff {
				backoff = busyRetryMaxBackoff
			}
		}
	}
}

func (c *daemonClient) callOnConn(conn net.Conn, reader *bufio.Reader, op string, rawParams json.RawMessage, out any) error {
	id := fmt.Sprintf("tui-%d", c.seq.Add(1))
	line, err := json.Marshal(serve.Request{ID: id, Op: op, Params: rawParams})
	if err != nil {
		return fmt.Errorf("encode %s request: %w", op, err)
	}
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write %s: %w", op, err)
	}

	respLine, err := reader.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read %s response: %w", op, err)
	}
	var resp serve.Response
	if err := json.Unmarshal(respLine, &resp); err != nil {
		return fmt.Errorf("decode %s response: %w", op, err)
	}
	if !resp.OK {
		if resp.Error != nil {
			return resp.Error
		}
		return fmt.Errorf("%s failed with unknown error", op)
	}
	if out != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("decode %s result: %w", op, err)
		}
	}
	return nil
}

func (c *daemonClient) Status(ctx context.Context) (serve.ServeStatusResult, error) {
	var res serve.ServeStatusResult
	err := c.call(ctx, serve.OpServeStatus, nil, &res)
	return res, err
}

func (c *daemonClient) CreateSchedule(ctx context.Context, p serve.SessionScheduleCreateParams) (serve.SessionSchedule, error) {
	var res serve.SessionScheduleResult
	err := c.call(ctx, serve.OpSessionScheduleCreate, p, &res)
	return res.Schedule, err
}

func (c *daemonClient) ListSchedules(ctx context.Context, p serve.SessionScheduleListParams) ([]serve.SessionSchedule, error) {
	var res serve.SessionScheduleListResult
	err := c.call(ctx, serve.OpSessionScheduleList, p, &res)
	return res.Schedules, err
}

func (c *daemonClient) CancelSchedule(ctx context.Context, id string) (serve.SessionScheduleCancelResult, error) {
	var res serve.SessionScheduleCancelResult
	err := c.call(ctx, serve.OpSessionScheduleCancel, serve.SessionScheduleCancelParams{ID: id}, &res)
	return res, err
}

func (c *daemonClient) ListApprovals(ctx context.Context, sessionID string) ([]serve.SessionApproval, error) {
	var res serve.SessionApprovalsListResult
	err := c.call(ctx, serve.OpSessionApprovalsList, serve.SessionApprovalsListParams{SessionID: sessionID}, &res)
	return res.Approvals, err
}

func (c *daemonClient) DecideApproval(ctx context.Context, p serve.SessionApprovalsDecideParams) (serve.SessionApprovalsDecideResult, error) {
	var res serve.SessionApprovalsDecideResult
	err := c.call(ctx, serve.OpSessionApprovalsDecide, p, &res)
	return res, err
}

// EnsureDaemon checks whether the local manvi serve --listen daemon is
// reachable and, if not, spawns a detached daemon process that outlives the
// current terminal.
func (c *daemonClient) EnsureDaemon(ctx context.Context) error {
	if _, err := c.Status(ctx); err == nil {
		return nil
	} else if !daemonNotRunning(err) {
		return err
	}
	logPath := serveDaemonLogPath()
	logOffset := daemonLogOffset(logPath)
	if err := spawnDetachedServeDaemon(ctx, c.exe, c.socketPath, logPath); err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := c.Status(ctx); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	if why := lastLogLine(logPath, logOffset); why != "" {
		return fmt.Errorf("manvi serve daemon did not become ready at %s: %s", c.socketPath, why)
	}
	return fmt.Errorf("manvi serve daemon did not become ready at %s", c.socketPath)
}

// serveDaemonLogPath is where a daemon this process starts writes its stderr.
func serveDaemonLogPath() string { return filepath.Join(stateDir(), "serve.log") }

// daemonLogOffset returns the current size of path when it is an existing
// regular file, or 0 otherwise. Never follows symlinks.
func daemonLogOffset(path string) int64 {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 {
		return 0
	}
	return info.Size()
}

// maxDaemonLogTail bounds how much of the daemon's log is read for its last line.
const maxDaemonLogTail = 4 << 10

// lastLogLine is the last non-empty line written to the daemon's log after
// offset since, safe to print, or "" when there is none to read.
func lastLogLine(path string, since int64) string {
	// The writer never follows a link here, so neither does this.
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path) //nolint:gosec // the daemon log in this project's own state directory
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	start := since
	if start < 0 || size < start {
		start = 0
	}
	if size == start {
		return ""
	}
	if size-start > maxDaemonLogTail {
		start = size - maxDaemonLogTail
	}
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return ""
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxDaemonLogTail))
	if err != nil {
		return ""
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	return ui.Truncate(strings.TrimSpace(ui.Sanitize(lines[len(lines)-1])), 500)
}
