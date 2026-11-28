package egress

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func testResolveToLoopback(allowedHosts ...string) func(context.Context, string) ([]netip.Addr, error) {
	set := make(map[string]bool, len(allowedHosts))
	for _, h := range allowedHosts {
		set[strings.ToLower(h)] = true
	}
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		if set[strings.ToLower(host)] {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			return []netip.Addr{addr}, nil
		}
		return nil, fmt.Errorf("no test DNS record for %s", host)
	}
}

// allowOnlyTestAddr permits only loopback in tests so 169.254.169.254,
// 100.100.100.200, RFC1918, and all other SSRF targets stay strictly blocked.
func allowLoopbackOnlyForTest(addr netip.Addr) (string, bool) {
	if addr.Unmap() == netip.MustParseAddr("127.0.0.1") {
		return "", false
	}
	return blockedAddr(addr)
}

func TestEgressBlocksRawIPsAndCloudMetadataSSRF(t *testing.T) {
	audit := NewAuditLogger(nil, 64)
	p := NewProxy(Policy{
		Mode:           ModeAllowlist,
		AllowedDomains: []string{"api.anthropic.com"},
		DenyRawIPs:     true,
	}, nil, audit)
	p.resolve = testResolveToLoopback("api.anthropic.com", "evil-rebind.example")

	addr, err := p.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	proxyURL, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}

	targets := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://127.0.0.1:8080/secret",
		"http://10.0.0.1/internal",
		"http://2130706433/decimal-loopback",
		"http://0x7f.1/hex-loopback",
		"http://[::1]:8080/ipv6-loopback",
		"http://[::ffff:169.254.169.254]/mapped-imds",
		"http://not-allowed.example.com/",
		"http://evil-api.anthropic.com.attacker.test/",
	}
	for _, target := range targets {
		resp, reqErr := client.Get(target)
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("GET %s returned status %d, want 403", target, resp.StatusCode)
			}
		}
	}

	// CONNECT to raw IP / metadata / unallowed domain must also fail with 403.
	for _, connectTarget := range []string{
		"169.254.169.254:80",
		"100.100.100.200:80",
		"127.0.0.1:443",
		"evil.example.com:443",
	} {
		conn, dialErr := net.Dial("tcp", addr)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", connectTarget, connectTarget)
		br := bufio.NewReader(conn)
		resp, readErr := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		_ = conn.Close()
		if readErr != nil {
			t.Fatalf("CONNECT %s read error: %v", connectTarget, readErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("CONNECT %s status = %d, want 403", connectTarget, resp.StatusCode)
		}
	}

	// DNS rebinding: domain on allowlist resolving to 169.254.169.254 must be blocked.
	p2 := NewProxy(Policy{
		Mode:           ModeAllowlist,
		AllowedDomains: []string{"rebind.example.com"},
		DenyRawIPs:     true,
	}, nil, audit)
	p2.resolve = func(_ context.Context, _ string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	}
	addr2, err := p2.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p2.Close(context.Background()) })
	p2URL, _ := url.Parse("http://" + addr2)
	c2 := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(p2URL)}}
	resp, err := c2.Get("http://rebind.example.com/latest/meta-data/")
	if err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("rebound IMDS status = %d, want 403", resp.StatusCode)
		}
	}

	events := audit.Events()
	if len(events) < len(targets)+4 {
		t.Fatalf("expected at least %d audit events, got %d", len(targets)+4, len(events))
	}
	for _, ev := range events {
		if ev.Decision != "deny" {
			t.Errorf("expected deny decision, got %+v", ev)
		}
	}
}

func TestEgressCredentialInjectionOriginBound(t *testing.T) {
	const realSecret = "sk-ant-real-secret-value-9999"

	var gotAuthAllowed string
	var gotAuthEvil string
	allowedUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthAllowed = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok-allowed")
	}))
	defer allowedUpstream.Close()

	evilUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthEvil = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok-evil")
	}))
	defer evilUpstream.Close()

	allowedParsed, _ := url.Parse(allowedUpstream.URL)
	evilParsed, _ := url.Parse(evilUpstream.URL)

	boundOrigin := "http://api.anthropic.com:" + allowedParsed.Port()
	evilOrigin := "http://evil.example.com:" + evilParsed.Port()

	creds := NewCredentialStore()
	if err := creds.Bind(CredentialBinding{
		ID:          "anthropic",
		Origin:      boundOrigin,
		Secret:      credentials.NewSecret(realSecret, "test-env"),
		HeaderNames: []string{"Authorization", "x-api-key"},
	}); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(t.TempDir(), "egress-audit.jsonl")
	audit, err := NewAuditFileLogger(logPath, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audit.Close() })

	p := NewProxy(Policy{
		Mode:           ModeAllowlist,
		AllowedDomains: []string{"api.anthropic.com", "evil.example.com"},
		DenyRawIPs:     true,
	}, creds, audit)
	p.resolve = testResolveToLoopback("api.anthropic.com", "evil.example.com")
	p.blocked = allowLoopbackOnlyForTest

	addr, err := p.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	proxyURL, _ := url.Parse("http://" + addr)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	placeholder := PlaceholderFor("anthropic")

	// 1. Exact bound origin receives the real credential.
	req1, err := http.NewRequestWithContext(context.Background(), http.MethodGet, boundOrigin+"/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req1.Header.Set("Authorization", "Bearer "+placeholder)
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(io.LimitReader(resp1.Body, 4096))
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || string(body1) != "ok-allowed" {
		t.Fatalf("allowed request failed: status=%d body=%q", resp1.StatusCode, body1)
	}
	if gotAuthAllowed != "Bearer "+realSecret {
		t.Fatalf("expected real secret injected on exact bound origin, got %q", gotAuthAllowed)
	}

	// 2. Different origin (even on allowlist!) carrying the placeholder is refused and NEVER gets the secret.
	req2, err := http.NewRequestWithContext(context.Background(), http.MethodGet, evilOrigin+"/steal", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Authorization", "Bearer "+placeholder)
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin placeholder request status = %d, want 403", resp2.StatusCode)
	}
	if gotAuthEvil != "" {
		t.Fatalf("evil upstream received Authorization header %q", gotAuthEvil)
	}

	// 3. Gateway path /proxy/anthropic/v1/messages injects real credential and targets exact bound origin.
	gotAuthAllowed = ""
	gwReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/proxy/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	gwReq.Header.Set("Authorization", "Bearer "+placeholder)
	gwResp, err := http.DefaultClient.Do(gwReq)
	if err != nil {
		t.Fatal(err)
	}
	gwBody, _ := io.ReadAll(io.LimitReader(gwResp.Body, 4096))
	_ = gwResp.Body.Close()
	if gwResp.StatusCode != http.StatusOK || string(gwBody) != "ok-allowed" {
		t.Fatalf("gateway request failed: status=%d body=%q", gwResp.StatusCode, gwBody)
	}
	if gotAuthAllowed != "Bearer "+realSecret {
		t.Fatalf("gateway request did not inject real secret, got %q", gotAuthAllowed)
	}

	// 4. Audit JSONL must never leak the real secret value.
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawLog, []byte(realSecret)) {
		t.Fatal("real secret leaked into egress audit log")
	}
	if !bytes.Contains(rawLog, []byte(`"credential_injected":"anthropic"`)) {
		t.Fatalf("expected credential_injected binding id in audit log, got:\n%s", rawLog)
	}
	if !bytes.Contains(rawLog, []byte(`"reason":"credential_origin_mismatch"`)) {
		t.Fatalf("expected credential_origin_mismatch in audit log, got:\n%s", rawLog)
	}
}

func TestEgressConnectTunnelAllowlist(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	_, echoPort, _ := net.SplitHostPort(echoLn.Addr().String())

	go func() {
		for {
			c, aErr := echoLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	p := NewProxy(Policy{
		Mode:           ModeAllowlist,
		AllowedDomains: []string{"github.com"},
		DenyRawIPs:     true,
	}, nil, NewAuditLogger(nil, 16))
	p.resolve = testResolveToLoopback("api.github.com")
	p.blocked = allowLoopbackOnlyForTest

	addr, err := p.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	target := "api.github.com:" + echoPort
	_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}

	_, _ = io.WriteString(conn, "hello-tunnel\n")
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line != "hello-tunnel\n" {
		t.Fatalf("tunnel echo = %q, want hello-tunnel", line)
	}
}

func TestEgressDenyAllAndWildcardIgnored(t *testing.T) {
	p := NewProxy(Policy{
		Mode:           ModeAllowlist,
		AllowedDomains: []string{"*"},
		DenyRawIPs:     true,
	}, nil, nil)
	if len(p.allowed) != 0 {
		t.Fatalf("wildcard domain should be ignored, got %v", p.allowed)
	}
	if _, status, _, err := p.authorizeTarget(context.Background(), "example.com"); err == nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 when allowlist is empty, got status=%d err=%v", status, err)
	}

	pDeny := NewProxy(Policy{}, nil, nil) // empty mode fails closed as ModeDenyAll
	if pDeny.policy.Mode != ModeDenyAll {
		t.Fatalf("empty mode = %q, want %q", pDeny.policy.Mode, ModeDenyAll)
	}
	if _, status, _, err := pDeny.authorizeTarget(context.Background(), "example.com"); err == nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 in deny_all mode, got status=%d err=%v", status, err)
	}
}
