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
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

const (
	maxExternalDeclBytes   = 1 << 20
	maxExternalRespBytes   = 16 << 20
	defaultProxyStartup    = 10 * time.Second
	defaultProxyCall       = 35 * time.Second
	externalDialPollPeriod = 50 * time.Millisecond
)

// reservedExternalNamespaces cannot be claimed by dynamic external modules,
// preventing namespace hijacking of Manvi's built-in host-plane operations.
var reservedExternalNamespaces = map[string]struct{}{
	"hello":      {},
	"serve":      {},
	"policy":     {},
	"chat":       {},
	"capability": {},
	"governance": {},
	"host":       {},
	"harness":    {},
	"work":       {},
	"mavi":       {},
	"session":    {},
	"manvi":      {},
}

// ExternalModuleDecl declares an external Unix-socket host-plane module (such
// as Jarvis) to be dynamically proxied by `manvi serve`.
type ExternalModuleDecl struct {
	Name           string            `json:"name"`
	Namespace      string            `json:"namespace"`
	Socket         string            `json:"socket"`
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	EnvPassthrough []string          `json:"env_passthrough,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
}

// LoadExternalModuleDecl reads and validates an ExternalModuleDecl JSON file.
func LoadExternalModuleDecl(path string) (ExternalModuleDecl, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, '\x00') {
		return ExternalModuleDecl{}, fmt.Errorf("external module declaration path must be absolute: %q", path)
	}
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	if err != nil {
		return ExternalModuleDecl{}, fmt.Errorf("stat external module declaration %s: %w", clean, err)
	}
	if !info.Mode().IsRegular() {
		return ExternalModuleDecl{}, fmt.Errorf("external module declaration %s is not a regular file", clean)
	}
	if info.Size() > maxExternalDeclBytes {
		return ExternalModuleDecl{}, fmt.Errorf("external module declaration %s exceeds %d bytes", clean, maxExternalDeclBytes)
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return ExternalModuleDecl{}, fmt.Errorf("read external module declaration %s: %w", clean, err)
	}
	var decl ExternalModuleDecl
	if err := json.Unmarshal(raw, &decl); err != nil {
		return ExternalModuleDecl{}, fmt.Errorf("parse external module declaration %s: %w", clean, err)
	}
	if err := ValidateExternalModuleDecl(decl); err != nil {
		return ExternalModuleDecl{}, err
	}
	return decl, nil
}

// ValidateExternalModuleDecl validates namespace, socket path, and command
// constraints on an ExternalModuleDecl.
func ValidateExternalModuleDecl(decl ExternalModuleDecl) error {
	if strings.TrimSpace(decl.Name) == "" {
		return errors.New("external module declaration requires non-empty name")
	}
	ns := strings.TrimSpace(decl.Namespace)
	if ns == "" || ns != decl.Namespace || strings.Contains(ns, ".") {
		return fmt.Errorf("external module %q: invalid namespace %q", decl.Name, decl.Namespace)
	}
	if err := validOperationName(ns); err != nil {
		return fmt.Errorf("external module %q: invalid namespace %q: %w", decl.Name, ns, err)
	}
	if _, reserved := reservedExternalNamespaces[ns]; reserved {
		return fmt.Errorf("external module %q: namespace %q is reserved for built-in Manvi operations", decl.Name, ns)
	}
	if decl.Socket == "" || !filepath.IsAbs(decl.Socket) || strings.ContainsRune(decl.Socket, '\x00') {
		return fmt.Errorf("external module %q: socket must be an absolute path, got %q", decl.Name, decl.Socket)
	}
	if strings.ContainsRune(decl.Command, '\x00') {
		return fmt.Errorf("external module %q: command contains NUL byte", decl.Name)
	}
	if decl.TimeoutSeconds < 0 {
		return fmt.Errorf("external module %q: timeout_seconds must be non-negative", decl.Name)
	}
	return nil
}

// ExternalModuleTrustConfig converts decl into the canonical mcp.ServerConfig
// verified against Manvi's SHA-256 Fingerprint trust store.
func ExternalModuleTrustConfig(decl ExternalModuleDecl) mcp.ServerConfig {
	cmd := decl.Command
	if cmd == "" {
		cmd = "unix:" + filepath.Clean(decl.Socket)
	}
	env := make(map[string]string, len(decl.Env)+2)
	for k, v := range decl.Env {
		env[k] = v
	}
	env["MANVI_EXTERNAL_MODULE_NAMESPACE"] = decl.Namespace
	env["MANVI_EXTERNAL_MODULE_SOCKET"] = filepath.Clean(decl.Socket)
	return mcp.ServerConfig{
		Name:           decl.Name,
		Command:        cmd,
		Args:           append([]string(nil), decl.Args...),
		Env:            env,
		EnvPassthrough: append([]string(nil), decl.EnvPassthrough...),
		Cwd:            decl.Cwd,
		TimeoutSeconds: decl.TimeoutSeconds,
		Origin:         mcp.OriginWorkspace,
	}
}

// ExternalModuleFingerprint returns the SHA-256 trust-store fingerprint for decl.
func ExternalModuleFingerprint(decl ExternalModuleDecl) string {
	return mcp.Fingerprint(ExternalModuleTrustConfig(decl))
}

// ExternalModuleProxy implements serve.Module by proxying discovered
// `<namespace>.*` operations to a trust-verified external Unix-socket host
// plane (such as `jarvis serve --listen`).
type ExternalModuleProxy struct {
	decl    ExternalModuleDecl
	ops     []string
	conn    *net.UnixConn
	cmd     *exec.Cmd
	log     io.Writer
	callTO  time.Duration
	writeMu sync.Mutex

	mu        sync.Mutex
	pending   map[string]chan Response
	closed    bool
	readErr   error
	seq       atomic.Uint64
	done      chan struct{}
	closeOnce sync.Once
}

// OpenExternalModuleProxy validates decl, verifies its SHA-256 fingerprint
// against Manvi's MCP trust store BEFORE spawning or dialing, connects to
// decl.Socket (spawning decl.Command if configured and the socket is not yet
// listening), verifies peer UID, and inspects `hello` to discover `<namespace>.*`
// operations.
func OpenExternalModuleProxy(ctx context.Context, repoRoot string, decl ExternalModuleDecl, log io.Writer) (*ExternalModuleProxy, error) {
	if err := ValidateExternalModuleDecl(decl); err != nil {
		return nil, err
	}
	if log == nil {
		log = io.Discard
	}
	trustCfg := ExternalModuleTrustConfig(decl)
	if err := mcp.CheckTrust(repoRoot, trustCfg); err != nil {
		return nil, fmt.Errorf("external module %q trust verification failed: %w", decl.Name, err)
	}

	sockPath := filepath.Clean(decl.Socket)
	conn, cmd, err := connectOrSpawnExternal(ctx, decl, sockPath, log)
	if err != nil {
		return nil, fmt.Errorf("external module %q: %w", decl.Name, err)
	}

	if peerCredSupported {
		uid, uErr := peerUID(conn)
		if uErr != nil {
			_ = conn.Close()
			stopSpawnedCmd(cmd)
			return nil, fmt.Errorf("external module %q: verify peer uid: %w", decl.Name, uErr)
		}
		if uid != uint32(os.Geteuid()) { // #nosec G115 -- peerCredSupported platforms have non-negative uid
			_ = conn.Close()
			stopSpawnedCmd(cmd)
			return nil, fmt.Errorf("external module %q: peer uid %d does not match current user", decl.Name, uid)
		}
	}

	callTO := defaultProxyCall
	if decl.TimeoutSeconds > 0 {
		callTO = time.Duration(decl.TimeoutSeconds) * time.Second
	}
	p := &ExternalModuleProxy{
		decl:    decl,
		conn:    conn,
		cmd:     cmd,
		log:     log,
		callTO:  callTO,
		pending: make(map[string]chan Response),
		done:    make(chan struct{}),
	}
	go p.readLoop()

	helloCtx, cancel := context.WithTimeout(ctx, defaultProxyStartup)
	defer cancel()
	rawHello, sErr := p.call(helloCtx, OpHello, json.RawMessage(`{"protocol":1,"host":"manvi-serve-proxy"}`))
	if sErr != nil {
		_ = p.Close()
		return nil, fmt.Errorf("external module %q hello failed: %w", decl.Name, sErr)
	}
	var hello HelloResult
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("external module %q decode hello: %w", decl.Name, err)
	}
	prefix := decl.Namespace + "."
	var ops []string
	for _, op := range hello.Ops {
		if !strings.HasPrefix(op, prefix) {
			continue
		}
		if err := validOperationName(op); err != nil {
			continue
		}
		ops = append(ops, op)
	}
	sort.Strings(ops)
	if len(ops) == 0 {
		_ = p.Close()
		return nil, fmt.Errorf("external module %q advertised no %s* operations in hello", decl.Name, prefix)
	}
	p.ops = ops
	return p, nil
}

// Operations returns the sorted list of `<namespace>.*` operations discovered
// from the external module's `hello` handshake.
func (p *ExternalModuleProxy) Operations() []string {
	return append([]string(nil), p.ops...)
}

// Configure registers every discovered `<namespace>.*` operation on r.
// Router.Register refuses any collision with built-in Manvi operations or
// previously registered modules.
func (p *ExternalModuleProxy) Configure(r *Router) error {
	prefix := p.decl.Namespace + "."
	for _, op := range p.ops {
		if !strings.HasPrefix(op, prefix) {
			return fmt.Errorf("external module %q: operation %q outside namespace %q", p.decl.Name, op, p.decl.Namespace)
		}
		opName := op
		if err := r.Register(opName, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			callCtx := ctx
			var cancel context.CancelFunc
			if _, hasDeadline := ctx.Deadline(); !hasDeadline && p.callTO > 0 {
				callCtx, cancel = context.WithTimeout(ctx, p.callTO)
				defer cancel()
			}
			res, sErr := p.call(callCtx, opName, raw)
			if sErr != nil {
				return nil, sErr
			}
			return res, nil
		}); err != nil {
			return fmt.Errorf("external module %q: %w", p.decl.Name, err)
		}
	}
	return nil
}

func (p *ExternalModuleProxy) call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *Error) {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	id := fmt.Sprintf("proxy-%d", p.seq.Add(1))
	ch := make(chan Response, 1)

	p.mu.Lock()
	if p.closed {
		err := p.readErr
		p.mu.Unlock()
		if err == nil {
			err = errors.New("external module connection closed")
		}
		return nil, &Error{Code: ErrUnreachable, Message: err.Error(), Retryable: true}
	}
	p.pending[id] = ch
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()

	line, err := json.Marshal(Request{ID: id, Op: op, Params: params})
	if err != nil {
		return nil, badRequest("marshal %s: %v", op, err)
	}
	line = append(line, '\n')

	p.writeMu.Lock()
	_, wErr := p.conn.Write(line)
	p.writeMu.Unlock()
	if wErr != nil {
		return nil, &Error{Code: ErrUnreachable, Message: fmt.Sprintf("write %s to %s: %v", op, p.decl.Name, wErr), Retryable: true}
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			p.mu.Lock()
			rErr := p.readErr
			p.mu.Unlock()
			if rErr == nil {
				rErr = errors.New("external module disconnected")
			}
			return nil, &Error{Code: ErrUnreachable, Message: rErr.Error(), Retryable: true}
		}
		if !resp.OK {
			if resp.Error == nil {
				return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("external module %s returned ok:false without error", p.decl.Name)}
			}
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, &Error{Code: ErrCancelled, Message: ctx.Err().Error()}
	}
}

func (p *ExternalModuleProxy) readLoop() {
	defer close(p.done)
	br := bufio.NewReaderSize(p.conn, 64<<10)
	for {
		line, err := readProxyLine(br, maxExternalRespBytes)
		if err != nil {
			p.failAll(err)
			return
		}
		var resp Response
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		p.mu.Lock()
		ch, ok := p.pending[resp.ID]
		if ok {
			delete(p.pending, resp.ID)
		}
		p.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

func (p *ExternalModuleProxy) failAll(err error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.readErr = err
	for id, ch := range p.pending {
		close(ch)
		delete(p.pending, id)
	}
	p.mu.Unlock()
}

// Close closes the Unix socket connection and terminates any child process
// spawned by this proxy.
func (p *ExternalModuleProxy) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		if p.conn != nil {
			closeErr = p.conn.Close()
		}
		p.failAll(errors.New("external module proxy closed"))
		<-p.done
		stopSpawnedCmd(p.cmd)
	})
	return closeErr
}

func connectOrSpawnExternal(ctx context.Context, decl ExternalModuleDecl, sockPath string, log io.Writer) (*net.UnixConn, *exec.Cmd, error) {
	if conn, err := dialUnixSocket(ctx, sockPath, time.Second); err == nil {
		return conn, nil, nil
	} else if decl.Command == "" {
		return nil, nil, fmt.Errorf("connect to %s: %w", sockPath, err)
	}

	cmd := exec.Command(decl.Command, decl.Args...) // #nosec G204 -- command was verified by mcp.CheckTrust
	if decl.Cwd != "" {
		cmd.Dir = decl.Cwd
	}
	env := childenv.Inherit()
	for _, k := range decl.EnvPassthrough {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range decl.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("spawn %s: %w", decl.Command, err)
	}

	deadline := time.Now().Add(defaultProxyStartup)
	for {
		if conn, err := dialUnixSocket(ctx, sockPath, 500*time.Millisecond); err == nil {
			return conn, cmd, nil
		}
		if time.Now().After(deadline) {
			stopSpawnedCmd(cmd)
			return nil, nil, fmt.Errorf("timed out waiting for %s to listen on %s", decl.Command, sockPath)
		}
		select {
		case <-ctx.Done():
			stopSpawnedCmd(cmd)
			return nil, nil, ctx.Err()
		case <-time.After(externalDialPollPeriod):
		}
	}
}

func dialUnixSocket(ctx context.Context, path string, timeout time.Duration) (*net.UnixConn, error) {
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	uc, ok := raw.(*net.UnixConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("expected unix connection for %s", path)
	}
	return uc, nil
}

func stopSpawnedCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

func readProxyLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, fmt.Errorf("external module response exceeds %d bytes", limit)
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}
