package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/ipfilter"
)

// EgressDecision classifies why the egress proxy allowed or rejected a request.
type EgressDecision string

// EgressProxy is an in-process HTTP and HTTPS CONNECT egress proxy enforcing
// EgressPolicy (domain allowlist, literal raw-IP blocking, DNS-before-dial
// validation, and SSRF/cloud-metadata protection). It listens on both a local
// TCP loopback port (for macOS Seatbelt / direct callers) and a private
// per-session Unix domain socket (for Linux bwrap --unshare-net bridging).
type EgressProxy struct {
	policy               EgressPolicy
	tcpLn                net.Listener
	unixLn               net.Listener
	unixSockPath         string
	unixSockDir          string
	port                 int
	sem                  chan struct{}
	refusalSem           chan struct{}
	headTimeout          time.Duration
	dialTimeout          time.Duration
	idleTimeout          time.Duration
	resolver             func(ctx context.Context, host string) ([]netip.Addr, error)
	allowLoopbackForTest bool

	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	watcherDone chan struct{}
	wg          sync.WaitGroup
	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	closed      bool
	triggerOnce sync.Once
	cleanupOnce sync.Once
	triggerErr  error
	cleanupErr  error
}

type egressProxyOptions struct {
	headTimeout          time.Duration
	dialTimeout          time.Duration
	idleTimeout          time.Duration
	maxConcurrentConns   int
	resolver             func(ctx context.Context, host string) ([]netip.Addr, error)
	allowLoopbackForTest bool
}

type deadlineConn struct {
	net.Conn
	idleTimeout time.Duration
}

const (
	DecisionAllowed             EgressDecision = "allowed"
	DecisionBlockedAllowlist    EgressDecision = "blocked_allowlist"
	DecisionBlockedRawIP        EgressDecision = "blocked_raw_ip"
	DecisionBlockedMetadataSSRF EgressDecision = "blocked_metadata_ssrf"
	DecisionBlockedDenyAll      EgressDecision = "blocked_deny_all"
	DecisionBlockedInvalid      EgressDecision = "blocked_invalid_target"

	// Resource-exhaustion guardrails matching src-tauri/src/isolation/egress_proxy.rs.
	maxRequestHeadBytes     = 64 * 1024
	maxConcurrentProxyConns = 128
	proxyHeadTimeout        = 15 * time.Second
	proxyDialTimeout        = 10 * time.Second
	proxyIdleTimeout        = 60 * time.Second

	// A refused or finished connection is closed only after the client has
	// had the chance to read the proxy's last response; see lingerClose.
	proxyLingerTimeout  = time.Second
	proxyLingerMaxBytes = 256 * 1024

	// An Accept that fails while the proxy is still open is retried after a
	// pause that starts here, doubles, and stops growing at the cap, as
	// net/http.Server.Serve does; see acceptLoop.
	acceptRetryMin = 5 * time.Millisecond
	acceptRetryMax = time.Second
)

var (
	errHeaderTooLarge = errors.New("sandbox: proxy request header exceeds 64 KiB cap")
	errHeaderTimeout  = errors.New("sandbox: proxy request header read timeout")
)

// StartEgressProxy starts an in-process HTTP and CONNECT egress proxy enforcing
// policy. An empty policy.Mode defaults fail-closed to EgressDenyAll; unknown
// modes return an error. Call Close when the sandboxed command exits (or cancel
// ctx) to remove temporary sockets and stop all proxy goroutines.
func StartEgressProxy(ctx context.Context, policy EgressPolicy) (*EgressProxy, error) {
	return startEgressProxyWithOptions(ctx, policy, egressProxyOptions{})
}

func startEgressProxyWithOptions(ctx context.Context, policy EgressPolicy, opts egressProxyOptions) (*EgressProxy, error) {
	if policy.Mode == "" {
		policy.Mode = EgressDenyAll
	}
	if !policy.Mode.Valid() {
		return nil, fmt.Errorf("sandbox: unknown egress mode %q", policy.Mode)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	headTimeout := opts.headTimeout
	if headTimeout <= 0 {
		headTimeout = proxyHeadTimeout
	}
	dialTimeout := opts.dialTimeout
	if dialTimeout <= 0 {
		dialTimeout = proxyDialTimeout
	}
	idleTimeout := opts.idleTimeout
	if idleTimeout <= 0 {
		idleTimeout = proxyIdleTimeout
	}
	maxConns := opts.maxConcurrentConns
	if maxConns <= 0 {
		maxConns = maxConcurrentProxyConns
	}
	resolver := opts.resolver
	if resolver == nil {
		resolver = func(rCtx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(rCtx, "ip", host)
		}
	}

	tcpLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("sandbox: bind egress proxy tcp: %w", err)
	}
	_, portStr, err := net.SplitHostPort(tcpLn.Addr().String())
	if err != nil {
		_ = tcpLn.Close()
		return nil, fmt.Errorf("sandbox: parse egress proxy addr: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = tcpLn.Close()
		return nil, fmt.Errorf("sandbox: parse egress proxy port: %w", err)
	}

	var unixLn net.Listener
	var unixSockDir, unixSockPath string
	if runtime.GOOS != "windows" {
		// Use /tmp when available to keep sun_path well within the 104/108-byte limit.
		baseTmp := "/tmp"
		if st, sErr := os.Stat(baseTmp); sErr != nil || !st.IsDir() {
			baseTmp = ""
		}
		dir, dErr := os.MkdirTemp(baseTmp, "manvi-px-")
		if dErr != nil {
			_ = tcpLn.Close()
			return nil, fmt.Errorf("sandbox: create egress proxy socket dir: %w", dErr)
		}
		if cErr := os.Chmod(dir, 0o700); cErr != nil {
			_ = os.RemoveAll(dir)
			_ = tcpLn.Close()
			return nil, fmt.Errorf("sandbox: chmod egress proxy socket dir: %w", cErr)
		}
		if realDir, rErr := filepath.EvalSymlinks(dir); rErr == nil {
			dir = realDir
		}
		sockPath := filepath.Join(dir, "p.sock")
		uLn, uErr := (&net.ListenConfig{}).Listen(ctx, "unix", sockPath)
		if uErr != nil {
			_ = os.RemoveAll(dir)
			_ = tcpLn.Close()
			return nil, fmt.Errorf("sandbox: bind egress proxy unix socket: %w", uErr)
		}
		// Keep the parent directory 0700 so no other host user can traverse it,
		// while making the socket inode 0666 so non-root container UIDs can
		// connect when only the socket file is bind-mounted into a container.
		// #nosec G302 -- socket lives inside a 0700 host directory; only the socket file is bind-mounted into containers.
		if cErr := os.Chmod(sockPath, 0o666); cErr != nil {
			_ = uLn.Close()
			_ = os.RemoveAll(dir)
			_ = tcpLn.Close()
			return nil, fmt.Errorf("sandbox: chmod egress proxy unix socket: %w", cErr)
		}
		unixLn = uLn
		unixSockDir = dir
		unixSockPath = sockPath
	}

	pCtx, cancel := context.WithCancel(context.Background())
	p := &EgressProxy{
		policy:               policy,
		tcpLn:                tcpLn,
		unixLn:               unixLn,
		unixSockPath:         unixSockPath,
		unixSockDir:          unixSockDir,
		port:                 port,
		sem:                  make(chan struct{}, maxConns),
		refusalSem:           make(chan struct{}, maxConns),
		headTimeout:          headTimeout,
		dialTimeout:          dialTimeout,
		idleTimeout:          idleTimeout,
		resolver:             resolver,
		allowLoopbackForTest: opts.allowLoopbackForTest,
		ctx:                  pCtx,
		cancel:               cancel,
		done:                 make(chan struct{}),
		conns:                make(map[net.Conn]struct{}),
	}

	p.wg.Add(1)
	go p.acceptLoop(p.tcpLn)

	if p.unixLn != nil {
		p.wg.Add(1)
		go p.acceptLoop(p.unixLn)
	}

	if ctx.Done() != nil {
		p.watcherDone = make(chan struct{})
		go func() {
			defer close(p.watcherDone)
			select {
			case <-ctx.Done():
				p.triggerClose()
				p.wg.Wait()
				p.cleanupDir()
			case <-p.done:
			}
		}()
	}

	return p, nil
}

// Addr returns the proxy's TCP listen address (e.g. "127.0.0.1:43210").
func (p *EgressProxy) Addr() string {
	return p.tcpLn.Addr().String()
}

// Port returns the proxy's TCP listen port.
func (p *EgressProxy) Port() int {
	return p.port
}

// URL returns the HTTP proxy URL pointing to the TCP loopback listener.
func (p *EgressProxy) URL() string {
	return "http://" + p.Addr()
}

// UnixSocketPath returns the per-session host Unix socket path for Linux bwrap
// --unshare-net bridging (empty on Windows).
func (p *EgressProxy) UnixSocketPath() string {
	return p.unixSockPath
}

// Env returns a sanitized environment (with SSH_AUTH_SOCK and DOCKER_HOST
// stripped) plus HTTP_PROXY, HTTPS_PROXY, ALL_PROXY (and lowercase variants)
// pointing at the proxy's TCP URL.
func (p *EgressProxy) Env(baseEnv []string) []string {
	clean := SanitizedSandboxEnv(baseEnv)
	proxyKeys := map[string]bool{
		"HTTP_PROXY":  true,
		"HTTPS_PROXY": true,
		"ALL_PROXY":   true,
		"http_proxy":  true,
		"https_proxy": true,
		"all_proxy":   true,
	}
	out := make([]string, 0, len(clean)+len(proxyKeys))
	for _, entry := range clean {
		name, _, _ := strings.Cut(entry, "=")
		if proxyKeys[name] {
			continue
		}
		out = append(out, entry)
	}
	proxyURL := p.URL()
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		out = append(out, k+"="+proxyURL)
	}
	return out
}

// Close shuts down the proxy listeners, closes all active connections, waits
// for all proxy goroutines to exit, and removes temporary Unix socket files.
func (p *EgressProxy) Close() error {
	p.triggerClose()
	p.wg.Wait()
	if p.watcherDone != nil {
		<-p.watcherDone
	}
	p.cleanupDir()
	if p.triggerErr != nil {
		return p.triggerErr
	}
	return p.cleanupErr
}

func (p *EgressProxy) triggerClose() {
	p.triggerOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		active := make([]net.Conn, 0, len(p.conns))
		for c := range p.conns {
			active = append(active, c)
		}
		p.mu.Unlock()

		p.cancel()
		close(p.done)

		if err := p.tcpLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			p.triggerErr = err
		}
		if p.unixLn != nil {
			if err := p.unixLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) && p.triggerErr == nil {
				p.triggerErr = err
			}
		}
		for _, c := range active {
			_ = c.Close()
		}
	})
}

func (p *EgressProxy) cleanupDir() {
	p.cleanupOnce.Do(func() {
		if p.unixSockDir != "" {
			if err := os.RemoveAll(p.unixSockDir); err != nil {
				p.cleanupErr = err
			}
		}
	})
}

// EvaluateEgressHost evaluates whether target host is permitted under policy.
// Cloud metadata hosts are blocked unconditionally. Empty/unknown modes default
// fail-closed to DecisionBlockedDenyAll.
func EvaluateEgressHost(policy EgressPolicy, host string) EgressDecision {
	return evaluateEgressHost(policy, host, false)
}

func evaluateEgressHost(policy EgressPolicy, host string, allowLoopbackForTest bool) EgressDecision {
	hostClean := strings.TrimSpace(host)
	hostClean = strings.TrimPrefix(hostClean, "[")
	hostClean = strings.TrimSuffix(hostClean, "]")
	hostClean = strings.TrimRight(hostClean, ".")
	if hostClean == "" {
		return DecisionBlockedInvalid
	}
	lower := strings.ToLower(hostClean)
	if isMetadataHost(lower) {
		return DecisionBlockedMetadataSSRF
	}
	if policy.Mode == "" || policy.Mode == EgressDenyAll {
		return DecisionBlockedDenyAll
	}
	isLoopbackLiteral := lower == "127.0.0.1" || lower == "::1"
	if policy.DenyRawIPs && !(allowLoopbackForTest && isLoopbackLiteral) && IsRawIPOrLocalHost(hostClean) {
		return DecisionBlockedRawIP
	}
	switch policy.Mode {
	case EgressOpen:
		return DecisionAllowed
	case EgressAllowlist:
		for _, pat := range policy.AllowedDomains {
			if DomainMatches(lower, pat) {
				return DecisionAllowed
			}
		}
		return DecisionBlockedAllowlist
	default:
		return DecisionBlockedDenyAll
	}
}

// IsRawIPOrLocalHost reports whether host is a literal IPv4/IPv6 address,
// integer/hex/octal IP encoding, or localhost/.localhost/.local name.
func IsRawIPOrLocalHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	trimmed = strings.TrimPrefix(trimmed, "[")
	trimmed = strings.TrimSuffix(trimmed, "]")
	trimmed = strings.TrimRight(trimmed, ".")
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") {
		return true
	}
	if _, err := netip.ParseAddr(trimmed); err == nil {
		return true
	}
	// Handle IPv6 with zone identifier if any.
	if before, _, ok := strings.Cut(trimmed, "%"); ok {
		if _, err := netip.ParseAddr(before); err == nil {
			return true
		}
	}
	if isAllASCIIDigits(trimmed) {
		return true
	}
	if hexPart, ok := strings.CutPrefix(lower, "0x"); ok && hexPart != "" && isAllASCIIHex(hexPart) {
		return true
	}
	parts := strings.Split(lower, ".")
	if len(parts) >= 2 && len(parts) <= 4 {
		allNumeric := true
		for _, part := range parts {
			if part == "" {
				allNumeric = false
				break
			}
			if isAllASCIIDigits(part) {
				continue
			}
			if hexPart, ok := strings.CutPrefix(part, "0x"); ok && hexPart != "" && isAllASCIIHex(hexPart) {
				continue
			}
			allNumeric = false
			break
		}
		if allNumeric {
			return true
		}
	}
	return false
}

// DomainMatches reports whether host matches an allowlist pattern such as
// "api.anthropic.com" or "*.github.com", stripping trailing DNS root dots.
func DomainMatches(host, pattern string) bool {
	hostL := strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
	patL := strings.ToLower(strings.TrimRight(strings.TrimSpace(pattern), "."))
	if patL == "" || hostL == "" {
		return false
	}
	if patL == "*" {
		return true
	}
	if suffix, ok := strings.CutPrefix(patL, "*."); ok {
		return hostL == suffix || strings.HasSuffix(hostL, "."+suffix)
	}
	return hostL == patL
}

// IsBlockedResolvedIP reports whether ip falls in loopback, RFC1918 private,
// link-local (169.254.0.0/16, fe80::/10), CGNAT (100.64.0.0/10), benchmark
// (198.18.0.0/15), ULA (fc00::/7), NAT64 (64:ff9b::/96, 64:ff9b:1::/48),
// 6to4 (2002::/16), SIIT IPv4-translated (::ffff:0:0:0/96), IETF protocol
// assignments including Teredo/ORCHID (2001::/23), deprecated site-local
// (fec0::/10), IPv4-compatible (::/96), IPv4-mapped (::ffff:...), unspecified
// (0.0.0.0/8, ::), multicast, or other reserved ranges.
func IsBlockedResolvedIP(ip netip.Addr) bool {
	return ipfilter.IsBlocked(ip)
}

func isMetadataHost(hostLower string) bool {
	clean := strings.TrimRight(hostLower, ".")
	switch clean {
	case "169.254.169.254",
		"100.100.100.200",
		"metadata.google.internal",
		"metadata.goog",
		"metadata.azure.internal",
		"fd00:ec2::254":
		return true
	default:
		return false
	}
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllASCIIHex(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (p *EgressProxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

// isClosing reports whether Close (or the context's end) has begun shutting
// the proxy down.
func (p *EgressProxy) isClosing() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *EgressProxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

// acceptLoop serves one listener until the proxy closes.
//
// Only a closed listener or a closing proxy ends it. Any other Accept error —
// EMFILE or ENFILE when descriptors run out, ECONNABORTED, ENOBUFS — says
// nothing about the listener, and returning on it would leave the proxy
// unable to accept for the rest of the session even after the descriptors
// were released. So the loop pauses, starting at acceptRetryMin and doubling
// to acceptRetryMax, and tries again; a successful Accept resets the pause.
// The pause ends early when the proxy closes, so Close is not held up by it.
func (p *EgressProxy) acceptLoop(ln net.Listener) {
	defer p.wg.Done()
	var retry time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || p.isClosing() {
				return
			}
			if retry == 0 {
				retry = acceptRetryMin
			} else {
				retry = min(2*retry, acceptRetryMax)
			}
			pause := time.NewTimer(retry)
			select {
			case <-p.done:
				pause.Stop()
				return
			case <-pause.C:
			}
			continue
		}
		retry = 0
		select {
		case p.sem <- struct{}{}:
		default:
			p.refuseOverCap(conn)
			continue
		}
		if !p.trackConn(conn) {
			<-p.sem
			_ = conn.Close()
			return
		}
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			defer func() {
				// Still tracked while lingering, so Close cuts the drain short.
				lingerClose(c)
				p.untrackConn(c)
				<-p.sem
			}()
			p.handleClient(c)
		}(conn)
	}
}

// refuseOverCap answers a connection beyond the concurrency cap with 503 off
// the accept loop, so a slow client cannot stall accepting, and closes it
// through lingerClose so the 503 reaches the client. The refusals in flight
// are bounded by their own semaphore; past it the connection is shed with a
// best-effort 503 and an immediate close, as every refusal was before.
func (p *EgressProxy) refuseOverCap(conn net.Conn) {
	const msg = "Too many concurrent proxy connections"
	select {
	case p.refusalSem <- struct{}{}:
	default:
		_ = writeProxyError(conn, http.StatusServiceUnavailable, msg)
		_ = conn.Close()
		return
	}
	if !p.trackConn(conn) {
		<-p.refusalSem
		_ = conn.Close()
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.untrackConn(conn)
			<-p.refusalSem
		}()
		_ = writeProxyError(conn, http.StatusServiceUnavailable, msg)
		lingerClose(conn)
	}()
}

// lingerClose closes a client connection after the proxy has written its last
// response, typically a refusal written before the request (or its body, or
// the bytes after a CONNECT line) was read. Closing a socket that still holds
// unread received data makes the kernel abort the connection with RST rather
// than FIN, and on Windows an RST discards whatever the peer had received but
// not yet read: the client gets WSAECONNABORTED/WSAECONNRESET instead of the
// refusal status. So the write side is shut down first, which queues FIN after
// the response, and what the client is still sending is drained, bounded in
// time and bytes, until it closes its end; only then is the socket closed.
func lingerClose(conn net.Conn) {
	closeWrite(conn)
	_ = conn.SetReadDeadline(time.Now().Add(proxyLingerTimeout))
	_, _ = io.CopyN(io.Discard, conn, proxyLingerMaxBytes)
	_ = conn.Close()
}

func (p *EgressProxy) handleClient(client net.Conn) {
	reader := bufio.NewReaderSize(client, 8192)
	headLines, err := readBoundedRequestHead(client, reader, p.headTimeout, maxRequestHeadBytes)
	if err != nil {
		switch {
		case errors.Is(err, io.EOF):
			return
		case errors.Is(err, errHeaderTooLarge):
			_ = writeProxyError(client, http.StatusRequestHeaderFieldsTooLarge, "Request header exceeds 64 KiB cap")
		case errors.Is(err, errHeaderTimeout):
			_ = writeProxyError(client, http.StatusRequestTimeout, "Request header read timeout")
		default:
			_ = writeProxyError(client, http.StatusBadRequest, "Malformed proxy request")
		}
		return
	}
	if len(headLines) == 0 {
		return
	}

	fields := strings.Fields(headLines[0])
	if len(fields) < 2 {
		_ = writeProxyError(client, http.StatusBadRequest, "Invalid request line")
		return
	}
	method := fields[0]
	target := fields[1]

	if strings.EqualFold(method, http.MethodConnect) {
		p.handleConnect(client, reader, target)
		return
	}
	p.handleHTTP(client, reader, method, target, headLines[1:])
}

func (p *EgressProxy) handleConnect(client net.Conn, reader *bufio.Reader, target string) {
	host, port, err := splitConnectTarget(target)
	if err != nil {
		_ = writeProxyError(client, http.StatusBadRequest, "Invalid CONNECT target")
		return
	}
	if decision := evaluateEgressHost(p.policy, host, p.allowLoopbackForTest); decision != DecisionAllowed {
		_ = writeProxyError(client, http.StatusForbidden, "Blocked by Manvi egress policy ("+string(decision)+")")
		return
	}
	addrs, decision, err := p.resolveAndValidateAddrs(host)
	if err != nil {
		if decision != DecisionAllowed {
			_ = writeProxyError(client, http.StatusForbidden, "Blocked by Manvi egress policy ("+string(decision)+")")
		} else {
			_ = writeProxyError(client, http.StatusBadGateway, "DNS resolution failed")
		}
		return
	}

	upstream, err := p.dialValidatedAddrs(addrs, port)
	if err != nil {
		_ = writeProxyError(client, http.StatusBadGateway, "Upstream connection failed")
		return
	}
	if !p.trackConn(upstream) {
		_ = upstream.Close()
		return
	}
	defer func() {
		p.untrackConn(upstream)
		_ = upstream.Close()
	}()

	_ = client.SetWriteDeadline(time.Now().Add(p.headTimeout))
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})

	relayBidirectional(client, reader, upstream, p.idleTimeout)
}

func (p *EgressProxy) handleHTTP(client net.Conn, reader *bufio.Reader, method, target string, headers []string) {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		_ = writeProxyError(client, http.StatusBadRequest, "Invalid proxy URL")
		return
	}
	host := strings.TrimRight(parsed.Hostname(), ".")
	defaultPort := 80
	if parsed.Scheme == "https" {
		defaultPort = 443
	}
	port := defaultPort
	if rawPort := parsed.Port(); rawPort != "" {
		parsedPort, pErr := strconv.Atoi(rawPort)
		if pErr != nil || parsedPort < 1 || parsedPort > 65535 {
			_ = writeProxyError(client, http.StatusBadRequest, "Invalid target port")
			return
		}
		port = parsedPort
	}

	if status, msg := validateHTTPRequestHostHeaders(headers, host, port, defaultPort); status != 0 {
		_ = writeProxyError(client, status, msg)
		return
	}

	if decision := evaluateEgressHost(p.policy, host, p.allowLoopbackForTest); decision != DecisionAllowed {
		_ = writeProxyError(client, http.StatusForbidden, "Blocked by Manvi egress policy ("+string(decision)+")")
		return
	}
	addrs, decision, err := p.resolveAndValidateAddrs(host)
	if err != nil {
		if decision != DecisionAllowed {
			_ = writeProxyError(client, http.StatusForbidden, "Blocked by Manvi egress policy ("+string(decision)+")")
		} else {
			_ = writeProxyError(client, http.StatusBadGateway, "DNS resolution failed")
		}
		return
	}

	upstream, err := p.dialValidatedAddrs(addrs, port)
	if err != nil {
		_ = writeProxyError(client, http.StatusBadGateway, "Upstream connection failed")
		return
	}
	if !p.trackConn(upstream) {
		_ = upstream.Close()
		return
	}
	defer func() {
		p.untrackConn(upstream)
		_ = upstream.Close()
	}()

	reqURI := parsed.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}
	var headBuf strings.Builder
	headBuf.WriteString(method)
	headBuf.WriteByte(' ')
	headBuf.WriteString(reqURI)
	headBuf.WriteString(" HTTP/1.1\r\n")
	headBuf.WriteString("Host: ")
	headBuf.WriteString(parsed.Host)
	headBuf.WriteString("\r\n")
	for _, hline := range headers {
		name, _, ok := strings.Cut(hline, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "proxy-connection", "proxy-authorization", "connection", "keep-alive", "te", "trailer", "upgrade", "host":
			continue
		}
		headBuf.WriteString(hline)
		headBuf.WriteString("\r\n")
	}
	headBuf.WriteString("Connection: close\r\n\r\n")

	_ = upstream.SetWriteDeadline(time.Now().Add(p.headTimeout))
	if _, err := io.WriteString(upstream, headBuf.String()); err != nil {
		return
	}
	_ = upstream.SetDeadline(time.Time{})

	relayBidirectional(client, reader, upstream, p.idleTimeout)
}

func (p *EgressProxy) resolveAndValidateAddrs(host string) ([]netip.Addr, EgressDecision, error) {
	rCtx, cancel := context.WithTimeout(p.ctx, p.dialTimeout)
	defer cancel()

	addrs, err := p.resolver(rCtx, strings.TrimRight(strings.TrimSpace(host), "."))
	if err != nil {
		return nil, DecisionAllowed, err
	}
	if len(addrs) == 0 {
		return nil, DecisionAllowed, errors.New("sandbox: DNS returned no addresses")
	}
	for _, ip := range addrs {
		unmapped := ip.Unmap()
		if p.allowLoopbackForTest && unmapped.IsLoopback() {
			continue
		}
		if IsBlockedResolvedIP(unmapped) {
			if isMetadataIP(unmapped) {
				return nil, DecisionBlockedMetadataSSRF, fmt.Errorf("sandbox: blocked resolved metadata IP %s", unmapped)
			}
			return nil, DecisionBlockedRawIP, fmt.Errorf("sandbox: blocked resolved private/local IP %s", unmapped)
		}
	}
	return addrs, DecisionAllowed, nil
}

func (p *EgressProxy) dialValidatedAddrs(addrs []netip.Addr, port int) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: p.dialTimeout}
	portStr := strconv.Itoa(port)
	var lastErr error
	for _, ip := range addrs {
		dCtx, cancel := context.WithTimeout(p.ctx, p.dialTimeout)
		conn, err := dialer.DialContext(dCtx, "tcp", net.JoinHostPort(ip.Unmap().String(), portStr))
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("sandbox: no addresses to dial")
	}
	return nil, lastErr
}

func isMetadataIP(ip netip.Addr) bool {
	if ip.Is4() {
		o := ip.As4()
		return (o[0] == 169 && o[1] == 254) || (o[0] == 100 && o[1] == 100 && o[2] == 100 && o[3] == 200)
	}
	return ip.String() == "fd00:ec2::254"
}

func validateHTTPRequestHostHeaders(headers []string, targetHost string, targetPort, defaultPort int) (int, string) {
	var hostValues []string
	for _, hline := range headers {
		name, value, ok := strings.Cut(hline, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(name), "host") {
			hostValues = append(hostValues, value)
		}
	}
	if len(hostValues) > 1 {
		return http.StatusBadRequest, "Duplicate Host header"
	}
	if len(hostValues) == 0 {
		return 0, ""
	}
	hdrHost, hdrPort, ok := parseHostHeaderValue(hostValues[0], defaultPort)
	if !ok {
		return http.StatusBadRequest, "Invalid Host header"
	}
	wantHost := strings.ToLower(strings.TrimRight(targetHost, "."))
	if hdrHost != wantHost || hdrPort != targetPort {
		return http.StatusForbidden, "Blocked by Manvi egress policy (mismatched Host header)"
	}
	return 0, ""
}

func parseHostHeaderValue(raw string, defaultPort int) (string, int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t/@?\\") {
		return "", 0, false
	}

	var host string
	port := defaultPort

	if strings.HasPrefix(trimmed, "[") {
		if strings.HasSuffix(trimmed, "]") {
			host = trimmed[1 : len(trimmed)-1]
		} else {
			h, portStr, err := net.SplitHostPort(trimmed)
			if err != nil || !isAllASCIIDigits(portStr) {
				return "", 0, false
			}
			p, err := strconv.Atoi(portStr)
			if err != nil || p < 1 || p > 65535 {
				return "", 0, false
			}
			host = h
			port = p
		}
	} else {
		switch strings.Count(trimmed, ":") {
		case 0:
			host = trimmed
		case 1:
			h, portStr, err := net.SplitHostPort(trimmed)
			if err != nil || !isAllASCIIDigits(portStr) {
				return "", 0, false
			}
			p, err := strconv.Atoi(portStr)
			if err != nil || p < 1 || p > 65535 {
				return "", 0, false
			}
			host = h
			port = p
		default:
			return "", 0, false
		}
	}

	host = strings.ToLower(strings.TrimRight(host, "."))
	if host == "" {
		return "", 0, false
	}
	return host, port, true
}

func splitConnectTarget(target string) (string, int, error) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return "", 0, errors.New("empty target")
	}
	host, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		// Allow host without explicit port (defaults to 443), unless malformed bracketed IPv6.
		if strings.HasPrefix(trimmed, "[") && !strings.HasSuffix(trimmed, "]") {
			return "", 0, err
		}
		return strings.Trim(trimmed, "[]"), 443, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, errors.New("invalid port")
	}
	if strings.TrimSpace(host) == "" {
		return "", 0, errors.New("empty host")
	}
	return host, port, nil
}

func readBoundedRequestHead(conn net.Conn, reader *bufio.Reader, timeout time.Duration, maxBytes int) ([]string, error) {
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	var lines []string
	total := 0
	for {
		remaining := maxBytes - total
		if remaining <= 0 {
			return nil, errHeaderTooLarge
		}
		line, n, err := readBoundedLine(reader, remaining)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return nil, errHeaderTimeout
			}
			return nil, err
		}
		total += n
		if line == "\r\n" || line == "\n" {
			return lines, nil
		}
		lines = append(lines, strings.TrimRight(line, "\r\n"))
	}
}

func readBoundedLine(r *bufio.Reader, limit int) (string, int, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > limit {
			return "", 0, errHeaderTooLarge
		}
		buf = append(buf, frag...)
		if err == nil {
			return string(buf), len(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return "", 0, io.EOF
			}
			return string(buf), len(buf), nil
		}
		return "", 0, err
	}
}

func writeProxyError(conn net.Conn, status int, body string) error {
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	resp := fmt.Sprintf(
		"HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status,
		http.StatusText(status),
		len(body),
		body,
	)
	_, err := io.WriteString(conn, resp)
	return err
}

func (d *deadlineConn) Read(b []byte) (int, error) {
	if d.idleTimeout > 0 {
		_ = d.Conn.SetReadDeadline(time.Now().Add(d.idleTimeout))
	}
	return d.Conn.Read(b)
}

func (d *deadlineConn) Write(b []byte) (int, error) {
	if d.idleTimeout > 0 {
		_ = d.Conn.SetWriteDeadline(time.Now().Add(d.idleTimeout))
	}
	return d.Conn.Write(b)
}

func relayBidirectional(client net.Conn, clientReader *bufio.Reader, upstream net.Conn, idleTimeout time.Duration) {
	cWrap := &deadlineConn{Conn: client, idleTimeout: idleTimeout}
	uWrap := &deadlineConn{Conn: upstream, idleTimeout: idleTimeout}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		if buffered := clientReader.Buffered(); buffered > 0 {
			if peeked, err := clientReader.Peek(buffered); err == nil {
				if _, wErr := uWrap.Write(peeked); wErr != nil {
					closeWrite(upstream)
					return
				}
				_, _ = clientReader.Discard(buffered)
			}
		}
		_, _ = io.Copy(uWrap, cWrap)
		closeWrite(upstream)
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(cWrap, uWrap)
		closeWrite(client)
	}()

	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}
