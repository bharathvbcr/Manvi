//go:build linux

package sandbox

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestLinuxAllowlistChildHelper runs inside the live Linux pasta+bwrap
// EgressAllowlist sandbox invoked by TestLinuxBwrapNetnsProxyBridgeLive.
func TestLinuxAllowlistChildHelper(t *testing.T) {
	if os.Getenv("MANVI_TEST_ALLOWLIST_CHILD") != "1" {
		return
	}

	proxyRaw := os.Getenv("HTTP_PROXY")
	if !strings.HasPrefix(proxyRaw, "http://127.0.0.1:") {
		t.Fatalf("HTTP_PROXY = %q, want http://127.0.0.1:<port>", proxyRaw)
	}
	for _, k := range []string{"HTTPS_PROXY", "ALL_PROXY"} {
		if got := os.Getenv(k); got != proxyRaw {
			t.Fatalf("%s = %q, want %q", k, got, proxyRaw)
		}
	}
	proxyURL, err := url.Parse(proxyRaw)
	if err != nil {
		t.Fatalf("parse HTTP_PROXY %q: %v", proxyRaw, err)
	}

	httpPort := os.Getenv("MANVI_TEST_HTTP_PORT")
	httpsPort := os.Getenv("MANVI_TEST_HTTPS_PORT")
	hostOnlyPort := os.Getenv("MANVI_TEST_HOST_ONLY_PORT")
	homeDir := os.Getenv("MANVI_TEST_HOME_DIR")

	// 1. socket(AF_UNIX, SOCK_STREAM) must fail with EACCES under --seccomp 3.
	if fd, sErr := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0); sErr == nil {
		_ = unix.Close(fd)
		t.Fatal("socket(AF_UNIX, SOCK_STREAM) unexpectedly succeeded in EgressAllowlist sandbox")
	} else if !errors.Is(sErr, unix.EACCES) {
		t.Fatalf("socket(AF_UNIX, SOCK_STREAM) err = %v, want EACCES", sErr)
	}

	// 2. Allowlisted plain HTTP succeeds via the namespace-routed egress proxy.
	httpClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := httpClient.Get("http://allowed.test:" + httpPort + "/ping")
	if err != nil {
		t.Fatalf("proxied HTTP GET failed: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "BWRAP_PASTA_HTTP_OK:/ping" {
		t.Fatalf("proxied HTTP GET = %d %q, want 200 BWRAP_PASTA_HTTP_OK:/ping", resp.StatusCode, body)
	}

	// 3. Allowlisted HTTPS CONNECT succeeds end-to-end via the proxy.
	httpsClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // #nosec G402 -- local httptest.NewTLSServer self-signed cert
			},
		},
		Timeout: 5 * time.Second,
	}
	tResp, err := httpsClient.Get("https://allowed.test:" + httpsPort + "/tls")
	if err != nil {
		t.Fatalf("proxied HTTPS CONNECT failed: %v", err)
	}
	tBody, _ := io.ReadAll(io.LimitReader(tResp.Body, 4096))
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK || string(tBody) != "BWRAP_PASTA_HTTPS_OK:/tls" {
		t.Fatalf("proxied HTTPS CONNECT = %d %q, want 200 BWRAP_PASTA_HTTPS_OK:/tls", tResp.StatusCode, tBody)
	}

	// 4. Non-allowlisted domain and metadata fail via proxy with 403.
	for _, blocked := range []string{
		"http://blocked.test:" + httpPort + "/",
		"http://169.254.169.254/latest/meta-data/",
	} {
		r, rErr := httpClient.Get(blocked)
		if rErr != nil {
			t.Fatalf("GET %s transport error: %v", blocked, rErr)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s status = %d, want 403 Forbidden", blocked, r.StatusCode)
		}
	}

	// 5. Direct TCP dial to another host loopback port must fail.
	if c, dErr := net.DialTimeout("tcp", "127.0.0.1:"+hostOnlyPort, time.Second); dErr == nil {
		_ = c.Close()
		t.Fatalf("direct TCP dial to host-only loopback port %s succeeded inside pasta netns", hostOnlyPort)
	}

	// 6. Direct TCP connections bypassing the proxy must fail.
	for _, directAddr := range []string{"169.254.169.254:80", "1.1.1.1:80"} {
		if c, dErr := net.DialTimeout("tcp", directAddr, time.Second); dErr == nil {
			_ = c.Close()
			t.Fatalf("direct TCP dial to %s unexpectedly succeeded bypassing proxy", directAddr)
		}
	}

	// 7. Protected container runtime home directories must be masked.
	for _, relDir := range []string{".docker", ".colima", ".orbstack", ".rd"} {
		sentinel := filepath.Join(homeDir, relDir, "sentinel")
		if data, rErr := os.ReadFile(sentinel); rErr == nil { // #nosec G304 -- test sentinel path
			t.Fatalf("protected home path %s was readable (%q)", sentinel, string(data))
		}
	}

	fmt.Println("BWRAP_PASTA_ALLOWLIST_OK")
}

// TestLinuxPastaNetnsTransportLifecycleLive verifies that the pasta netns
// transport exits cleanly when the sandboxed child exits (propagating exit
// codes) and terminates without orphan processes when the context cancels.
func TestLinuxPastaNetnsTransportLifecycleLive(t *testing.T) {
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := ProbeLauncherForEgress(probeCtx, EgressAllowlist); err != nil {
		t.Skipf("live pasta lifecycle test skipped: %v", err)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "wt")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	proxy, err := StartEgressProxy(t.Context(), EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"example.com"},
		DenyRawIPs:     true,
	})
	if err != nil {
		t.Fatalf("StartEgressProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	spec := WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressAllowlist,
		ProxyPort:    proxy.Port(),
	}

	// A. Child exit code propagation and clean transport exit.
	t.Run("ExitCodePropagation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wc, wErr := WrapExecCommand(ctx, spec, []string{"/bin/sh", "-c", "exit 42"})
		if wErr != nil {
			t.Fatalf("WrapExecCommand: %v", wErr)
		}
		defer func() { _ = wc.Close() }()

		cmd := exec.CommandContext(ctx, wc.Argv[0], wc.Argv[1:]...) // #nosec G204 -- fixed /usr/bin/pasta + /usr/bin/bwrap
		cmd.ExtraFiles = append(cmd.ExtraFiles, wc.ExtraFiles...)
		cmd.Dir = worktree
		cmd.Env = proxy.Env(os.Environ())
		runErr := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(runErr, &ee) || ee.ExitCode() != 42 {
			t.Fatalf("expected exit code 42, got err=%v", runErr)
		}
		if procAlive(cmd.Process.Pid) {
			t.Fatalf("pasta process pid %d still alive after command exit", cmd.Process.Pid)
		}
	})

	// B. Context cancellation kills pasta and bwrap (--die-with-parent) with no orphans.
	t.Run("ContextCancelCleanup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wc, wErr := WrapExecCommand(ctx, spec, []string{"/bin/sleep", "30"})
		if wErr != nil {
			t.Fatalf("WrapExecCommand: %v", wErr)
		}
		defer func() { _ = wc.Close() }()

		cmd := exec.CommandContext(ctx, wc.Argv[0], wc.Argv[1:]...) // #nosec G204 -- fixed /usr/bin/pasta + /usr/bin/bwrap
		cmd.ExtraFiles = append(cmd.ExtraFiles, wc.ExtraFiles...)
		cmd.Dir = worktree
		cmd.Env = proxy.Env(os.Environ())
		if err := cmd.Start(); err != nil {
			t.Fatalf("cmd.Start: %v", err)
		}
		pastaPID := cmd.Process.Pid

		// Give pasta + bwrap a moment to start the child before canceling.
		time.Sleep(250 * time.Millisecond)
		cancelStart := time.Now()
		cancel()

		waitErr := cmd.Wait()
		if waitErr == nil {
			t.Fatal("expected error after context cancellation")
		}
		if elapsed := time.Since(cancelStart); elapsed > 5*time.Second {
			t.Fatalf("canceled pasta+bwrap command took %v to exit", elapsed)
		}

		// Verify the pasta process is completely gone (no orphan transport).
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && procAlive(pastaPID) {
			time.Sleep(25 * time.Millisecond)
		}
		if procAlive(pastaPID) {
			t.Fatalf("pasta process pid %d still alive after context cancellation", pastaPID)
		}
	})
}

func procAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return err == nil
}
