//go:build darwin || linux

package credentials

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func startFakeBroker(t *testing.T, expectedToken string, providers map[string]map[string]string) (string, func()) {
	t.Helper()
	// Use /tmp-short dir to avoid sun_path length limits on macOS/Linux.
	dir, err := os.MkdirTemp("", "manvi-broker-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.Mkdir(runDir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("mkdir runDir: %v", err)
	}
	sockPath := filepath.Join(runDir, "broker.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen unix: %v", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(dir)
		t.Fatalf("chmod 0600: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakeBrokerConn(conn, expectedToken, providers)
		}
	}()

	cleanup := func() {
		_ = ln.Close()
		<-done
		_ = os.RemoveAll(dir)
	}
	t.Cleanup(cleanup)
	return sockPath, cleanup
}

func serveFakeBrokerConn(conn net.Conn, expectedToken string, providers map[string]map[string]string) {
	defer func() { _ = conn.Close() }()
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint32(hdr[:]))
		if n <= 0 || n > MaxBrokerFrameBytes {
			return
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(io.LimitReader(conn, int64(n)), buf); err != nil {
			return
		}
		var req brokerRequest
		if err := json.Unmarshal(buf, &req); err != nil {
			return
		}
		var resp brokerResponse
		switch req.Op {
		case "ping":
			resp = brokerResponse{OK: true, Version: 1}
		case "get":
			if req.Scope != "manvi_provider" || req.RoleToken != expectedToken {
				resp = brokerResponse{OK: false, Code: "forbidden_scope", Error: "unauthorized scope or token"}
			} else if vars, ok := providers[req.Key]; ok {
				resp = brokerResponse{OK: true, Values: vars}
			} else {
				resp = brokerResponse{OK: false, Code: "not_found", Error: "provider not provisioned"}
			}
		case "exists":
			if req.Scope != "manvi_provider" || req.RoleToken != expectedToken {
				resp = brokerResponse{OK: false, Code: "forbidden_scope", Error: "unauthorized scope or token"}
			} else {
				_, ok := providers[req.Key]
				resp = brokerResponse{OK: true, Present: &ok}
			}
		default:
			resp = brokerResponse{OK: false, Code: "invalid_request", Error: "unknown op"}
		}
		out, _ := json.Marshal(resp)
		binary.BigEndian.PutUint32(hdr[:], uint32(len(out)))
		if _, err := conn.Write(hdr[:]); err != nil {
			return
		}
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

func TestBrokerClientSocketFetchAndFailClosedOnStop(t *testing.T) {
	const testKey = "sk-ant-api03-ManviBrokerSocketTest012345"
	sockPath, stop := startFakeBroker(t, "tok-manvi-ok", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": testKey},
	})

	client := NewBrokerClientForSocket(sockPath, "tok-manvi-ok")
	if err := client.Ping(); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	SetFallback(client)
	t.Cleanup(func() { SetFallback(nil) })

	r := resolverWith(map[string]string{})
	secret, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve via broker failed: %v", err)
	}
	got, err := secret.Reveal()
	if err != nil {
		t.Fatalf("Reveal failed: %v", err)
	}
	if got != testKey {
		t.Fatalf("got %q, want %q", got, testKey)
	}

	// Status checks presence without fetching secret bytes.
	src, present, handled, err := client.Status("anthropic")
	if err != nil || !handled || !present || src != "credential broker" {
		t.Fatalf("unexpected Status: src=%q present=%v handled=%v err=%v", src, present, handled, err)
	}

	// Wrong token fails closed.
	badClient := NewBrokerClientForSocket(sockPath, "wrong-token")
	if _, _, err := badClient.Resolve("anthropic"); err == nil {
		t.Fatal("expected error for unauthorized token")
	}

	// Stopping the broker causes lookups to fail closed.
	stop()
	if err := client.Ping(); err == nil {
		t.Fatal("expected Ping to fail after broker stop")
	}
	if _, _, err := client.Resolve("anthropic"); err == nil {
		t.Fatal("expected Resolve to fail after broker stop")
	}
}

func TestBrokerClientRejectsPermissiveSocketMode(t *testing.T) {
	sockPath, _ := startFakeBroker(t, "tok-manvi-ok", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": "sk-ant-api03-ShouldNotRead0123456789"},
	})
	if err := os.Chmod(sockPath, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	client := NewBrokerClientForSocket(sockPath, "tok-manvi-ok")
	err := client.Ping()
	if err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected 0600 permission refusal, got: %v", err)
	}
}

func TestBrokerClientInheritedSocketpairFD(t *testing.T) {
	const testKey = "sk-ant-api03-ManviBrokerFDTest0123456789"
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	srvFile := os.NewFile(uintptr(fds[0]), "broker-srv")
	srvConn, err := net.FileConn(srvFile)
	_ = srvFile.Close()
	if err != nil {
		_ = syscall.Close(fds[1])
		t.Fatalf("FileConn server: %v", err)
	}
	go serveFakeBrokerConn(srvConn, "tok-fd", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": testKey},
	})

	client, err := NewBrokerClientForFD(fds[1], "tok-fd")
	if err != nil {
		t.Fatalf("NewBrokerClientForFD: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	if err := client.Ping(); err != nil {
		t.Fatalf("Ping over inherited FD failed: %v", err)
	}
	secret, ok, err := client.Resolve("anthropic")
	if err != nil || !ok {
		t.Fatalf("Resolve over inherited FD failed: ok=%v err=%v", ok, err)
	}
	got, err := secret.Reveal()
	if err != nil || got != testKey {
		t.Fatalf("Reveal over inherited FD: got=%q err=%v", got, err)
	}
}

const brokerMemlockChildEnv = "MANVI_BROKER_MEMLOCK_PREFLIGHT_CHILD"

func TestLockedMemoryPreflightReportsRemediationUnderZeroMemlock(t *testing.T) {
	if os.Getenv(brokerMemlockChildEnv) == "1" {
		if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
			fmt.Println("PREFLIGHT: setrlimit:", err)
			os.Exit(3)
		}
		if mlockStillWorks() {
			fmt.Println("PREFLIGHT: not enforced")
			os.Exit(0)
		}
		err := CheckLockedMemoryPreflight(1)
		if err == nil {
			fmt.Println("PREFLIGHT: unexpectedly succeeded")
			os.Exit(1)
		}
		if !errors.Is(err, ErrLockedMemory) {
			fmt.Println("PREFLIGHT: wrong error type:", err)
			os.Exit(1)
		}
		fmt.Println("PREFLIGHT-OK:", err)
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockedMemoryPreflightReportsRemediationUnderZeroMemlock$", "-test.count=1")
	cmd.Env = append(os.Environ(), brokerMemlockChildEnv+"=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("preflight child failed (%v):\n%s", err, out.String())
	}
	text := out.String()
	if strings.Contains(text, "PREFLIGHT: not enforced") {
		t.Skip("kernel does not enforce RLIMIT_MEMLOCK=0")
	}
	if !strings.Contains(text, "RLIMIT_MEMLOCK") || !strings.Contains(text, "credential broker") {
		t.Fatalf("expected explicit RLIMIT_MEMLOCK remediation guidance, got:\n%s", text)
	}
}

func startSocketpairFakeBroker(t *testing.T, expectedToken string, providers map[string]map[string]string) int {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	srvFile := os.NewFile(uintptr(fds[0]), "broker-srv")
	srvConn, err := net.FileConn(srvFile)
	_ = srvFile.Close()
	if err != nil {
		_ = syscall.Close(fds[1])
		t.Fatalf("FileConn server: %v", err)
	}
	t.Cleanup(func() { _ = srvConn.Close() })
	go serveFakeBrokerConn(srvConn, expectedToken, providers)
	return fds[1]
}

func TestBrokerClientForFDSetsCloexecAndClosesRawFDOnSuccess(t *testing.T) {
	const testKey = "sk-ant-api03-ManviBrokerCloexecTest01234"
	clientFD := startSocketpairFakeBroker(t, "tok-cloexec", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": testKey},
	})
	// Clear FD_CLOEXEC explicitly so the test proves NewBrokerClientForFD sets it.
	if _, err := unix.FcntlInt(uintptr(clientFD), unix.F_SETFD, 0); err != nil {
		_ = unix.Close(clientFD)
		t.Fatalf("clear FD_CLOEXEC: %v", err)
	}

	client, err := NewBrokerClientForFD(clientFD, "tok-cloexec")
	if err != nil {
		t.Fatalf("NewBrokerClientForFD: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	// Raw inherited descriptor must be closed after handoff.
	if _, err := unix.FcntlInt(uintptr(clientFD), unix.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("expected raw FD %d to be closed (EBADF), got err=%v", clientFD, err)
	}

	// Duplicated net.Conn descriptor must carry FD_CLOEXEC.
	sc, ok := client.fdConn.(syscall.Conn)
	if !ok {
		t.Fatal("fdConn does not implement syscall.Conn")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	var gotFlags int
	var ctrlErr error
	if err := raw.Control(func(fd uintptr) {
		gotFlags, ctrlErr = unix.FcntlInt(fd, unix.F_GETFD, 0)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if ctrlErr != nil {
		t.Fatalf("F_GETFD on duplicated conn: %v", ctrlErr)
	}
	if gotFlags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("duplicated broker conn missing FD_CLOEXEC (flags=%#x)", gotFlags)
	}

	if err := client.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestBrokerClientForFDClosesRawFDOnFailure(t *testing.T) {
	// A pipe is a valid open FD (>= 3) but not a connected socket, so net.FileConn fails.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	dupFD, err := unix.Dup(int(r.Fd()))
	if err != nil {
		t.Fatalf("unix.Dup: %v", err)
	}

	if _, err := NewBrokerClientForFD(dupFD, "tok"); err == nil {
		t.Fatal("expected NewBrokerClientForFD to fail for non-socket pipe FD")
	}
	if _, err := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
		_ = unix.Close(dupFD)
		t.Fatalf("expected raw FD %d to be closed on failure (EBADF), got err=%v", dupFD, err)
	}

	// Standard descriptors (< 3) must be rejected without closing them.
	if _, err := NewBrokerClientForFD(2, "tok"); err == nil {
		t.Fatal("expected NewBrokerClientForFD(2, ...) to fail")
	}
	if _, err := unix.FcntlInt(2, unix.F_GETFD, 0); err != nil {
		t.Fatalf("stderr FD 2 was unexpectedly affected: %v", err)
	}
}

func TestNewBrokerClientFromEnvPrioritizesFDOverSocket(t *testing.T) {
	clientFD := startSocketpairFakeBroker(t, "tok-prio", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": "sk-ant-api03-BrokerPriorityTest0123456"},
	})
	t.Setenv(BrokerFDEnv, strconv.Itoa(clientFD))
	t.Setenv(BrokerSocketEnv, "/nonexistent/should-not-be-used.sock")
	t.Setenv(BrokerTokenEnv, "tok-prio")
	t.Setenv(WaylodeBrokerFDEnv, "9999")
	t.Setenv(WaylodeBrokerSocketEnv, "/nonexistent/waylode.sock")
	t.Setenv(WaylodeBrokerTokenEnv, "waylode-tok")

	client, configured, err := NewBrokerClientFromEnv()
	if err != nil || !configured || client == nil {
		t.Fatalf("NewBrokerClientFromEnv: configured=%v err=%v client=%v", configured, err, client)
	}
	t.Cleanup(func() { _ = client.Close() })

	// All six broker env vars must be unset.
	for _, name := range brokerEnvVars {
		if _, present := os.LookupEnv(name); present {
			t.Errorf("broker env var %s was not unset", name)
		}
	}
	if err := client.Ping(); err != nil {
		t.Fatalf("Ping over prioritized FD failed: %v", err)
	}
}

func TestNewBrokerClientFromEnvStrictFDOnlyRejectsSocketAndAcceptsFD(t *testing.T) {
	sockPath, _ := startFakeBroker(t, "tok-strict", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": "sk-ant-api03-BrokerStrictTest012345678"},
	})

	t.Run("rejects MANVI_CRED_BROKER_SOCKET under env strict mode", func(t *testing.T) {
		t.Setenv(BrokerFDOnlyEnv, "1")
		t.Setenv(BrokerSocketEnv, sockPath)
		t.Setenv(BrokerTokenEnv, "tok-strict")
		t.Setenv(WaylodeBrokerTokenEnv, "waylode-tok")

		client, configured, err := NewBrokerClientFromEnv()
		if !configured || err == nil || client != nil {
			t.Fatalf("expected strict mode refusal: configured=%v err=%v client=%v", configured, err, client)
		}
		if !strings.Contains(err.Error(), BrokerFDEnv) {
			t.Fatalf("expected error to guide operator to %s, got: %v", BrokerFDEnv, err)
		}
		for _, name := range brokerEnvVars {
			if _, present := os.LookupEnv(name); present {
				t.Errorf("broker env var %s survived strict-mode refusal", name)
			}
		}
	})

	t.Run("rejects WAYLODE_CRED_BROKER_SOCKET under SetBrokerFDOnly", func(t *testing.T) {
		SetBrokerFDOnly(true)
		t.Cleanup(func() { SetBrokerFDOnly(false) })
		t.Setenv(WaylodeBrokerSocketEnv, sockPath)
		t.Setenv(WaylodeBrokerTokenEnv, "tok-strict")

		client, configured, err := NewBrokerClientFromEnv()
		if !configured || err == nil || client != nil {
			t.Fatalf("expected strict mode refusal: configured=%v err=%v client=%v", configured, err, client)
		}
		for _, name := range brokerEnvVars {
			if _, present := os.LookupEnv(name); present {
				t.Errorf("broker env var %s survived strict-mode refusal", name)
			}
		}
	})

	t.Run("accepts MANVI_CRED_BROKER_FD under strict mode", func(t *testing.T) {
		t.Setenv(BrokerFDOnlyEnv, "1")
		clientFD := startSocketpairFakeBroker(t, "tok-strict-fd", map[string]map[string]string{
			"anthropic": {"ANTHROPIC_API_KEY": "sk-ant-api03-BrokerStrictFDTest0123456"},
		})
		t.Setenv(BrokerFDEnv, strconv.Itoa(clientFD))
		t.Setenv(BrokerTokenEnv, "tok-strict-fd")

		client, configured, err := NewBrokerClientFromEnv()
		if err != nil || !configured || client == nil {
			t.Fatalf("expected strict mode to accept FD: configured=%v err=%v", configured, err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if err := client.Ping(); err != nil {
			t.Fatalf("Ping: %v", err)
		}
	})
}

func TestNewBrokerClientFromEnvSocketDeprecationWarning(t *testing.T) {
	sockPath, _ := startFakeBroker(t, "tok-legacy", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": "sk-ant-api03-BrokerLegacyTest012345678"},
	})
	t.Setenv(BrokerSocketEnv, sockPath)
	t.Setenv(BrokerTokenEnv, "tok-legacy")

	var warn bytes.Buffer
	client, configured, err := newBrokerClientFromEnv(&warn)
	if err != nil || !configured || client == nil {
		t.Fatalf("newBrokerClientFromEnv: configured=%v err=%v", configured, err)
	}
	if !strings.Contains(warn.String(), "deprecated") || !strings.Contains(warn.String(), BrokerFDEnv) {
		t.Fatalf("expected deprecation warning mentioning %s, got: %q", BrokerFDEnv, warn.String())
	}
	for _, name := range brokerEnvVars {
		if _, present := os.LookupEnv(name); present {
			t.Errorf("broker env var %s was not unset", name)
		}
	}
	if err := client.Ping(); err != nil {
		t.Fatalf("Ping over legacy socket failed: %v", err)
	}
}

const (
	brokerChildProbeEnv   = "MANVI_BROKER_CHILD_PROBE"
	brokerChildCheckFDEnv = "MANVI_BROKER_CHILD_CHECK_FDS"
)

func TestInstallBrokerFallbackFromEnvUnsetsVarsAndHidesFDFromChild(t *testing.T) {
	if os.Getenv(brokerChildProbeEnv) == "1" {
		// 1. Verify none of the six broker env vars leaked into this child.
		for _, entry := range os.Environ() {
			name, _, _ := strings.Cut(entry, "=")
			for _, forbidden := range brokerEnvVars {
				if name == forbidden {
					fmt.Printf("CHILD-LEAK-ENV: %s\n", entry)
					os.Exit(2)
				}
			}
		}
		// 2. Verify none of the parent's raw or duplicated broker FDs were inherited.
		for _, raw := range strings.Split(os.Getenv(brokerChildCheckFDEnv), ",") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			fd, err := strconv.Atoi(raw)
			if err != nil {
				fmt.Printf("CHILD-BAD-FD: %q: %v\n", raw, err)
				os.Exit(3)
			}
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
				fmt.Printf("CHILD-LEAK-FD-OPEN: fd=%d fcntl_err=%v\n", fd, err)
				os.Exit(4)
			}
			if n, err := unix.Write(fd, []byte("probe")); err == nil || !errors.Is(err, syscall.EBADF) {
				fmt.Printf("CHILD-LEAK-FD-WRITE: fd=%d n=%d err=%v\n", fd, n, err)
				os.Exit(5)
			}
			var buf [16]byte
			if n, err := unix.Read(fd, buf[:]); err == nil || !errors.Is(err, syscall.EBADF) {
				fmt.Printf("CHILD-LEAK-FD-READ: fd=%d n=%d err=%v\n", fd, n, err)
				os.Exit(6)
			}
		}
		fmt.Println("CHILD-OK")
		os.Exit(0)
	}

	const testKey = "sk-ant-api03-ManviBrokerChildHideTest012"
	clientFD := startSocketpairFakeBroker(t, "tok-child-hide", map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": testKey},
	})
	// Clear FD_CLOEXEC explicitly before InstallBrokerFallbackFromEnv so the test
	// proves Manvi enforces O_CLOEXEC even when the launcher did not.
	if _, err := unix.FcntlInt(uintptr(clientFD), unix.F_SETFD, 0); err != nil {
		_ = unix.Close(clientFD)
		t.Fatalf("clear FD_CLOEXEC: %v", err)
	}

	t.Setenv(BrokerFDEnv, strconv.Itoa(clientFD))
	t.Setenv(BrokerSocketEnv, "/tmp/should-be-unset-manvi.sock")
	t.Setenv(BrokerTokenEnv, "tok-child-hide")
	t.Setenv(WaylodeBrokerFDEnv, "999")
	t.Setenv(WaylodeBrokerSocketEnv, "/tmp/should-be-unset-waylode.sock")
	t.Setenv(WaylodeBrokerTokenEnv, "waylode-secret-token")

	configured, err := InstallBrokerFallbackFromEnv()
	if err != nil {
		if errors.Is(err, ErrLockedMemory) {
			t.Skipf("skipping: locked memory unavailable in test environment: %v", err)
		}
		t.Fatalf("InstallBrokerFallbackFromEnv: %v", err)
	}
	if !configured {
		t.Fatal("expected broker fallback to be configured")
	}
	fallbackMu.RLock()
	bc, _ := defaultFallback.(*BrokerClient)
	fallbackMu.RUnlock()
	t.Cleanup(func() {
		SetFallback(nil)
		if bc != nil {
			_ = bc.Close()
		}
	})
	if bc == nil || bc.fdConn == nil {
		t.Fatal("expected active *BrokerClient with inherited socketpair conn")
	}

	// Verify all six env vars are unset in the parent process.
	for _, name := range brokerEnvVars {
		if _, present := os.LookupEnv(name); present {
			t.Fatalf("parent still has broker env var %s after InstallBrokerFallbackFromEnv", name)
		}
	}

	// Capture the duplicated connection's underlying FD number so the child can
	// prove it cannot access either the original raw FD or the live conn FD.
	var connFD int
	sc, ok := bc.fdConn.(syscall.Conn)
	if !ok {
		t.Fatal("bc.fdConn does not implement syscall.Conn")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	if err := raw.Control(func(fd uintptr) { connFD = int(fd) }); err != nil {
		t.Fatalf("Control: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInstallBrokerFallbackFromEnvUnsetsVarsAndHidesFDFromChild$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		brokerChildProbeEnv+"=1",
		fmt.Sprintf("%s=%d,%d", brokerChildCheckFDEnv, clientFD, connFD),
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("child probe failed (%v):\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "CHILD-OK") {
		t.Fatalf("unexpected child output:\n%s", out.String())
	}

	// Parent's broker connection must remain functional after child exited.
	secret, ok, err := bc.Resolve("anthropic")
	if err != nil || !ok {
		t.Fatalf("parent Resolve after child exit: ok=%v err=%v", ok, err)
	}
	got, err := secret.Reveal()
	if err != nil || got != testKey {
		t.Fatalf("parent Reveal: got=%q err=%v", got, err)
	}
}
