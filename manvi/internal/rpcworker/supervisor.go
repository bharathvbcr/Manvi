// Package rpcworker manages persistent framed NDJSON JSON-RPC 2.0 stdio worker
// processes with scrubbed environments, process-group isolation, concurrent
// request multiplexing, per-request cancellation, bounded frame buffers, idle
// shutdown, and automatic crash/timeout restart.
package rpcworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	defaultMaxFrameBytes    = 32 << 20
	defaultMaxStderrBytes   = 64 << 10
	defaultHandshakeTimeout = 10 * time.Second
	defaultIdleTimeout      = 2 * time.Minute
	procWaitDelay           = 500 * time.Millisecond
)

var (
	// ErrUnsupported indicates the target binary does not speak the expected
	// JSON-RPC stdio worker protocol (e.g. older CLI-only binary).
	ErrUnsupported = errors.New("rpcworker: persistent worker mode unsupported")
	// ErrClosed indicates the supervisor has been permanently closed.
	ErrClosed = errors.New("rpcworker: supervisor closed")
	// ErrFrameTooLarge indicates a response frame exceeded MaxFrameBytes.
	ErrFrameTooLarge = errors.New("rpcworker: response frame exceeded limit")
	// ErrWorkerExited indicates the worker process exited unexpectedly.
	ErrWorkerExited = errors.New("rpcworker: worker process exited")
)

// RPCError is a JSON-RPC 2.0 error object returned by the worker.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// CallFunc sends a single JSON-RPC request during handshake.
type CallFunc func(ctx context.Context, method string, params any) (json.RawMessage, error)

// NotifyFunc sends a single JSON-RPC notification (no id, no reply) during handshake.
type NotifyFunc func(method string, params any) error

// Config configures a Supervisor.
type Config struct {
	Binary           string
	Args             []string
	Dir              string
	Env              []string
	MaxFrameBytes    int
	MaxStderrBytes   int
	HandshakeTimeout time.Duration
	IdleTimeout      time.Duration
	Handshake        func(ctx context.Context, call CallFunc, notify NotifyFunc) error
	OnSpawn          func()
}

// Supervisor owns the lifecycle of a single persistent JSON-RPC stdio worker,
// multiplexing concurrent callers over its stdin/stdout and restarting it
// lazily after crashes, timeouts, or idle shutdown.
type Supervisor struct {
	cfg Config

	mu          sync.Mutex
	proc        *workerProc
	closed      bool
	unsupported bool
	idleTimer   *time.Timer
	inFlight    int64
}

// New creates a new Supervisor. The child process is started lazily on the
// first Call.
func New(cfg Config) *Supervisor {
	if cfg.MaxFrameBytes <= 0 {
		cfg.MaxFrameBytes = defaultMaxFrameBytes
	}
	if cfg.MaxStderrBytes <= 0 {
		cfg.MaxStderrBytes = defaultMaxStderrBytes
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = defaultHandshakeTimeout
	}
	if cfg.IdleTimeout < 0 {
		cfg.IdleTimeout = 0
	} else if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	return &Supervisor{cfg: cfg}
}

// Call sends a JSON-RPC 2.0 request and waits for its matching response.
// Concurrent calls share the same persistent worker process.
func (s *Supervisor) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer s.release()

	res, callErr := p.call(ctx, method, params)
	if callErr != nil && (errors.Is(callErr, ErrWorkerExited) || errors.Is(callErr, ErrFrameTooLarge)) {
		s.dropProc(p)
	}
	return res, callErr
}

// KillAndRestart immediately terminates the current worker's process group and
// detaches it so the next Call starts a clean worker process.
func (s *Supervisor) KillAndRestart() {
	s.mu.Lock()
	p := s.proc
	s.proc = nil
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.mu.Unlock()
	if p != nil {
		p.close()
	}
}

// Close permanently shuts down the supervisor and terminates any running worker.
func (s *Supervisor) Close() {
	s.mu.Lock()
	s.closed = true
	p := s.proc
	s.proc = nil
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.mu.Unlock()
	if p != nil {
		p.close()
	}
}

func (s *Supervisor) dropProc(p *workerProc) {
	s.mu.Lock()
	if s.proc == p {
		s.proc = nil
	}
	s.mu.Unlock()
	p.close()
}

func (s *Supervisor) acquire(ctx context.Context) (*workerProc, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if s.unsupported {
		s.mu.Unlock()
		return nil, ErrUnsupported
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	if s.proc != nil && !s.proc.isDead() {
		p := s.proc
		s.inFlight++
		s.mu.Unlock()
		return p, nil
	}
	old := s.proc
	s.proc = nil
	s.mu.Unlock()

	if old != nil {
		old.close()
	}

	p, err := startWorkerProc(ctx, s.cfg)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			s.mu.Lock()
			s.unsupported = true
			s.mu.Unlock()
		}
		return nil, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		p.close()
		return nil, ErrClosed
	}
	// Another goroutine may have started a worker while we were handshaking.
	if s.proc != nil && !s.proc.isDead() {
		existing := s.proc
		s.inFlight++
		s.mu.Unlock()
		p.close()
		return existing, nil
	}
	s.proc = p
	s.inFlight++
	s.mu.Unlock()
	return p, nil
}

func (s *Supervisor) release() {
	s.mu.Lock()
	if s.inFlight > 0 {
		s.inFlight--
	}
	if s.inFlight == 0 && !s.closed && s.proc != nil && s.cfg.IdleTimeout > 0 {
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		target := s.proc
		s.idleTimer = time.AfterFunc(s.cfg.IdleTimeout, func() {
			s.mu.Lock()
			if s.inFlight > 0 || s.proc != target {
				s.mu.Unlock()
				return
			}
			s.proc = nil
			s.idleTimer = nil
			s.mu.Unlock()
			target.close()
		})
	}
	s.mu.Unlock()
}

type rpcReply struct {
	result json.RawMessage
	rpcErr *RPCError
	err    error
}

type workerProc struct {
	cmd        *exec.Cmd
	procCancel context.CancelFunc
	stdin      io.WriteCloser
	stderr     *proc.CappedBuffer
	maxFrame   int

	writeMu sync.Mutex
	nextID  atomic.Int64

	mu        sync.Mutex
	pending   map[int64]chan rpcReply
	dead      bool
	deathErr  error
	waitDone  chan struct{}
	closeOnce sync.Once
}

func startWorkerProc(ctx context.Context, cfg Config) (*workerProc, error) {
	if strings.TrimSpace(cfg.Binary) == "" {
		return nil, errors.New("rpcworker: no binary configured")
	}
	env := cfg.Env
	if env == nil {
		env = childenv.Inherit()
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	// #nosec G204 -- Binary and Args come from operator-configured devmap/dcverify binaries.
	cmd := exec.CommandContext(procCtx, cfg.Binary, cfg.Args...)
	proc.ConfigureGroup(cmd)
	cmd.Dir = cfg.Dir
	cmd.Env = env
	cmd.WaitDelay = procWaitDelay

	stdin, err := cmd.StdinPipe()
	if err != nil {
		procCancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, err
	}
	stderr := &proc.CappedBuffer{Limit: cfg.MaxStderrBytes}
	cmd.Stderr = stderr

	if cfg.OnSpawn != nil {
		cfg.OnSpawn()
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, err
	}

	p := &workerProc{
		cmd:        cmd,
		procCancel: procCancel,
		stdin:      stdin,
		stderr:     stderr,
		maxFrame:   cfg.MaxFrameBytes,
		pending:    make(map[int64]chan rpcReply),
		waitDone:   make(chan struct{}),
	}

	go func() {
		readErr := p.readLoop(stdout)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			p.failAll(readErr)
			if cmd.Process != nil {
				proc.KillGroup(cmd.Process.Pid)
			}
		}
		waitErr := cmd.Wait()
		p.failAll(p.wrapExit(waitErr))
		close(p.waitDone)
	}()

	if cfg.Handshake != nil {
		hsCtx, cancel := context.WithTimeout(ctx, cfg.HandshakeTimeout)
		defer cancel()
		if err := cfg.Handshake(hsCtx, p.call, p.notify); err != nil {
			p.close()
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
			return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
		}
	}

	return p, nil
}

func (p *workerProc) isDead() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dead
}

func (p *workerProc) wrapExit(waitErr error) error {
	detail := strings.TrimSpace(p.stderr.String())
	if waitErr != nil {
		if detail != "" {
			return fmt.Errorf("%w (%v: %s)", ErrWorkerExited, waitErr, detail)
		}
		return fmt.Errorf("%w (%v)", ErrWorkerExited, waitErr)
	}
	if detail != "" {
		return fmt.Errorf("%w (%s)", ErrWorkerExited, detail)
	}
	return ErrWorkerExited
}

func (p *workerProc) failAll(err error) {
	p.mu.Lock()
	if p.dead {
		p.mu.Unlock()
		return
	}
	p.dead = true
	p.deathErr = err
	pending := p.pending
	p.pending = make(map[int64]chan rpcReply)
	p.mu.Unlock()

	for _, ch := range pending {
		ch <- rpcReply{err: err}
	}
}

func (p *workerProc) close() {
	p.closeOnce.Do(func() {
		p.writeMu.Lock()
		_ = p.stdin.Close()
		p.writeMu.Unlock()
		if p.procCancel != nil {
			p.procCancel()
		}
		if p.cmd.Process != nil {
			proc.KillGroup(p.cmd.Process.Pid)
		}
		select {
		case <-p.waitDone:
		case <-time.After(2 * time.Second):
		}
	})
}

func (p *workerProc) notify(method string, params any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.stdin.Write(raw)
	return err
}

func (p *workerProc) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	ch := make(chan rpcReply, 1)

	p.mu.Lock()
	if p.dead {
		err := p.deathErr
		p.mu.Unlock()
		if err == nil {
			err = ErrWorkerExited
		}
		return nil, err
	}
	p.pending[id] = ch
	p.mu.Unlock()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, err
	}
	raw = append(raw, '\n')

	p.writeMu.Lock()
	_, writeErr := p.stdin.Write(raw)
	p.writeMu.Unlock()
	if writeErr != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %v", ErrWorkerExited, writeErr)
	}

	select {
	case rep := <-ch:
		if rep.err != nil {
			return nil, rep.err
		}
		if rep.rpcErr != nil {
			return nil, rep.rpcErr
		}
		return rep.result, nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		_ = p.notify("notifications/cancelled", map[string]any{"id": id, "requestId": id})
		return nil, ctx.Err()
	}
}

func (p *workerProc) readLoop(r io.Reader) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := readBoundedLine(br, p.maxFrame)
		if err != nil {
			return err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var env struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *RPCError       `json:"error"`
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return fmt.Errorf("rpcworker: invalid JSON-RPC frame: %w", err)
		}
		if len(env.ID) == 0 || bytes.Equal(env.ID, []byte("null")) {
			continue
		}
		var id int64
		if err := json.Unmarshal(env.ID, &id); err != nil {
			continue
		}
		p.mu.Lock()
		ch, ok := p.pending[id]
		if ok {
			delete(p.pending, id)
		}
		p.mu.Unlock()
		if ok {
			ch <- rpcReply{result: env.Result, rpcErr: env.Error}
		}
	}
}

func readBoundedLine(br *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(out)+len(frag) > limit {
			return nil, fmt.Errorf("%w (%d bytes)", ErrFrameTooLarge, limit)
		}
		out = append(out, frag...)
		if err == nil {
			return out, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(out) > 0 {
			return out, nil
		}
		return nil, err
	}
}

// BinaryIdentity uniquely identifies an executable on disk by canonical path,
// size, and modification time so worker pools and capability caches invalidate
// automatically when a binary is rebuilt or replaced.
type BinaryIdentity struct {
	Path      string
	Size      int64
	ModTimeNS int64
}

// ResolveBinaryIdentity resolves binary the way exec.Cmd does (PATH lookup for
// bare names, dir-relative otherwise) and returns its file identity.
func ResolveBinaryIdentity(binary, dir string) (BinaryIdentity, bool) {
	if strings.TrimSpace(binary) == "" {
		return BinaryIdentity{}, false
	}
	resolved := binary
	if !strings.ContainsRune(binary, filepath.Separator) && !strings.ContainsRune(binary, '/') {
		found, err := exec.LookPath(binary)
		if err != nil {
			return BinaryIdentity{}, false
		}
		resolved = found
	}
	if !filepath.IsAbs(resolved) && dir != "" {
		resolved = filepath.Join(dir, resolved)
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if realPath, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = realPath
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return BinaryIdentity{}, false
	}
	return BinaryIdentity{
		Path:      resolved,
		Size:      info.Size(),
		ModTimeNS: info.ModTime().UnixNano(),
	}, true
}
