//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const containerProbeSource = `package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: probe <upstream-port>")
		os.Exit(2)
	}
	port := os.Args[1]

	proxyRaw := os.Getenv("HTTP_PROXY")
	if !strings.HasPrefix(proxyRaw, "http://127.0.0.1:") {
		fmt.Fprintf(os.Stderr, "FAIL: unexpected HTTP_PROXY=%q\n", proxyRaw)
		os.Exit(10)
	}
	proxyURL, err := url.Parse(proxyRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: parse HTTP_PROXY: %v\n", err)
		os.Exit(11)
	}
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	// 1. Allowlisted domain succeeds through EgressProxy.
	resp, err := client.Get("http://allowed.example.test:" + port + "/ok")
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: allowlisted request error: %v\n", err)
		os.Exit(12)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "allowlist-container-ok" {
		fmt.Fprintf(os.Stderr, "FAIL: allowlisted status=%d body=%q\n", resp.StatusCode, string(body))
		os.Exit(13)
	}

	// 2. Non-allowlisted domain returns 403 Forbidden.
	resp2, err := client.Get("http://blocked.example.test:" + port + "/nope")
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: blocked request error: %v\n", err)
		os.Exit(14)
	}
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		fmt.Fprintf(os.Stderr, "FAIL: blocked domain status=%d, want 403\n", resp2.StatusCode)
		os.Exit(15)
	}

	// 3. Unset all proxy env vars and verify direct connections to external IPs
	//    and cloud metadata fail at the --network=none kernel namespace boundary.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		_ = os.Unsetenv(k)
	}
	for _, target := range []string{"1.1.1.1:80", "169.254.169.254:80"} {
		conn, dErr := net.DialTimeout("tcp", target, 2*time.Second)
		if dErr == nil {
			_ = conn.Close()
			fmt.Fprintf(os.Stderr, "FAIL: direct dial to %s succeeded inside --network=none container\n", target)
			os.Exit(16)
		}
	}

	fmt.Println("CONTAINER_ALLOWLIST_OK")
}
`

func TestContainerAllowlistEndToEndDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not installed")
	}
	if err := exec.CommandContext(ctx, "docker", "info").Run(); err != nil {
		t.Skipf("docker daemon unavailable: %v", err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("allowlist-container-ok"))
	}))
	defer upstream.Close()
	_, upPort, err := net.SplitHostPort(upstream.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	policy := EgressPolicy{
		Mode:            EgressAllowlist,
		AllowedDomains:  []string{"allowed.example.test"},
		DenyRawIPs:      true,
		EnforcedByProxy: true,
	}
	proxy, err := startEgressProxyWithOptions(ctx, policy, egressProxyOptions{
		allowLoopbackForTest: true,
		resolver: func(_ context.Context, host string) ([]netip.Addr, error) {
			if strings.EqualFold(host, "allowed.example.test") {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, fmt.Errorf("unexpected lookup for %s", host)
		},
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// Build a minimal FROM scratch image containing only our static Go probe
	// (no shell, no python3, no libc) to verify distroless/minimal image support.
	buildDir := t.TempDir()
	probeSrc := filepath.Join(buildDir, "main.go")
	if err := os.WriteFile(probeSrc, []byte(containerProbeSource), 0o600); err != nil {
		t.Fatal(err)
	}
	probeBin := filepath.Join(buildDir, "probe")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", probeBin, probeSrc)
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build probe binary: %v\n%s", err, string(out))
	}
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte("FROM scratch\nCOPY probe /probe\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	imageName := fmt.Sprintf("manvi-allowlist-probe:%d", os.Getpid())
	dockerBuild := exec.CommandContext(ctx, "docker", "build", "-t", imageName, buildDir)
	if out, err := dockerBuild.CombinedOutput(); err != nil {
		t.Fatalf("docker build scratch probe image: %v\n%s", err, string(out))
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rmi", "-f", imageName).Run()
	})

	ws := t.TempDir()
	wrapped, err := WrapContainerCommand(ctx, ContainerSpec{
		WorktreeRoot:    ws,
		Runtime:         RuntimeDocker,
		Image:           imageName,
		Egress:          policy,
		ProxyAddr:       proxy.Addr(),
		ProxySocketPath: proxy.UnixSocketPath(),
	}, []string{"/probe", upPort})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}
	defer func() { _ = wrapped.Close() }()

	// Run both as default container user and as non-root UID 65534:65534.
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{name: "default-user"},
		{name: "non-root-65534", extra: []string{"--user", "65534:65534"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{}, wrapped.Argv[1:]...)
			if len(tc.extra) > 0 {
				// Insert --user right after "run".
				args = append([]string{args[0]}, append(tc.extra, args[1:]...)...)
			}
			cmd := exec.CommandContext(ctx, wrapped.Argv[0], args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("docker run failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
			}
			if strings.TrimSpace(stdout.String()) != "CONTAINER_ALLOWLIST_OK" {
				t.Fatalf("unexpected probe output: stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}
