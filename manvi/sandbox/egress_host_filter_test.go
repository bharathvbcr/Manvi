package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type rawHostCapturingListener struct {
	net.Listener
	onAccept    func()
	onHostCount func(int)
}

type rawHostCapturingConn struct {
	net.Conn
	onHostCount func(int)
	once        sync.Once
	buf         []byte
}

func (l *rawHostCapturingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.onAccept != nil {
		l.onAccept()
	}
	return &rawHostCapturingConn{Conn: c, onHostCount: l.onHostCount}, nil
}

func (c *rawHostCapturingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.buf = append(c.buf, p[:n]...)
		if idx := strings.Index(string(c.buf), "\r\n\r\n"); idx >= 0 {
			c.once.Do(func() {
				head := string(c.buf[:idx])
				count := 0
				for _, line := range strings.Split(head, "\r\n")[1:] {
					name, _, ok := strings.Cut(line, ":")
					if ok && strings.EqualFold(strings.TrimSpace(name), "host") {
						count++
					}
				}
				if c.onHostCount != nil {
					c.onHostCount(count)
				}
			})
		}
	}
	return n, err
}

func TestIsBlockedResolvedIPReservedIPv6AndBaselines(t *testing.T) {
	blocked := []struct {
		probe string
		addr  string
	}{
		{probe: "EG-01 SIIT IPv4-translated", addr: "::ffff:0:127.0.0.1"},
		{probe: "EG-01 SIIT IPv4-translated metadata", addr: "::ffff:0:169.254.169.254"},
		{probe: "EG-02 IETF/Teredo 2001::/23", addr: "2001::1"},
		{probe: "EG-02 Teredo embedded", addr: "2001:0:4136:e378:8000:63bf:3fff:fdd2"},
		{probe: "EG-03 deprecated site-local fec0::/10", addr: "fec0::1"},
		{probe: "EG-03 deprecated site-local zoned", addr: "fec0::1%eth0"},
		{probe: "EG-04 baseline IPv4-mapped loopback", addr: "::ffff:127.0.0.1"},
		{probe: "EG-05 baseline cloud metadata", addr: "169.254.169.254"},
	}
	for _, tc := range blocked {
		t.Run(tc.probe, func(t *testing.T) {
			ip := netip.MustParseAddr(tc.addr)
			if !IsBlockedResolvedIP(ip) {
				t.Errorf("IsBlockedResolvedIP(%s) [%s] = false, want true", tc.addr, tc.probe)
			}
		})
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}
	for _, raw := range allowed {
		t.Run("allowed/"+raw, func(t *testing.T) {
			ip := netip.MustParseAddr(raw)
			if IsBlockedResolvedIP(ip) {
				t.Errorf("IsBlockedResolvedIP(%s) = true, want false", raw)
			}
		})
	}
}

func TestEgressProxyBlocksResolvedReservedIPv6(t *testing.T) {
	cases := []struct {
		probe string
		addr  string
	}{
		{probe: "EG-01", addr: "::ffff:0:127.0.0.1"},
		{probe: "EG-02", addr: "2001::1"},
		{probe: "EG-03", addr: "fec0::1"},
	}
	for _, tc := range cases {
		t.Run(tc.probe+"_"+tc.addr, func(t *testing.T) {
			proxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
				Mode:           EgressAllowlist,
				AllowedDomains: []string{"allowed-cdn.example.com"},
				DenyRawIPs:     true,
			}, egressProxyOptions{
				resolver: func(_ context.Context, _ string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr(tc.addr)}, nil
				},
			})
			if err != nil {
				t.Fatalf("startEgressProxyWithOptions: %v", err)
			}
			defer func() { _ = proxy.Close() }()

			rawReq := "GET http://allowed-cdn.example.com/resource HTTP/1.1\r\nHost: allowed-cdn.example.com\r\n\r\n"
			status, body := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
			if status != http.StatusForbidden {
				t.Fatalf("%s (%s): status = %d, want 403 Forbidden (body=%q)", tc.probe, tc.addr, status, body)
			}
			if !strings.Contains(body, "Blocked by Manvi egress policy") {
				t.Errorf("%s (%s): body = %q, want egress policy denial", tc.probe, tc.addr, body)
			}
		})
	}
}

func TestValidateHTTPRequestHostHeadersDefaultPorts(t *testing.T) {
	cases := []struct {
		name        string
		headers     []string
		targetHost  string
		targetPort  int
		defaultPort int
		wantStatus  int
	}{
		{
			name:        "explicit_default_http_port_80_matches_implicit_80",
			headers:     []string{"Host: allowed-cdn.example.com:80"},
			targetHost:  "allowed-cdn.example.com",
			targetPort:  80,
			defaultPort: 80,
			wantStatus:  0,
		},
		{
			name:        "implicit_http_port_80_matches_explicit_80",
			headers:     []string{"Host: ALLOWED-CDN.EXAMPLE.COM."},
			targetHost:  "allowed-cdn.example.com",
			targetPort:  80,
			defaultPort: 80,
			wantStatus:  0,
		},
		{
			name:        "explicit_default_https_port_443_matches_implicit_443",
			headers:     []string{"Host: allowed-cdn.example.com:443"},
			targetHost:  "allowed-cdn.example.com",
			targetPort:  443,
			defaultPort: 443,
			wantStatus:  0,
		},
		{
			name:        "non_default_port_mismatch_rejected_403",
			headers:     []string{"Host: allowed-cdn.example.com:8080"},
			targetHost:  "allowed-cdn.example.com",
			targetPort:  80,
			defaultPort: 80,
			wantStatus:  http.StatusForbidden,
		},
		{
			name:        "ipv6_bracketed_host_matches",
			headers:     []string{"Host: [::1]:8080"},
			targetHost:  "::1",
			targetPort:  8080,
			defaultPort: 80,
			wantStatus:  0,
		},
		{
			name:        "duplicate_host_rejected_400",
			headers:     []string{"Host: allowed-cdn.example.com", "Host: allowed-cdn.example.com"},
			targetHost:  "allowed-cdn.example.com",
			targetPort:  80,
			defaultPort: 80,
			wantStatus:  http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotStatus, _ := validateHTTPRequestHostHeaders(tc.headers, tc.targetHost, tc.targetPort, tc.defaultPort)
			if gotStatus != tc.wantStatus {
				t.Fatalf("validateHTTPRequestHostHeaders() status = %d, want %d", gotStatus, tc.wantStatus)
			}
		})
	}
}

func TestEgressProxyHostHeaderValidationAndCanonicalization(t *testing.T) {
	var upstreamHits atomic.Int32
	var upstreamConns atomic.Int32
	var mu sync.Mutex
	var lastHost string
	var lastHostCount int

	upstreamLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	upstreamPort := upstreamLn.Addr().(*net.TCPAddr).Port

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		mu.Lock()
		lastHost = r.Host
		mu.Unlock()
		_, _ = io.WriteString(w, "OK:"+r.Host)
	}))
	srv.Listener = &rawHostCapturingListener{
		Listener: upstreamLn,
		onAccept: func() {
			upstreamConns.Add(1)
		},
		onHostCount: func(count int) {
			mu.Lock()
			lastHostCount = count
			mu.Unlock()
		},
	}
	srv.Start()
	defer srv.Close()

	var resolveCalls atomic.Int32
	proxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"allowed-cdn.example.com"},
		DenyRawIPs:     true,
	}, egressProxyOptions{
		allowLoopbackForTest: true,
		resolver: func(_ context.Context, host string) ([]netip.Addr, error) {
			resolveCalls.Add(1)
			if strings.EqualFold(host, "allowed-cdn.example.com") {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, fmt.Errorf("unexpected DNS lookup for %s", host)
		},
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	t.Run("EG-06_mismatched_host_default_port", func(t *testing.T) {
		beforeHits := upstreamHits.Load()
		beforeConns := upstreamConns.Load()
		beforeResolves := resolveCalls.Load()
		rawReq := "GET http://allowed-cdn.example.com/secret HTTP/1.1\r\n" +
			"Host: forbidden-tenant.example.com\r\n\r\n"
		status, _ := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		if status != http.StatusForbidden {
			t.Fatalf("EG-06 status = %d, want 403 Forbidden", status)
		}
		if upstreamHits.Load() != beforeHits || upstreamConns.Load() != beforeConns {
			t.Fatalf("EG-06 reached upstream (hits=%d, conns=%d), want 0", upstreamHits.Load()-beforeHits, upstreamConns.Load()-beforeConns)
		}
		if resolveCalls.Load() != beforeResolves {
			t.Fatalf("EG-06 triggered %d DNS lookups, want 0", resolveCalls.Load()-beforeResolves)
		}
	})

	t.Run("EG-06_mismatched_host_explicit_port", func(t *testing.T) {
		beforeHits := upstreamHits.Load()
		beforeConns := upstreamConns.Load()
		rawReq := fmt.Sprintf(
			"GET http://allowed-cdn.example.com:%d/secret HTTP/1.1\r\nHost: forbidden-tenant.example.com:%d\r\n\r\n",
			upstreamPort, upstreamPort,
		)
		status, _ := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		if status != http.StatusForbidden {
			t.Fatalf("mismatched Host status = %d, want 403 Forbidden", status)
		}
		if upstreamHits.Load() != beforeHits || upstreamConns.Load() != beforeConns {
			t.Fatalf("mismatched Host reached upstream (hits=%d, conns=%d), want 0", upstreamHits.Load()-beforeHits, upstreamConns.Load()-beforeConns)
		}
	})

	t.Run("mismatched_port_in_host_header", func(t *testing.T) {
		beforeHits := upstreamHits.Load()
		beforeConns := upstreamConns.Load()
		rawReq := fmt.Sprintf(
			"GET http://allowed-cdn.example.com:%d/secret HTTP/1.1\r\nHost: allowed-cdn.example.com:80\r\n\r\n",
			upstreamPort,
		)
		status, _ := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		if status != http.StatusForbidden {
			t.Fatalf("mismatched port status = %d, want 403 Forbidden", status)
		}
		if upstreamHits.Load() != beforeHits || upstreamConns.Load() != beforeConns {
			t.Fatalf("mismatched port reached upstream (hits=%d, conns=%d), want 0", upstreamHits.Load()-beforeHits, upstreamConns.Load()-beforeConns)
		}
	})

	t.Run("duplicate_host_headers_rejected_400", func(t *testing.T) {
		beforeHits := upstreamHits.Load()
		beforeConns := upstreamConns.Load()
		beforeResolves := resolveCalls.Load()
		rawReq := fmt.Sprintf(
			"GET http://allowed-cdn.example.com:%d/secret HTTP/1.1\r\n"+
				"Host: allowed-cdn.example.com:%d\r\n"+
				"Host: forbidden-tenant.example.com\r\n\r\n",
			upstreamPort, upstreamPort,
		)
		status, _ := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		if status != http.StatusBadRequest {
			t.Fatalf("duplicate Host status = %d, want 400 Bad Request", status)
		}
		if upstreamHits.Load() != beforeHits || upstreamConns.Load() != beforeConns {
			t.Fatalf("duplicate Host reached upstream (hits=%d, conns=%d), want 0", upstreamHits.Load()-beforeHits, upstreamConns.Load()-beforeConns)
		}
		if resolveCalls.Load() != beforeResolves {
			t.Fatalf("duplicate Host triggered %d DNS lookups, want 0", resolveCalls.Load()-beforeResolves)
		}
	})

	t.Run("duplicate_identical_host_headers_rejected_400", func(t *testing.T) {
		beforeHits := upstreamHits.Load()
		beforeConns := upstreamConns.Load()
		beforeResolves := resolveCalls.Load()
		rawReq := fmt.Sprintf(
			"GET http://allowed-cdn.example.com:%d/secret HTTP/1.1\r\n"+
				"Host: allowed-cdn.example.com:%d\r\n"+
				"host: allowed-cdn.example.com:%d\r\n\r\n",
			upstreamPort, upstreamPort, upstreamPort,
		)
		status, _ := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		if status != http.StatusBadRequest {
			t.Fatalf("duplicate identical Host status = %d, want 400 Bad Request", status)
		}
		if upstreamHits.Load() != beforeHits || upstreamConns.Load() != beforeConns {
			t.Fatalf("duplicate identical Host reached upstream (hits=%d, conns=%d), want 0", upstreamHits.Load()-beforeHits, upstreamConns.Load()-beforeConns)
		}
		if resolveCalls.Load() != beforeResolves {
			t.Fatalf("duplicate identical Host triggered %d DNS lookups, want 0", resolveCalls.Load()-beforeResolves)
		}
	})

	t.Run("malformed_host_header_rejected_400", func(t *testing.T) {
		for _, badHost := range []string{"", "allowed-cdn.example.com:notaport", "allowed-cdn.example.com@evil.com"} {
			beforeHits := upstreamHits.Load()
			beforeConns := upstreamConns.Load()
			rawReq := fmt.Sprintf(
				"GET http://allowed-cdn.example.com:%d/secret HTTP/1.1\r\nHost: %s\r\n\r\n",
				upstreamPort, badHost,
			)
			status, _ := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
			if status != http.StatusBadRequest {
				t.Fatalf("malformed Host %q status = %d, want 400 Bad Request", badHost, status)
			}
			if upstreamHits.Load() != beforeHits || upstreamConns.Load() != beforeConns {
				t.Fatalf("malformed Host %q reached upstream (hits=%d, conns=%d), want 0", badHost, upstreamHits.Load()-beforeHits, upstreamConns.Load()-beforeConns)
			}
		}
	})

	t.Run("valid_uppercase_and_trailing_dot_canonicalized", func(t *testing.T) {
		rawReq := fmt.Sprintf(
			"GET http://allowed-cdn.example.com:%d/ok HTTP/1.1\r\nHost: ALLOWED-CDN.EXAMPLE.COM.:%d\r\n\r\n",
			upstreamPort, upstreamPort,
		)
		status, body := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		wantHost := fmt.Sprintf("allowed-cdn.example.com:%d", upstreamPort)
		if status != http.StatusOK {
			t.Fatalf("uppercase/trailing-dot Host status = %d, want 200 OK (body=%q)", status, body)
		}
		mu.Lock()
		gotHost := lastHost
		gotCount := lastHostCount
		mu.Unlock()
		if gotHost != wantHost {
			t.Errorf("upstream Host = %q, want canonical %q", gotHost, wantHost)
		}
		if gotCount != 1 {
			t.Errorf("upstream wire Host header count = %d, want 1", gotCount)
		}
	})

	t.Run("valid_missing_host_header_synthesizes_canonical_host", func(t *testing.T) {
		rawReq := fmt.Sprintf("GET http://allowed-cdn.example.com:%d/no-host HTTP/1.1\r\n\r\n", upstreamPort)
		status, body := rawProxyRequestStatusAndBody(t, proxy.Addr(), rawReq)
		wantHost := fmt.Sprintf("allowed-cdn.example.com:%d", upstreamPort)
		if status != http.StatusOK {
			t.Fatalf("missing Host status = %d, want 200 OK (body=%q)", status, body)
		}
		mu.Lock()
		gotHost := lastHost
		gotCount := lastHostCount
		mu.Unlock()
		if gotHost != wantHost {
			t.Errorf("upstream Host = %q, want canonical %q", gotHost, wantHost)
		}
		if gotCount != 1 {
			t.Errorf("upstream wire Host header count = %d, want 1", gotCount)
		}
	})
}

func rawProxyRequestStatusAndBody(t *testing.T, addr, rawReq string) (int, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read proxy response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		t.Fatalf("read proxy response body: %v", err)
	}
	return resp.StatusCode, string(body)
}
