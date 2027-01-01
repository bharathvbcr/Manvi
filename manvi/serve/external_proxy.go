package serve

import (
	"bufio"
	"bytes"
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

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

const (
	maxExternalDeclBytes   = 1 << 20
	maxExternalRespBytes   = 16 << 20
	defaultProxyStartup    = 10 * time.Second
	defaultProxyCall       = 35 * time.Second
	externalDialPollPeriod = 50 * time.Millisecond
	externalStopGrace      = 2 * time.Second
)

// externalWriteTimeout bounds one request line reaching a module.
var externalWriteTimeout = 10 * time.Second

// reservedExternalNamespaces cannot be claimed by dynamic external modules,
// preventing namespace hijacking of Manvi's built-in host-plane operations.
var reservedExternalNamespaces = map[string]struct{}{
	"hello":      {},
	"serve":      {},
	"policy":     {},
	"chat":       {},
	"budget":     {},
	"devmap":     {},
	"local":      {},
	"pr":         {},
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
	// Source is the file the declaration was read from. A refusal names it.
	Source string `json:"-"`
}

// externalTrustEnvPrefix names the entries ExternalModuleTrustConfig adds to
// what is fingerprinted. A declaration may not set them itself: its value would
// be replaced in the fingerprint and still reach the program.
const externalTrustEnvPrefix = "MANVI_EXTERNAL_MODULE_"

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
	decl.Source = clean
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
	// A relative program or directory would name whatever sits under the
	// directory this server happened to be started in.
	if decl.Command != "" && !filepath.IsAbs(decl.Command) && strings.ContainsAny(decl.Command, "/\\") {
		return fmt.Errorf("external module %q: command must be an absolute path or a bare program name, got %q", decl.Name, decl.Command)
	}
	if decl.Cwd != "" && (!filepath.IsAbs(decl.Cwd) || strings.ContainsRune(decl.Cwd, '\x00')) {
		return fmt.Errorf("external module %q: cwd must be an absolute path, got %q", decl.Name, decl.Cwd)
	}
	for k := range decl.Env {
		if strings.HasPrefix(strings.ToUpper(k), externalTrustEnvPrefix) {
			return fmt.Errorf("external module %q: env %s is reserved", decl.Name, k)
		}
	}
	for _, k := range decl.EnvPassthrough {
		if !validExternalEnvKey(k) {
			return fmt.Errorf("external module %q: env_passthrough variable %q is not a valid identifier", decl.Name, k)
		}
	}
	if decl.TimeoutSeconds < 0 {
		return fmt.Errorf("external module %q: timeout_seconds must be non-negative", decl.Name)
	}
	return nil
}

func validExternalEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func externalModuleSecretValues(decl ExternalModuleDecl) []string {
	var values []string
	for _, v := range decl.Env {
		if v != "" {
			values = append(values, v)
		}
	}
	for _, k := range decl.EnvPassthrough {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			values = append(values, v)
		}
	}
	return values
}

func armExternalModuleScrubber(s *credentials.Scrubber, decl ExternalModuleDecl) {
	if s == nil {
		return
	}
	for _, v := range externalModuleSecretValues(decl) {
		s.WatchValue(strings.TrimSpace(v), "external-module")
	}
}

const maxScrubLineBytes = 64 << 10

type scrubbingWriter struct {
	mu       sync.Mutex
	dst      io.Writer
	scrubber *credentials.Scrubber
	decl     ExternalModuleDecl
	buf      []byte
}

func newScrubbingWriter(dst io.Writer, scrubber *credentials.Scrubber, decl ExternalModuleDecl) *scrubbingWriter {
	if dst == nil {
		dst = io.Discard
	}
	return &scrubbingWriter{dst: dst, scrubber: scrubber, decl: decl}
}

func (w *scrubbingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx >= 0 {
			line := string(w.buf[:idx+1])
			w.buf = w.buf[idx+1:]
			if err := w.emitLocked(line); err != nil {
				return len(p), err
			}
			continue
		}
		if len(w.buf) >= maxScrubLineBytes {
			chunk := string(w.buf)
			w.buf = nil
			if err := w.emitLocked(chunk); err != nil {
				return len(p), err
			}
		}
		break
	}
	return len(p), nil
}

func (w *scrubbingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return nil
	}
	chunk := string(w.buf)
	w.buf = nil
	return w.emitLocked(chunk)
}

func (w *scrubbingWriter) emitLocked(text string) error {
	armExternalModuleScrubber(w.scrubber, w.decl)
	cleaned := text
	if w.scrubber != nil {
		cleaned = w.scrubber.Clean(text)
	}
	_, err := io.WriteString(w.dst, cleaned)
	return err
}

// ExternalModuleTrustConfig converts decl into the canonical mcp.ServerConfig
// verified against Manvi's SHA-256 Fingerprint trust store.
func ExternalModuleTrustConfig(decl ExternalModuleDecl) mcp.ServerConfig {
	cmd := decl.Command
	if cmd == "" {
		cmd = "unix:" + filepath.Clean(decl.Socket)
	}
	env := make(map[string]string, len(decl.Env)+3)
	for k, v := range decl.Env {
		env[k] = v
	}
	env[externalTrustEnvPrefix+"NAMESPACE"] = decl.Namespace
	env[externalTrustEnvPrefix+"SOCKET"] = filepath.Clean(decl.Socket)
	// mcp.Fingerprint leaves an absolute cwd out, because a repository's own
	// servers move with the clone. Nothing else holds a module to a directory,
	// and `node server.js` is a different program in a different one.
	if decl.Cwd != "" {
		env[externalTrustEnvPrefix+"CWD"] = filepath.Clean(decl.Cwd)
	}
	return mcp.ServerConfig{
		Name:           decl.Name,
		Command:        cmd,
		Args:           append([]string(nil), decl.Args...),
		Env:            env,
		EnvPassthrough: append([]string(nil), decl.EnvPassthrough...),
		Cwd:            decl.Cwd,
		TimeoutSeconds: decl.TimeoutSeconds,
		Origin:         mcp.OriginWorkspace,
		Source:         decl.Source,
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
	decl     ExternalModuleDecl
	ops      []string
	conn     *net.UnixConn
	cmd      *spawnedModule
	log      io.Writer
	scrubber *credentials.Scrubber
	scrubMu  sync.Mutex
	callTO   time.Duration
	writeMu  sync.Mutex

	mu        sync.Mutex
	pending   map[string]chan Response
	closed    bool
	readErr   error
	seq       atomic.Uint64
	done      chan struct{}
	closeOnce sync.Once
}

// SecretValues returns every non-empty value this proxy would hand to a spawned
// module process through its declared Env or EnvPassthrough variables.
func (p *ExternalModuleProxy) SecretValues() []string {
	if p == nil {
		return nil
	}
	return externalModuleSecretValues(p.decl)
}

func (p *ExternalModuleProxy) scrub(text string) string {
	if p == nil || p.scrubber == nil || text == "" {
		return text
	}
	p.scrubMu.Lock()
	defer p.scrubMu.Unlock()
	armExternalModuleScrubber(p.scrubber, p.decl)
	return p.scrubber.Clean(text)
}

func (p *ExternalModuleProxy) scrubError(e *Error) *Error {
	if e == nil {
		return nil
	}
	cleaned := p.scrub(e.Message)
	if cleaned == e.Message {
		return e
	}
	cp := *e
	cp.Message = cleaned
	return &cp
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
	if !peerCredSupported {
		return nil, errors.New("external modules are not available on this platform: it cannot check who answers on the socket")
	}
	if log == nil {
		log = io.Discard
	}
	trustCfg := ExternalModuleTrustConfig(decl)
	if err := mcp.CheckTrust(repoRoot, trustCfg); err != nil {
		return nil, fmt.Errorf("external module %q trust verification failed: %w", decl.Name, err)
	}

	scrubber := credentials.NewScrubber()
	armExternalModuleScrubber(scrubber, decl)
	stderrLog := newScrubbingWriter(log, scrubber, decl)

	sockPath := filepath.Clean(decl.Socket)
	conn, cmd, err := connectOrSpawnExternal(ctx, decl, sockPath, stderrLog)
	if err != nil {
		cleaned := scrubber.Clean(err.Error())
		if cleaned != err.Error() {
			return nil, fmt.Errorf("external module %q: %s", decl.Name, cleaned)
		}
		return nil, fmt.Errorf("external module %q: %w", decl.Name, err)
	}

	uid, uErr := peerUID(conn)
	if uErr != nil {
		_ = conn.Close()
		cmd.stop()
		return nil, fmt.Errorf("external module %q: verify peer uid: %w", decl.Name, uErr)
	}
	if uid != uint32(os.Geteuid()) { // #nosec G115 -- peerCredSupported platforms have non-negative uid
		_ = conn.Close()
		cmd.stop()
		return nil, fmt.Errorf("external module %q: peer uid %d does not match current user", decl.Name, uid)
	}

	callTO := defaultProxyCall
	if decl.TimeoutSeconds > 0 {
		callTO = time.Duration(decl.TimeoutSeconds) * time.Second
	}
	p := &ExternalModuleProxy{
		decl:     decl,
		conn:     conn,
		cmd:      cmd,
		log:      log,
		scrubber: scrubber,
		callTO:   callTO,
		pending:  make(map[string]chan Response),
		done:     make(chan struct{}),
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
		return nil, p.lost(err)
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

	if wErr := p.writeLine(line); wErr != nil {
		return nil, p.lost(fmt.Errorf("write %s: %w", op, wErr))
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
			return nil, p.lost(rErr)
		}
		if !resp.OK {
			if resp.Error == nil {
				return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("external module %s returned ok:false without error", p.decl.Name)}
			}
			return nil, p.scrubError(resp.Error)
		}
		return resp.Result, nil
	case <-ctx.Done():
		// The module is still working on it; an unanswered call must not keep
		// running there after its caller stopped waiting.
		go p.cancelRemote(id)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &Error{Code: ErrDependency, Message: fmt.Sprintf("external module %s did not answer %s in time", p.decl.Name, op)}
		}
		return nil, &Error{Code: ErrCancelled, Message: ctx.Err().Error()}
	}
}

// lost is the answer once the connection is gone. A proxy never reconnects, so
// repeating the request to this process cannot succeed.
func (p *ExternalModuleProxy) lost(err error) *Error {
	return &Error{Code: ErrUnreachable, Message: p.scrub(fmt.Sprintf("external module %s: %v; restart manvi serve to load it again", p.decl.Name, err))}
}

// writeLine writes one whole request. A module that stops reading must not hold
// writeMu, and with it every other call, without a limit. A write that failed
// may have left part of a line behind, so the connection ends with it.
func (p *ExternalModuleProxy) writeLine(line []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := p.conn.SetWriteDeadline(time.Now().Add(externalWriteTimeout)); err != nil {
		return err
	}
	if _, err := p.conn.Write(line); err != nil {
		p.failAll(err)
		_ = p.conn.Close()
		return err
	}
	return nil
}

func (p *ExternalModuleProxy) cancelRemote(id string) {
	params, err := json.Marshal(ServeCancelParams{ID: id})
	if err != nil {
		return
	}
	line, err := json.Marshal(Request{ID: id + "-cancel", Op: OpServeCancel, Params: params})
	if err != nil {
		return
	}
	_ = p.writeLine(append(line, '\n'))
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
		p.cmd.stop()
	})
	return closeErr
}

func connectOrSpawnExternal(ctx context.Context, decl ExternalModuleDecl, sockPath string, log *scrubbingWriter) (*net.UnixConn, *spawnedModule, error) {
	if conn, err := dialUnixSocket(ctx, sockPath, time.Second); err == nil {
		return conn, nil, nil
	} else if decl.Command == "" {
		return nil, nil, fmt.Errorf("connect to %s: %w", sockPath, err)
	}

	// The program outlives the start that found it missing; stop ends it.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), decl.Command, decl.Args...) // #nosec G204 -- command was verified by mcp.CheckTrust
	if decl.Cwd != "" {
		cmd.Dir = decl.Cwd
	}
	// Constructed as for an MCP server: a base allowlist, what the declaration
	// sets, and the names it asks to be passed through, which the operator read.
	cmd.Env = mcp.ChildEnv(mcp.ServerConfig{Env: decl.Env, EnvPassthrough: decl.EnvPassthrough}, decl.Cwd)
	cmd.Stderr = log
	cmd.WaitDelay = externalStopGrace
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("spawn %s: %w", decl.Command, err)
	}
	child := &spawnedModule{cmd: cmd, exited: make(chan struct{})}
	go func() {
		child.err = cmd.Wait()
		if log != nil {
			_ = log.Flush()
		}
		close(child.exited)
	}()

	deadline := time.Now().Add(defaultProxyStartup)
	for {
		if conn, err := dialUnixSocket(ctx, sockPath, 500*time.Millisecond); err == nil {
			return conn, child, nil
		}
		if time.Now().After(deadline) {
			child.stop()
			return nil, nil, fmt.Errorf("timed out waiting for %s to listen on %s", decl.Command, sockPath)
		}
		select {
		case <-ctx.Done():
			child.stop()
			return nil, nil, ctx.Err()
		case <-child.exited:
			return nil, nil, fmt.Errorf("%s ended before it listened on %s: %w", decl.Command, sockPath, errors.Join(child.err, errExternalEnded))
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

var errExternalEnded = errors.New("the program exited")

// spawnedModule is a program this proxy started. One goroutine waits for it, so
// it is reaped when it ends by itself too.
type spawnedModule struct {
	cmd    *exec.Cmd
	exited chan struct{}
	err    error // set before exited is closed
}

// stop ends the program, asking first. A nil receiver is a module that was
// already listening and is not this process's to stop.
func (m *spawnedModule) stop() {
	if m == nil {
		return
	}
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-m.exited:
	case <-time.After(externalStopGrace):
		_ = m.cmd.Process.Kill()
		<-m.exited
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
