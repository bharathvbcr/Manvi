package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
