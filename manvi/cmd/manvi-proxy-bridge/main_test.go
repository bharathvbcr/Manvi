package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestWithProxyEnvReplacesAllSixVars(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HTTP_PROXY=http://old.example:8080",
		"https_proxy=http://old.example:8080",
		"KEEP_ME=1",
	}
	got := withProxyEnv(base, "http://127.0.0.1:43210")
	m := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			m[k] = v
		}
	}
	if m["KEEP_ME"] != "1" || m["PATH"] != "/usr/bin" {
		t.Fatalf("unexpected non-proxy env: %v", m)
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if m[k] != "http://127.0.0.1:43210" {
			t.Errorf("%s = %q, want http://127.0.0.1:43210", k, m[k])
		}
	}
}

func TestRunUsageErrors(t *testing.T) {
	if code := run(nil); code != 2 {
		t.Errorf("run(nil) = %d, want 2", code)
	}
	if code := run([]string{"/tmp/p.sock", "--"}); code != 2 {
		t.Errorf("run(empty cmd after --) = %d, want 2", code)
	}
}

func TestRunBridgesToUnixSocketAndPropagatesExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket bridge is Linux/Unix only")
	}

	proxy, err := sandbox.StartEgressProxy(context.Background(), sandbox.EgressPolicy{
		Mode:           sandbox.EgressAllowlist,
		AllowedDomains: []string{"allowed.example.com"},
		DenyRawIPs:     true,
	})
	if err != nil {
		t.Fatalf("StartEgressProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	// Verify exit code propagation and that proxy env vars are exported to the child.
	if code := run([]string{proxy.UnixSocketPath(), "--", "sh", "-c", "test -n \"$HTTP_PROXY\" && test -n \"$HTTPS_PROXY\" && exit 42"}); code != 42 {
		t.Fatalf("run(exit 42) = %d, want 42", code)
	}

	// Self-exec this test binary as the child command so we can make a real HTTP
	// request over the child's HTTP_PROXY and verify EgressProxy returns 403 for
	// a non-allowlisted domain through the Unix socket bridge.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_PROXY_BRIDGE_CHILD_CHECK", "1")
	if code := run([]string{proxy.UnixSocketPath(), "--", exe, "-test.run=^TestProxyBridgeChildCheck$"}); code != 0 {
		t.Fatalf("child bridge HTTP check exited %d, want 0", code)
	}
}

func TestProxyBridgeChildCheck(t *testing.T) {
	if os.Getenv("MANVI_PROXY_BRIDGE_CHILD_CHECK") != "1" {
		return
	}
	proxyURLStr := os.Getenv("HTTP_PROXY")
	if !strings.HasPrefix(proxyURLStr, "http://127.0.0.1:") {
		t.Fatalf("HTTP_PROXY = %q, want http://127.0.0.1:<port>", proxyURLStr)
	}
	parsedProxy, err := url.Parse(proxyURLStr)
	if err != nil {
		t.Fatalf("parse HTTP_PROXY: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(parsedProxy)},
	}
	resp, err := client.Get("http://blocked.example.com/probe")
	if err != nil {
		t.Fatalf("GET via bridge: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked domain status = %d, want 403 Forbidden", resp.StatusCode)
	}
}
