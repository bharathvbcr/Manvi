package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Mode selects the proxy's outbound policy.
type Mode string

const (
	ModeDenyAll   Mode = "deny_all"
	ModeAllowlist Mode = "allowlist"
	ModeOpen      Mode = "open"

	defaultDialTimeout    = 10 * time.Second
	defaultRequestTimeout = 30 * time.Second
	gatewayPrefix         = "/proxy/"
)

// Policy configures outbound domain filtering and SSRF protections.
type Policy struct {
	Mode           Mode
	AllowedDomains []string
	DenyRawIPs     bool
}

// Proxy is a host-side HTTP and HTTPS CONNECT proxy with domain allowlisting,
// raw-IP and SSRF blocking, DNS-pinned dialing, origin-bound credential
// injection, and JSONL audit logging.
type Proxy struct {
	policy      Policy
	allowed     []string
	credentials *CredentialStore
	audit       *AuditLogger
	httpClient  *http.Client

	// Replaceable in package-internal tests only so tests can serve against
	// loopback httptest servers without weakening production SSRF rules.
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	blocked func(netip.Addr) (string, bool)

	mu       sync.Mutex
	listener net.Listener
	server   *http.Server
}

var reservedPrefixes = []struct {
	prefix netip.Prefix
	reason string
}{
	{netip.MustParsePrefix("0.0.0.0/8"), `"this network" — 0.x.y.z reaches the local host`},
	{netip.MustParsePrefix("100.64.0.0/10"), "carrier-grade NAT / cloud metadata (100.100.100.200)"},
	{netip.MustParsePrefix("192.0.0.0/24"), "IETF protocol assignments"},
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation range"},
	{netip.MustParsePrefix("192.88.99.0/24"), "deprecated 6to4 relay anycast"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking range"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation range"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation range"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"},
	{netip.MustParsePrefix("::/96"), "IPv4-compatible or unspecified"},
	{netip.MustParsePrefix("::ffff:0:0/96"), "IPv4-mapped IPv6"},
	{netip.MustParsePrefix("64:ff9b::/96"), "NAT64"},
	{netip.MustParsePrefix("64:ff9b:1::/48"), "local-use NAT64"},
	{netip.MustParsePrefix("2002::/16"), "6to4"},
	{netip.MustParsePrefix("2001::/23"), "IETF protocol assignments"},
	{netip.MustParsePrefix("2001:db8::/32"), "documentation range"},
	{netip.MustParsePrefix("3fff::/20"), "documentation range"},
	{netip.MustParsePrefix("100::/64"), "discard-only"},
	{netip.MustParsePrefix("5f00::/16"), "segment-routing SIDs"},
	{netip.MustParsePrefix("fec0::/10"), "deprecated site-local"},
}

// NewProxy constructs a Proxy enforcing policy. Unknown or empty Mode fails
// closed as ModeDenyAll. Wildcard "*" domain entries are ignored so an
// allowlist can never silently widen to open.
func NewProxy(policy Policy, creds *CredentialStore, audit *AuditLogger) *Proxy {
	switch policy.Mode {
	case ModeDenyAll, ModeAllowlist, ModeOpen:
	default:
		policy.Mode = ModeDenyAll
	}
	var allowed []string
	for _, d := range policy.AllowedDomains {
		clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "*.")
		clean = strings.TrimSuffix(clean, ".")
		if clean == "" || clean == "*" || strings.ContainsAny(clean, " \t\r\n/:") {
			continue
		}
		allowed = append(allowed, clean)
	}
	if creds == nil {
		creds = NewCredentialStore()
	}
	p := &Proxy{
		policy:      policy,
		allowed:     allowed,
		credentials: creds,
		audit:       audit,
		resolve:     systemResolve,
		blocked:     blockedAddr,
	}
	p.httpClient = &http.Client{
		Timeout: defaultRequestTimeout,
		Transport: &http.Transport{
			DialContext:           p.dialVetted,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			Proxy:                 nil,
		},
		// Proxies must return redirects to the client rather than following them
		// internally, so each hop is subject to client/proxy policy.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return p
}

// Start binds the proxy on addr (e.g. "127.0.0.1:0") and begins serving.
func (p *Proxy) Start(addr string) (string, error) {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
	}
	p.mu.Lock()
	p.listener = ln
	p.server = srv
	p.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

// Addr returns the bound listener address once Start has succeeded, or "".
func (p *Proxy) Addr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

// Close shuts down the proxy server.
func (p *Proxy) Close(ctx context.Context) error {
	p.mu.Lock()
	srv := p.server
	p.server = nil
	p.listener = nil
	p.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// ServeHTTP handles HTTP forward-proxy requests, HTTPS CONNECT tunnels, and
// origin-bound credential gateway requests (/proxy/<binding-id>/...).
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := splitConnectHostPort(r.Host)
	if err != nil {
		p.deny(w, r.Method, r.Host, "", "", http.StatusBadRequest, "malformed_connect_target", err.Error())
		return
	}

	reason, status, addrs, err := p.authorizeTarget(r.Context(), host)
	if err != nil {
		p.deny(w, r.Method, host, port, "", status, reason, err.Error())
		return
	}

	conn, err := p.dialAddrs(r.Context(), addrs, port)
	if err != nil {
		p.deny(w, r.Method, host, port, "", http.StatusBadGateway, "upstream_dial_failed", err.Error())
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = conn.Close()
		p.deny(w, r.Method, host, port, "", http.StatusInternalServerError, "hijack_unsupported", "response writer does not support hijacking")
		return
	}

	clientConn, bufRW, err := hijacker.Hijack()
	if err != nil {
		_ = conn.Close()
		_ = p.audit.Record(AuditEvent{
			Method:     r.Method,
			Host:       host,
			Port:       port,
			Decision:   "deny",
			Reason:     "hijack_failed",
			StatusCode: http.StatusInternalServerError,
		})
		return
	}

	_ = p.audit.Record(AuditEvent{
		Method:     r.Method,
		Host:       host,
		Port:       port,
		Decision:   "allow",
		Reason:     reason,
		StatusCode: http.StatusOK,
	})

	_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	if bufRW != nil && bufRW.Reader.Buffered() > 0 {
		buffered := make([]byte, bufRW.Reader.Buffered())
		if n, rErr := bufRW.Reader.Read(buffered); rErr == nil && n > 0 {
			_, _ = conn.Write(buffered[:n])
		}
	}

	relayBidirectional(clientConn, conn)
}

func (p *Proxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	targetURL, err := p.resolveHTTPTarget(r)
	if err != nil {
		p.deny(w, r.Method, r.Host, "", "", http.StatusBadRequest, "invalid_request_target", err.Error())
		return
	}

	if targetURL.User != nil {
		p.deny(w, r.Method, targetURL.Hostname(), targetURL.Port(), originFromURL(targetURL),
			http.StatusForbidden, "embedded_url_credentials_blocked", "credentials in URL are forbidden")
		return
	}

	host := strings.ToLower(targetURL.Hostname())
	port := targetURL.Port()
	if port == "" {
		if strings.EqualFold(targetURL.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	origin := originFromURL(targetURL)

	reason, status, _, err := p.authorizeTarget(r.Context(), host)
	if err != nil {
		p.deny(w, r.Method, host, port, origin, status, reason, err.Error())
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.URL = targetURL
	outReq.Host = targetURL.Host
	stripHopByHopHeaders(outReq.Header)

	injectedID, err := p.credentials.InjectHeaders(outReq.Header, origin)
	if err != nil {
		p.deny(w, r.Method, host, port, origin, http.StatusForbidden, "credential_origin_mismatch", err.Error())
		return
	}

	resp, err := p.httpClient.Do(outReq)
	if err != nil {
		p.deny(w, r.Method, host, port, origin, http.StatusBadGateway, "upstream_request_failed", err.Error())
		return
	}
	defer resp.Body.Close()

	_ = p.audit.Record(AuditEvent{
		Method:             r.Method,
		Host:               host,
		Port:               port,
		Origin:             origin,
		Decision:           "allow",
		Reason:             reason,
		CredentialInjected: injectedID,
		StatusCode:         resp.StatusCode,
	})

	copyHeader(w.Header(), resp.Header)
	stripHopByHopHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) resolveHTTPTarget(r *http.Request) (*url.URL, error) {
	if r.URL != nil && r.URL.IsAbs() {
		scheme := strings.ToLower(r.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("unsupported URL scheme %q", r.URL.Scheme)
		}
		cp := *r.URL
		return &cp, nil
	}
	if r.URL != nil && strings.HasPrefix(r.URL.Path, gatewayPrefix) {
		rest := strings.TrimPrefix(r.URL.Path, gatewayPrefix)
		bindingID, subPath, hasSub := strings.Cut(rest, "/")
		if bindingID == "" {
			return nil, errors.New("missing credential binding id in /proxy/<id> path")
		}
		base, ok := p.credentials.TargetOrigin(bindingID)
		if !ok {
			return nil, fmt.Errorf("unknown credential binding %q", bindingID)
		}
		cp := *base
		if hasSub {
			cp.Path = "/" + subPath
		} else {
			cp.Path = "/"
		}
		cp.RawQuery = r.URL.RawQuery
		return &cp, nil
	}
	return nil, errors.New("proxy request must use an absolute http/https URL or /proxy/<id>/ path")
}

func (p *Proxy) authorizeTarget(ctx context.Context, host string) (reason string, status int, addrs []netip.Addr, err error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return "empty_host", http.StatusBadRequest, nil, errors.New("egress: empty host")
	}

	if p.policy.Mode == ModeDenyAll {
		return "deny_all", http.StatusForbidden, nil, errors.New("egress: all outbound network traffic is denied")
	}

	if p.policy.DenyRawIPs && isIPOrNumericHost(host) {
		return "raw_ip_blocked", http.StatusForbidden, nil, fmt.Errorf("egress: raw IP literal %q is blocked", host)
	}

	if p.policy.Mode == ModeAllowlist {
		if !p.allowsDomain(host) {
			return "domain_not_allowed", http.StatusForbidden, nil, fmt.Errorf("egress: domain %q is not in allowlist", host)
		}
	}

	addrs, err = p.resolve(ctx, host)
	if err != nil {
		return "dns_resolution_failed", http.StatusBadGateway, nil, fmt.Errorf("egress: resolve %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return "dns_empty", http.StatusBadGateway, nil, fmt.Errorf("egress: %q resolved to no addresses", host)
	}
	for _, addr := range addrs {
		if blockReason, isBlocked := p.blocked(addr); isBlocked {
			return "ssrf_blocked_address", http.StatusForbidden, nil,
				fmt.Errorf("egress: %q resolves to blocked address %s (%s)", host, addr, blockReason)
		}
	}

	if p.policy.Mode == ModeAllowlist {
		return "allowlist_match", http.StatusOK, addrs, nil
	}
	return "open_mode", http.StatusOK, addrs, nil
}

func (p *Proxy) allowsDomain(host string) bool {
	for _, entry := range p.allowed {
		if host == entry || strings.HasSuffix(host, "."+entry) {
			return true
		}
	}
	return false
}

func (p *Proxy) dialVetted(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("egress: invalid dial target %q: %w", address, err)
	}
	if p.policy.DenyRawIPs && isIPOrNumericHost(host) {
		return nil, fmt.Errorf("egress: raw IP literal %q is blocked", host)
	}
	addrs, err := p.resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("egress: resolve %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("egress: %q resolved to no addresses", host)
	}
	for _, addr := range addrs {
		if reason, isBlocked := p.blocked(addr); isBlocked {
			return nil, fmt.Errorf("egress: %q resolves to blocked address %s (%s)", host, addr, reason)
		}
	}
	return p.dialAddrs(ctx, addrs, port)
}

func (p *Proxy) dialAddrs(ctx context.Context, addrs []netip.Addr, port string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: defaultDialTimeout}
	var lastErr error
	for _, addr := range addrs {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no addresses to dial")
	}
	return nil, lastErr
}

func (p *Proxy) deny(w http.ResponseWriter, method, host, port, origin string, status int, reason, msg string) {
	_ = p.audit.Record(AuditEvent{
		Method:     method,
		Host:       host,
		Port:       port,
		Origin:     origin,
		Decision:   "deny",
		Reason:     reason,
		StatusCode: status,
	})
	http.Error(w, msg, status)
}

func splitConnectHostPort(raw string) (string, string, error) {
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return "", "", err
	}
	if host == "" || port == "" {
		return "", "", errors.New("CONNECT target requires host:port")
	}
	return strings.ToLower(strings.TrimSuffix(host, ".")), port, nil
}

func isIPOrNumericHost(host string) bool {
	clean := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if clean == "" {
		return false
	}
	if _, err := netip.ParseAddr(clean); err == nil {
		return true
	}
	if strings.Contains(clean, ":") {
		return true
	}
	last := clean[strings.LastIndexByte(clean, '.')+1:]
	if last == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(last), "0x") {
		return true
	}
	for _, r := range last {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func systemResolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func blockedAddr(addr netip.Addr) (string, bool) {
	addr = addr.Unmap().WithZone("")
	switch {
	case !addr.IsValid():
		return "not a valid address", true
	case addr.IsUnspecified():
		return "unspecified address", true
	case addr.IsLoopback():
		return "loopback", true
	case addr.IsPrivate():
		return "private network", true
	case addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast():
		return "link-local / cloud metadata", true
	case addr.IsInterfaceLocalMulticast(), addr.IsMulticast():
		return "multicast", true
	}
	for _, blocked := range reservedPrefixes {
		if blocked.prefix.Contains(addr) {
			return blocked.reason, true
		}
	}
	return "", false
}

func stripHopByHopHeaders(h http.Header) {
	for _, k := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	} {
		h.Del(k)
	}
}

func copyHeader(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func relayBidirectional(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}
