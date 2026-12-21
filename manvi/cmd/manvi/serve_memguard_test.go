package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// TestServeRefusesRelativeMemguardSocketVariable pins that
// MANVI_MEMGUARD_SOCKET gets the same check as --memguard-socket: a relative
// path is refused before anything starts, naming the variable, instead of being
// dialled against whatever sits under the working directory.
func TestServeRefusesRelativeMemguardSocketVariable(t *testing.T) {
	t.Setenv("MANVI_MEMGUARD_SOCKET", "memguard.sock")
	err := serveCommand(io.Discard, nil, []string{"--posture", "not-a-posture"})
	if err == nil || !strings.Contains(err.Error(), "MANVI_MEMGUARD_SOCKET") {
		t.Fatalf("serve with a relative MANVI_MEMGUARD_SOCKET = %v, want an error naming the variable", err)
	}
}

// TestServeMaviOnlyModeWiresMemguardClient verifies that `manvi serve --listen`
// (Mavi-only mode, without --workbench-db) wires MemguardClient identically to
// workbench mode and reflects daemon-emitted tiers in host.resources.status.
func TestServeMaviOnlyModeWiresMemguardClient(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("socket-served mode needs peer credentials, which only darwin and linux provide")
	}
	dir, err := os.MkdirTemp("", "mvmg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	mgPath := filepath.Join(dir, "memguard.sock")
	mgLn, err := net.Listen("unix", mgPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgLn.Close() })

	mgConnected := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := mgLn.Accept()
		if acceptErr != nil {
			return
		}
		_, _ = io.WriteString(conn, `{"type":"pressure","schema_version":1,"tier":"elevated","raw_tier":"elevated","reasons":["pressure_level=2 (elevated)"],"level":2}`+"\n")
		mgConnected <- conn
	}()

	listenPath := filepath.Join(dir, "serve.sock")
	var stdout bytes.Buffer
	done := make(chan error, 1)
	reg := newTestRegistry(t)
	go func() {
		done <- serveCommand(&stdout, reg, []string{
			"--listen", listenPath,
			"--idle-exit", "400ms",
			"--memguard-socket", mgPath,
		})
	}()

	var conn net.Conn
	deadline := time.Now().Add(10 * time.Second)
	for conn == nil {
		c, dialErr := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "unix", listenPath)
		if dialErr == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the serve socket never listened: %v", dialErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer func() { _ = conn.Close() }()

	var mgConn net.Conn
	select {
	case mgConn = <-mgConnected:
		defer func() { _ = mgConn.Close() }()
	case <-time.After(5 * time.Second):
		t.Fatal("Mavi-only serve did not connect to --memguard-socket")
	}

	rd := bufio.NewReader(conn)
	rpc := func(id, op, params string) serve.Response {
		t.Helper()
		req := `{"id":"` + id + `","op":"` + op + `","params":` + params + `}` + "\n"
		if _, err := conn.Write([]byte(req)); err != nil {
			t.Fatal(err)
		}
		line, err := rd.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil || !resp.OK {
			t.Fatalf("%s failed: %s (err=%v)", op, line, err)
		}
		return resp
	}

	rpc("1", "hello", `{"protocol":1}`)

	// Poll host.resources.status until the daemon-emitted elevated tier is reflected.
	var st serve.HostResourceStatusResult
	for pollDeadline := time.Now().Add(3 * time.Second); time.Now().Before(pollDeadline); {
		resp := rpc("2", serve.OpHostResourcesStatus, `{}`)
		if err := json.Unmarshal(resp.Result, &st); err != nil {
			t.Fatal(err)
		}
		if st.Memguard != nil && st.Memguard.Connected && st.Tier == serve.ResourceTierElevated {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.Memguard == nil || !st.Memguard.Connected {
		t.Fatalf("host.resources.status missing connected memguard in Mavi-only mode: %+v", st.Memguard)
	}
	if st.Tier != serve.ResourceTierElevated {
		t.Fatalf("host.resources.status tier = %q, want %q", st.Tier, serve.ResourceTierElevated)
	}

	// Emit severe tier from memguard and verify immediate reflection.
	_, _ = io.WriteString(mgConn, `{"type":"pressure","schema_version":1,"tier":"severe","raw_tier":"severe","reasons":["pressure_level=4 (severe)"],"level":4}`+"\n")
	for pollDeadline := time.Now().Add(3 * time.Second); time.Now().Before(pollDeadline); {
		resp := rpc("3", serve.OpHostResourcesStatus, `{}`)
		if err := json.Unmarshal(resp.Result, &st); err != nil {
			t.Fatal(err)
		}
		if st.Tier == serve.ResourceTierSevere {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.Tier != serve.ResourceTierSevere {
		t.Fatalf("host.resources.status tier after severe broadcast = %q, want %q", st.Tier, serve.ResourceTierSevere)
	}

	_ = conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveCommand exited with error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Mavi-only serve did not exit after idle period")
	}
}
