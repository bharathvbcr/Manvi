package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// LoopbackBridge is a pure-Go TCP-to-Unix loopback forwarder that listens on
// 127.0.0.1:<ephemeral> and forwards each accepted TCP stream to a host-side
// egress proxy Unix domain socket.
type LoopbackBridge struct {
	listener       net.Listener
	unixSocketPath string
	port           int
	done           chan struct{}
	watcherDone    chan struct{}
	wg             sync.WaitGroup
	mu             sync.Mutex
	activeConns    map[net.Conn]struct{}
	closed         bool
	triggerOnce    sync.Once
	triggerErr     error
}

const netnsBridgePythonScript = `import os, signal, socket, subprocess, sys, threading

sock_path = sys.argv[1]
cmd = sys.argv[2:]
if not cmd:
    sys.exit(2)

srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0))
srv.listen(64)
port = srv.getsockname()[1]

def pump(src, dst):
    try:
        while True:
            data = src.recv(16384)
            if not data:
                break
            dst.sendall(data)
    except OSError:
        pass
    finally:
        try:
            dst.shutdown(socket.SHUT_WR)
        except OSError:
            pass

def handle(client):
    try:
        up = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        up.connect(sock_path)
    except OSError:
        try:
            client.close()
        except OSError:
            pass
        return
    t1 = threading.Thread(target=pump, args=(client, up), daemon=True)
    t2 = threading.Thread(target=pump, args=(up, client), daemon=True)
    t1.start()
    t2.start()
    t1.join()
    t2.join()
    for s in (client, up):
        try:
            s.close()
        except OSError:
            pass

def accept_loop():
    while True:
        try:
            c, _ = srv.accept()
        except OSError:
            return
        threading.Thread(target=handle, args=(c,), daemon=True).start()

threading.Thread(target=accept_loop, daemon=True).start()

env = os.environ.copy()
proxy_url = f"http://127.0.0.1:{port}"
for k in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
    env[k] = proxy_url

proc = subprocess.Popen(cmd, env=env)
def forward_sig(signum, _frame):
    try:
        proc.send_signal(signum)
    except OSError:
        pass
for sig in (signal.SIGTERM, signal.SIGINT):
    try:
        signal.signal(sig, forward_sig)
    except (OSError, ValueError):
        pass
rc = proc.wait()
try:
    srv.close()
except OSError:
    pass
sys.exit(rc if rc >= 0 else 128 - rc)
`

// netnsBridgePythonLookup resolves python3 for the in-namespace loopback
// TCP-to-Unix forwarder. Prefers the fixed /usr/bin/python3 path to avoid PATH
// hijacking when available. Replaced only in tests.
var netnsBridgePythonLookup = func() string {
	const fixedPython = "/usr/bin/python3"
	if info, err := os.Stat(fixedPython); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
		return fixedPython
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	return fixedPython
}

// WrapArgvWithNetnsBridge wraps argv in a minimal unprivileged loopback
// TCP-to-Unix forwarder suitable for running inside Linux `bwrap --unshare-net`.
// The forwarder binds 127.0.0.1:0 inside the isolated network namespace, sets
// HTTP_PROXY/HTTPS_PROXY/ALL_PROXY to that local loopback port, forwards each
// TCP stream over socketPath to the host egress proxy, and exits with argv's
// exit code.
func WrapArgvWithNetnsBridge(socketPath string, argv []string) ([]string, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	cleanSock, err := validateProxySocketPath(socketPath)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, 4+len(argv))
	out = append(out, netnsBridgePythonLookup(), "-c", netnsBridgePythonScript, cleanSock)
	out = append(out, argv...)
	return out, nil
}

// StartLoopbackBridge starts a pure-Go loopback TCP-to-Unix forwarder bound to
// 127.0.0.1:0 forwarding to unixSocketPath. It shuts down cleanly when Close is
// called or ctx is canceled.
func StartLoopbackBridge(ctx context.Context, unixSocketPath string) (*LoopbackBridge, error) {
	cleanSock, err := validateProxySocketPath(unixSocketPath)
	if err != nil {
		return nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("sandbox: loopback bridge listen: %w", err)
	}
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("sandbox: loopback bridge addr: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("sandbox: loopback bridge port: %w", err)
	}

	b := &LoopbackBridge{
		listener:       ln,
		unixSocketPath: cleanSock,
		port:           port,
		done:           make(chan struct{}),
		activeConns:    make(map[net.Conn]struct{}),
	}

	b.wg.Add(1)
	go b.acceptLoop()

	if ctx != nil && ctx.Done() != nil {
		b.watcherDone = make(chan struct{})
		go func() {
			defer close(b.watcherDone)
			select {
			case <-ctx.Done():
				b.triggerClose()
				b.wg.Wait()
			case <-b.done:
			}
		}()
	}

	return b, nil
}

// Addr returns the bridge's local TCP address (e.g. "127.0.0.1:54321").
func (b *LoopbackBridge) Addr() string {
	return b.listener.Addr().String()
}

// Port returns the bridge's local TCP port.
func (b *LoopbackBridge) Port() int {
	return b.port
}

// URL returns the HTTP proxy URL pointing to the local bridge listener.
func (b *LoopbackBridge) URL() string {
	return "http://" + b.Addr()
}

// Close shuts down the bridge listener, closes active connections, and waits
// for all bridge goroutines to exit.
func (b *LoopbackBridge) Close() error {
	b.triggerClose()
	b.wg.Wait()
	if b.watcherDone != nil {
		<-b.watcherDone
	}
	return b.triggerErr
}

func (b *LoopbackBridge) triggerClose() {
	b.triggerOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		conns := make([]net.Conn, 0, len(b.activeConns))
		for c := range b.activeConns {
			conns = append(conns, c)
		}
		b.mu.Unlock()

		close(b.done)
		if err := b.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			b.triggerErr = err
		}
		for _, c := range conns {
			_ = c.Close()
		}
	})
}

func (b *LoopbackBridge) trackConn(c net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.activeConns[c] = struct{}{}
	return true
}

func (b *LoopbackBridge) untrackConn(c net.Conn) {
	b.mu.Lock()
	delete(b.activeConns, c)
	b.mu.Unlock()
}

func (b *LoopbackBridge) acceptLoop() {
	defer b.wg.Done()
	for {
		client, err := b.listener.Accept()
		if err != nil {
			return
		}
		if !b.trackConn(client) {
			_ = client.Close()
			return
		}
		b.wg.Add(1)
		go b.handleClient(client)
	}
}

func (b *LoopbackBridge) handleClient(client net.Conn) {
	defer b.wg.Done()
	defer func() {
		b.untrackConn(client)
		_ = client.Close()
	}()

	upstream, err := (&net.Dialer{Timeout: proxyDialTimeout}).Dial("unix", b.unixSocketPath)
	if err != nil {
		return
	}
	if !b.trackConn(upstream) {
		_ = upstream.Close()
		return
	}
	defer func() {
		b.untrackConn(upstream)
		_ = upstream.Close()
	}()

	var relayWG sync.WaitGroup
	relayWG.Add(2)
	go func() {
		defer relayWG.Done()
		_, _ = io.Copy(upstream, client)
		closeWrite(upstream)
	}()
	go func() {
		defer relayWG.Done()
		_, _ = io.Copy(client, upstream)
		closeWrite(client)
	}()
	relayWG.Wait()
}
