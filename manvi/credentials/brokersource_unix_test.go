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
	ln, err := net.Listen("unix", sockPath)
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
