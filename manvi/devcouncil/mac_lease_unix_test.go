//go:build unix

package devcouncil

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type testBrokerWaiterInfo struct {
	Class    string `json:"class"`
	Priority string `json:"priority"`
	Holder   string `json:"holder"`
	PID      int    `json:"pid"`
}

type testBrokerStatusResponse struct {
	V       int                    `json:"v"`
	OK      bool                   `json:"ok"`
	Leases  []macLeaseGrant        `json:"leases,omitempty"`
	Waiting []testBrokerWaiterInfo `json:"waiting,omitempty"`
}

// testMacBroker implements the exact forge-sched/internal/lease v1 Unix socket
// protocol for hermetic cross-component testing in Manvi.
type testMacBroker struct {
	mu       sync.Mutex
	heavyCap int
	lightCap int
	leases   map[string]macLeaseGrant
	waiters  []*testWaiter
	nextID   int
	events   []string
}

type testWaiter struct {
	req  macLeaseRequest
	resp chan macLeaseResponse
}

func startTestMacLeaseBroker(t *testing.T, heavyCap, lightCap int) (string, *testMacBroker) {
	t.Helper()
	dir, err := os.MkdirTemp("", "manvi-lease")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "lease.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	b := &testMacBroker{
		heavyCap: heavyCap,
		lightCap: lightCap,
		leases:   map[string]macLeaseGrant{},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go b.handle(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return sock, b
}

func startCustomUnixServer(t *testing.T, handler func(net.Conn)) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "manvi-lease-custom")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "lease.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handler(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return sock
}

func queryTestBrokerStatus(t *testing.T, sock string) testBrokerStatusResponse {
	t.Helper()
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial test broker status: %v", err)
	}
	defer func() { _ = conn.Close() }()
	reqBytes, _ := json.Marshal(macLeaseRequest{V: 1, Op: "status"})
	if _, err := conn.Write(append(reqBytes, '\n')); err != nil {
		t.Fatalf("write status request: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read status response: %v", err)
	}
	var st testBrokerStatusResponse
	if err := json.Unmarshal(line, &st); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	return st
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (b *testMacBroker) reapLocked() {
	for id, l := range b.leases {
		if !pidAlive(l.PID) {
			delete(b.leases, id)
			b.events = append(b.events, fmt.Sprintf("reap:%s:pid=%d", l.Holder, l.PID))
		}
	}
}

func prioRank(p string) int {
	switch p {
	case "land":
		return 0
	case "gate":
		return 1
	default:
		return 2
	}
}

func (b *testMacBroker) scheduleLocked() {
	slices.SortStableFunc(b.waiters, func(a, c *testWaiter) int {
		return prioRank(a.req.Priority) - prioRank(c.req.Priority)
	})
	kept := b.waiters[:0]
	for _, w := range b.waiters {
		count := 0
		for _, l := range b.leases {
			if l.Class == w.req.Class {
				count++
			}
		}
		capSlots := b.lightCap
		if w.req.Class == "heavy" {
			capSlots = b.heavyCap
		}
		if count >= capSlots {
			kept = append(kept, w)
			continue
		}
		b.nextID++
		id := fmt.Sprintf("lease-test-%d", b.nextID)
		info := macLeaseGrant{
			ID:     id,
			Class:  w.req.Class,
			Slot:   fmt.Sprintf("%s-%d", w.req.Class, count+1),
			Holder: w.req.Holder,
			PID:    w.req.PID,
		}
		b.leases[id] = info
		b.events = append(b.events, fmt.Sprintf("grant:%s:%s:%s", info.Holder, info.Class, w.req.Priority))
		w.resp <- macLeaseResponse{V: 1, OK: true, Lease: &info}
	}
	b.waiters = kept
}

func (b *testMacBroker) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return
	}
	var req macLeaseRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return
	}
	switch req.Op {
	case "acquire":
		ch := make(chan macLeaseResponse, 1)
		b.mu.Lock()
		b.reapLocked()
		w := &testWaiter{req: req, resp: ch}
		b.waiters = append(b.waiters, w)
		b.scheduleLocked()
		b.mu.Unlock()
		resp := <-ch
		out, _ := json.Marshal(resp)
		_, _ = conn.Write(append(out, '\n'))
	case "release":
		b.mu.Lock()
		var resp macLeaseResponse
		if l, ok := b.leases[req.ID]; ok {
			delete(b.leases, req.ID)
			b.events = append(b.events, fmt.Sprintf("release:%s", l.Holder))
			b.reapLocked()
			b.scheduleLocked()
			resp = macLeaseResponse{V: 1, OK: true, Released: true}
		} else {
			resp = macLeaseResponse{V: 1, OK: false, Code: 75, Error: "unknown lease"}
		}
		b.mu.Unlock()
		out, _ := json.Marshal(resp)
		_, _ = conn.Write(append(out, '\n'))
	case "status":
		b.mu.Lock()
		b.reapLocked()
		b.scheduleLocked()
		leases := make([]macLeaseGrant, 0, len(b.leases))
		for _, l := range b.leases {
			leases = append(leases, l)
		}
		waiting := make([]testBrokerWaiterInfo, 0, len(b.waiters))
		for _, w := range b.waiters {
			waiting = append(waiting, testBrokerWaiterInfo{
				Class:    w.req.Class,
				Priority: w.req.Priority,
				Holder:   w.req.Holder,
				PID:      w.req.PID,
			})
		}
		b.mu.Unlock()
		out, _ := json.Marshal(testBrokerStatusResponse{
			V:       1,
			OK:      true,
			Leases:  leases,
			Waiting: waiting,
		})
		_, _ = conn.Write(append(out, '\n'))
	}
}

func TestMacLeaseAcquiredBeforeContainedCommandAndReleasedOnCompletionAndCrash(t *testing.T) {
	t.Setenv("MANVI_LEASE_PRIORITY", "")
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	sock, broker := startTestMacLeaseBroker(t, 1, 2)
	root := t.TempDir()

	// Verify Seatbelt profile stays strictly closed with zero broker socket exceptions.
	profile, err := sandbox.BuildSeatbeltProfile(sandbox.WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: root,
		DenyNetwork:  true,
	})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	if !strings.Contains(profile, "(deny file-write* (subpath \"/\"))") || !strings.Contains(profile, "(deny network*)") {
		t.Fatalf("Seatbelt profile must remain strictly closed:\n%s", profile)
	}
	if strings.Contains(profile, sock) || strings.Contains(profile, "lease.sock") {
		t.Fatalf("Seatbelt profile must contain zero host lease broker exceptions:\n%s", profile)
	}

	reg := &Registry{deps: Deps{
		Root:            root,
		ExecContainment: ContainmentOff,
		LeaseBrokerSock: sock,
	}}

	// Run a deterministic heavy command (verify.sh) that pauses so we can inspect active lease mid-flight.
	marker := filepath.Join(t.TempDir(), "started")
	gateFile := filepath.Join(t.TempDir(), "continue")
	verifyScript := filepath.Join(root, "verify.sh")
	scriptBody := fmt.Sprintf("#!/bin/sh\ntouch %q\nwhile [ ! -f %q ]; do sleep 0.02; done\nexit 0\n", marker, gateFile)
	if err := execfiletest.WriteFile(verifyScript, []byte(scriptBody)); err != nil {
		t.Fatal(err)
	}

	report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		reg.runVerifyCommand(context.Background(), "sh verify.sh", report)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := queryTestBrokerStatus(t, sock)
	if !st.OK || len(st.Leases) != 1 || st.Leases[0].Class != "heavy" || st.Leases[0].PID != os.Getpid() || st.Leases[0].Holder != "manvi:verify" {
		t.Fatalf("expected 1 active PID-bound heavy lease for manvi:verify, got %+v", st.Leases)
	}

	if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-done
	if report.Verdict != VerdictPassed {
		t.Fatalf("verify command failed: %+v", report)
	}

	stAfter := queryTestBrokerStatus(t, sock)
	if !stAfter.OK || len(stAfter.Leases) != 0 {
		t.Fatalf("expected lease to be released after completion, got %+v", stAfter.Leases)
	}

	// Prove crash / orphan reaping: bind a lease to a child process, SIGKILL it without releasing,
	// and verify the broker reaps the orphaned lease.
	sleeper := exec.CommandContext(t.Context(), "sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	cPID := sleeper.Process.Pid
	client := macLeaseClient{socket: sock}
	acq, err := client.do(context.Background(), macLeaseRequest{
		Op:       "acquire",
		Class:    "heavy",
		Priority: "adhoc",
		Holder:   "manvi:crashed",
		PID:      cPID,
		Wait:     true,
	})
	if err != nil || !acq.OK || acq.Lease == nil {
		_ = sleeper.Process.Kill()
		_ = sleeper.Wait()
		t.Fatalf("acquire for sleeper pid %d failed: %+v err=%v", cPID, acq, err)
	}
	_ = sleeper.Process.Kill()
	_ = sleeper.Wait()

	stReaped := queryTestBrokerStatus(t, sock)
	if !stReaped.OK || len(stReaped.Leases) != 0 {
		t.Fatalf("expected crashed pid %d lease to be reaped, got %+v", cPID, stReaped.Leases)
	}
	broker.mu.Lock()
	events := slices.Clone(broker.events)
	broker.mu.Unlock()
	if !slices.Contains(events, fmt.Sprintf("reap:manvi:crashed:pid=%d", cPID)) {
		t.Fatalf("expected reap event for crashed pid %d, got %v", cPID, events)
	}
}

func TestMacLeaseConcurrentVerifyCommandsQueueByPriority(t *testing.T) {
	t.Setenv("MANVI_LEASE_PRIORITY", "")
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	sock, broker := startTestMacLeaseBroker(t, 1, 2)
	client := macLeaseClient{socket: sock}

	hold, err := client.do(context.Background(), macLeaseRequest{
		Op:       "acquire",
		Class:    "heavy",
		Priority: "land",
		Holder:   "holder:initial",
		PID:      os.Getpid(),
		Wait:     true,
	})
	if err != nil || !hold.OK || hold.Lease == nil {
		t.Fatalf("initial hold failed: %+v err=%v", hold, err)
	}

	reg := &Registry{deps: Deps{Root: t.TempDir(), LeaseBrokerSock: sock}}
	order := make(chan string, 2)

	// Queue adhoc first, then gate second.
	go func() {
		lease, err := reg.acquireMacLease(context.Background(), "cargo test", "adhoc", "manvi:adhoc")
		if err == nil && lease.acquired {
			order <- "adhoc"
			lease.release()
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(queryTestBrokerStatus(t, sock).Waiting) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	go func() {
		lease, err := reg.acquireMacLease(context.Background(), "cargo test", "gate", "manvi:gate")
		if err == nil && lease.acquired {
			order <- "gate"
			lease.release()
		}
	}()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(queryTestBrokerStatus(t, sock).Waiting) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if _, err := client.do(context.Background(), macLeaseRequest{Op: "release", ID: hold.Lease.ID}); err != nil {
		t.Fatal(err)
	}
	first := <-order
	second := <-order
	if first != "gate" || second != "adhoc" {
		t.Fatalf("expected priority order [gate, adhoc], got [%s, %s] (events=%v)", first, second, broker.events)
	}
}

func TestMacLeaseFailsOpenOnAbsentBrokerAndFallsBackToWaylodeShim(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	// Create a legacy WAYLODE_LEASE_BIN shim dir outside root.
	shimDir := filepath.Join(t.TempDir(), "waylode-shims")
	if err := os.Mkdir(shimDir, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYLODE_LEASE_BIN", shimDir)
	t.Setenv("PATH", "/usr/bin"+string(os.PathListSeparator)+"/bin")

	root := t.TempDir()
	pathOut := filepath.Join(t.TempDir(), "child-path.txt")

	// Case 1: ENOENT (socket file does not exist).
	enoentSock := filepath.Join(t.TempDir(), "not-running.sock")
	reg := &Registry{deps: Deps{
		Root:            root,
		ExecContainment: ContainmentOff,
		LeaseBrokerSock: enoentSock,
	}}
	report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
	reg.runVerifyCommand(context.Background(), fmt.Sprintf("printf '%%s' \"$PATH\" > %q", pathOut), report)
	if report.Verdict != VerdictPassed {
		t.Fatalf("expected verify command to fail open on ENOENT, got %+v", report)
	}
	if len(report.Degraded) == 0 || !strings.Contains(report.Degraded[0], "mac lease broker absent") {
		t.Fatalf("expected clear degraded note on ENOENT, got %+v", report.Degraded)
	}
	gotPath, err := os.ReadFile(pathOut)
	if err != nil {
		t.Fatalf("read child PATH: %v", err)
	}
	parts := filepath.SplitList(string(gotPath))
	if len(parts) == 0 || filepath.Clean(parts[0]) != filepath.Clean(shimDir) {
		t.Fatalf("expected fallback to WAYLODE_LEASE_BIN shim %q on PATH, got %q", shimDir, string(gotPath))
	}

	// Case 2: ECONNREFUSED (stale socket inode with no listener).
	staleDir, err := os.MkdirTemp("", "manvi-stale-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staleDir) })
	staleSock := filepath.Join(staleDir, "stale.sock")
	ln, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = ln.Close()

	pathOut2 := filepath.Join(t.TempDir(), "child-path-2.txt")
	reg2 := &Registry{deps: Deps{
		Root:            root,
		ExecContainment: ContainmentOff,
		LeaseBrokerSock: staleSock,
	}}
	report2 := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
	reg2.runVerifyCommand(context.Background(), fmt.Sprintf("printf '%%s' \"$PATH\" > %q", pathOut2), report2)
	if report2.Verdict != VerdictPassed {
		t.Fatalf("expected verify command to fail open on ECONNREFUSED, got %+v", report2)
	}
	if len(report2.Degraded) == 0 || !strings.Contains(report2.Degraded[0], "mac lease broker absent") {
		t.Fatalf("expected clear degraded note on ECONNREFUSED, got %+v", report2.Degraded)
	}
	gotPath2, err := os.ReadFile(pathOut2)
	if err != nil {
		t.Fatalf("read child PATH 2: %v", err)
	}
	parts2 := filepath.SplitList(string(gotPath2))
	if len(parts2) == 0 || filepath.Clean(parts2[0]) != filepath.Clean(shimDir) {
		t.Fatalf("expected fallback to WAYLODE_LEASE_BIN shim %q on ECONNREFUSED, got %q", shimDir, string(gotPath2))
	}
}

func TestMacLeaseFailsClosedOnRefusalTimeoutMalformedVersionMismatchAndOversizedReply(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	cases := []struct {
		name    string
		timeout time.Duration
		handler func(net.Conn)
		wantSub string
	}{
		{
			name: "refusal",
			handler: func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = bufio.NewReader(c).ReadBytes('\n')
				_, _ = c.Write([]byte(`{"v":1,"ok":false,"code":75,"error":"queue full"}` + "\n"))
			},
			wantSub: "refused acquire",
		},
		{
			name: "malformed_reply",
			handler: func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = bufio.NewReader(c).ReadBytes('\n')
				_, _ = c.Write([]byte("{not-json\n"))
			},
			wantSub: "decode lease broker response",
		},
		{
			name: "version_mismatch",
			handler: func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = bufio.NewReader(c).ReadBytes('\n')
				_, _ = c.Write([]byte(`{"v":2,"ok":true,"lease":{"id":"l-1","class":"heavy"}}` + "\n"))
			},
			wantSub: "protocol version mismatch",
		},
		{
			name: "oversized_reply_over_64KiB",
			handler: func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = bufio.NewReader(c).ReadBytes('\n')
				big := `{"v":1,"ok":true,"error":"` + strings.Repeat("a", maxMacLeaseReplyBytes+128) + `"}` + "\n"
				_, _ = c.Write([]byte(big))
			},
			wantSub: "exceeded",
		},
		{
			name:    "timeout",
			timeout: 150 * time.Millisecond,
			handler: func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = bufio.NewReader(c).ReadBytes('\n')
				time.Sleep(2 * time.Second)
			},
			wantSub: "deadline exceeded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sock := startCustomUnixServer(t, tc.handler)
			root := t.TempDir()
			ranMarker := filepath.Join(t.TempDir(), "should-not-run")

			reg := &Registry{deps: Deps{
				Root:            root,
				ExecContainment: ContainmentOff,
				LeaseBrokerSock: sock,
			}}
			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
			reg.runVerifyCommand(ctx, fmt.Sprintf("touch %q", ranMarker), report)

			if report.Verdict != VerdictDegraded {
				t.Fatalf("expected VerdictDegraded on %s, got %+v", tc.name, report)
			}
			joined := strings.Join(report.Degraded, "\n")
			if !strings.Contains(joined, "retryable:") || !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("expected retryable error containing %q, got %q", tc.wantSub, joined)
			}
			if _, err := os.Stat(ranMarker); err == nil {
				t.Fatalf("command ran despite %s lease failure", tc.name)
			}
		})
	}
}

func TestMacLeaseRejectsUntrustedPeerUIDAndNonSocketPath(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	// Non-socket regular file must be rejected as untrusted (not treated as absent).
	nonSock := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(nonSock, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := &Registry{deps: Deps{Root: t.TempDir(), LeaseBrokerSock: nonSock}}
	lease, err := reg.acquireMacLease(context.Background(), "cargo test", "gate", "manvi:test")
	if err == nil || lease.acquired {
		t.Fatalf("expected error for non-socket path, got acquired=%v err=%v", lease.acquired, err)
	}
	var retryErr *macLeaseRetryableError
	if !errors.As(err, &retryErr) {
		t.Fatalf("expected retryable error for non-socket path, got %T: %v", err, err)
	}

	// Untrusted peer UID must be rejected by unixpeer.VerifyPeerUID.
	sock, _ := startTestMacLeaseBroker(t, 1, 1)
	client := macLeaseClient{
		socket: sock,
		peerUID: func(*net.UnixConn) (uint32, error) {
			return uint32(os.Geteuid()) + 1000, nil
		},
	}
	_, err = client.do(context.Background(), macLeaseRequest{
		Op:     "acquire",
		Class:  "light",
		Holder: "manvi:test",
		PID:    os.Getpid(),
	})
	if err == nil || !strings.Contains(err.Error(), "untrusted lease broker peer") {
		t.Fatalf("expected untrusted peer UID rejection, got %v", err)
	}
}

func TestMacLeaseExecCommandCleansUpRefGuardOnAcquireFailure(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	// Create a minimal git repo so guardBegin records an active ref-guard run.
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-q", "-m", "init"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	sock := startCustomUnixServer(t, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		_, _ = bufio.NewReader(c).ReadBytes('\n')
		_, _ = c.Write([]byte(`{"v":1,"ok":false,"code":75,"error":"refused"}` + "\n"))
	})

	reg := &Registry{deps: Deps{
		Root:            root,
		ExecContainment: ContainmentOff,
		LeaseBrokerSock: sock,
	}}
	run, err := reg.guardBegin(context.Background())
	if err != nil {
		t.Fatalf("guardBegin: %v", err)
	}
	// Simulate the guarded cleanup path in execCommand when acquireMacLease fails.
	func() {
		guardFinished := false
		defer func() {
			if !guardFinished {
				_, _ = reg.guardFinish(context.WithoutCancel(context.Background()), run, "echo hi")
			}
		}()
		_, leaseErr := reg.acquireMacLease(context.Background(), "echo hi", "adhoc", "manvi:exec")
		if leaseErr == nil {
			t.Fatal("expected refusal error")
		}
	}()

	reg.guard.mu.Lock()
	activeCount := len(reg.guard.active)
	reg.guard.mu.Unlock()
	if activeCount != 0 {
		t.Fatalf("expected r.guard.active to be empty after lease failure, got %d", activeCount)
	}
}

func TestMacLeaseRenewCode75CancelsVerifyAndExecCommand(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	origTTL := macLeaseTTL
	origRenew := macLeaseRenewInterval
	macLeaseTTL = 1 * time.Second
	macLeaseRenewInterval = 150 * time.Millisecond
	t.Cleanup(func() {
		macLeaseTTL = origTTL
		macLeaseRenewInterval = origRenew
	})

	startRejectRenewBroker := func(t *testing.T) string {
		t.Helper()
		return startCustomUnixServer(t, func(c net.Conn) {
			defer func() { _ = c.Close() }()
			line, err := bufio.NewReader(c).ReadBytes('\n')
			if err != nil {
				return
			}
			var req macLeaseRequest
			if err := json.Unmarshal(line, &req); err != nil {
				return
			}
			var resp macLeaseResponse
			switch req.Op {
			case "acquire":
				resp = macLeaseResponse{
					V:  1,
					OK: true,
					Lease: &macLeaseGrant{
						ID:     "lease-20261229-120000-lost01",
						Class:  req.Class,
						Slot:   "heavy-1",
						Holder: req.Holder,
						PID:    req.PID,
					},
				}
			case "renew":
				resp = macLeaseResponse{
					V:     1,
					OK:    false,
					Code:  75,
					Error: `unknown lease "lease-20261229-120000-lost01"`,
				}
			case "release":
				resp = macLeaseResponse{V: 1, OK: true, Released: true}
			}
			out, _ := json.Marshal(resp)
			_, _ = c.Write(append(out, '\n'))
		})
	}

	t.Run("runVerifyCommand cancels child and marks VerdictDegraded on code 75 renew rejection", func(t *testing.T) {
		sock := startRejectRenewBroker(t)
		root := t.TempDir()
		reg := &Registry{deps: Deps{
			Root:            root,
			ExecContainment: ContainmentOff,
			LeaseBrokerSock: sock,
		}}

		report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
		start := time.Now()
		reg.runVerifyCommand(context.Background(), "sleep 30", report)
		elapsed := time.Since(start)

		if elapsed >= 5*time.Second {
			t.Fatalf("expected runVerifyCommand to cancel promptly on renew code 75, took %s", elapsed)
		}
		if report.Verdict != VerdictDegraded {
			t.Fatalf("expected VerdictDegraded on lease loss, got %+v", report)
		}
		joined := strings.Join(report.Degraded, "\n")
		if !strings.Contains(joined, "Mac build lease") || !strings.Contains(joined, "code 75") {
			t.Fatalf("expected degraded lease-loss reason with code 75, got %q", joined)
		}
	})

	t.Run("execCommand cancels child and records degraded lease loss on code 75 renew rejection", func(t *testing.T) {
		sock := startRejectRenewBroker(t)
		reg := newAdvisoryExecRegistry(t, "", nil)
		reg.deps.ExecContainment = ContainmentOff
		reg.deps.LeaseBrokerSock = sock

		start := time.Now()
		res := runExecTool(t, reg, "sleep 30")
		elapsed := time.Since(start)

		if elapsed >= 5*time.Second {
			t.Fatalf("expected execCommand to cancel promptly on renew code 75, took %s", elapsed)
		}
		if !res.IsError {
			t.Fatalf("expected IsError=true on lease loss, got %+v", res)
		}
		if !strings.Contains(res.Text, "Mac build lease loss") || !strings.Contains(res.Text, "code 75") {
			t.Fatalf("expected lease loss reason in result text, got %q", res.Text)
		}
		joined := strings.Join(res.Degraded, "\n")
		if !strings.Contains(joined, "mac lease lost") || !strings.Contains(joined, "code 75") {
			t.Fatalf("expected degraded lease-loss entry with code 75, got %+v", res.Degraded)
		}
	})

	t.Run("repeated renew transport failures past TTL cancel lease context", func(t *testing.T) {
		macLeaseTTL = 1 * time.Second
		macLeaseRenewInterval = 150 * time.Millisecond

		dir, err := os.MkdirTemp("", "manvi-ttl-drop")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sock := filepath.Join(dir, "lease.sock")
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sock, 0o600); err != nil {
			_ = ln.Close()
			t.Fatal(err)
		}
		var (
			mu          sync.Mutex
			dropRenews  bool
			srvClosedCh = make(chan struct{})
		)
		go func() {
			defer close(srvClosedCh)
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					line, err := bufio.NewReader(conn).ReadBytes('\n')
					if err != nil {
						return
					}
					var req macLeaseRequest
					if err := json.Unmarshal(line, &req); err != nil {
						return
					}
					mu.Lock()
					shouldDrop := dropRenews
					mu.Unlock()
					if req.Op == "renew" && shouldDrop {
						// Close without replying to simulate transport failure.
						return
					}
					var resp macLeaseResponse
					if req.Op == "acquire" {
						resp = macLeaseResponse{
							V:  1,
							OK: true,
							Lease: &macLeaseGrant{
								ID:     "lease-20261229-120000-drop01",
								Class:  req.Class,
								Slot:   "heavy-1",
								Holder: req.Holder,
								PID:    req.PID,
							},
						}
					} else {
						resp = macLeaseResponse{V: 1, OK: true, Released: true}
					}
					out, _ := json.Marshal(resp)
					_, _ = conn.Write(append(out, '\n'))
				}(c)
			}
		}()
		t.Cleanup(func() {
			_ = ln.Close()
			<-srvClosedCh
		})

		reg := &Registry{deps: Deps{Root: t.TempDir(), LeaseBrokerSock: sock}}
		lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:verify")
		if err != nil || !lease.acquired {
			t.Fatalf("acquireMacLease failed: err=%v", err)
		}
		defer lease.release()

		mu.Lock()
		dropRenews = true
		mu.Unlock()

		select {
		case <-lease.ctx.Done():
			if lease.lossErr() == nil || !strings.Contains(lease.lossErr().Error(), "past TTL") {
				t.Fatalf("expected past-TTL lossErr, got %v", lease.lossErr())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for lease context cancellation after transport failures exceeded TTL")
		}
	})
}

func TestMacLeaseLossCancelsExecAndVerifyCommands(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	origTTL := macLeaseTTL
	origRenew := macLeaseRenewInterval
	macLeaseTTL = 1 * time.Second
	macLeaseRenewInterval = 100 * time.Millisecond
	t.Cleanup(func() {
		macLeaseTTL = origTTL
		macLeaseRenewInterval = origRenew
	})

	startFencingBroker := func(t *testing.T) (string, *sync.Mutex, *int, *bool) {
		t.Helper()
		var (
			mu         sync.Mutex
			renewCalls int
			released   bool
		)
		sock := startCustomUnixServer(t, func(c net.Conn) {
			defer func() { _ = c.Close() }()
			line, err := bufio.NewReader(c).ReadBytes('\n')
			if err != nil {
				return
			}
			var req macLeaseRequest
			if err := json.Unmarshal(line, &req); err != nil {
				return
			}
			var resp macLeaseResponse
			mu.Lock()
			switch req.Op {
			case "acquire":
				resp = macLeaseResponse{
					V:  1,
					OK: true,
					Lease: &macLeaseGrant{
						ID:     "lease-20261229-120000-fenced",
						Class:  req.Class,
						Slot:   "heavy-1",
						Holder: req.Holder,
						PID:    req.PID,
					},
				}
			case "renew":
				renewCalls++
				resp = macLeaseResponse{
					V:     1,
					OK:    false,
					Code:  75,
					Error: "lease lease-20261229-120000-fenced is fencing after TTL expiry",
				}
			case "release":
				released = true
				resp = macLeaseResponse{V: 1, OK: true, Released: true}
			default:
				resp = macLeaseResponse{V: 1, OK: false, Code: 2, Error: "unknown op"}
			}
			mu.Unlock()
			out, _ := json.Marshal(resp)
			_, _ = c.Write(append(out, '\n'))
		})
		return sock, &mu, &renewCalls, &released
	}

	t.Run("execCommand cancels subprocess and records degraded note on OpRenew Code 75", func(t *testing.T) {
		sock, mu, renewCalls, released := startFencingBroker(t)
		reg := newAdvisoryExecRegistry(t, "", nil)
		reg.deps.ExecContainment = ContainmentOff
		reg.deps.LeaseBrokerSock = sock

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		raw, err := json.Marshal(map[string]string{"command": "sleep 20"})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		res := reg.execCommand(ctx, tools.Call{
			ID:        "lease-loss-exec-1",
			Name:      "devcouncil_exec_command",
			Arguments: raw,
		})
		elapsed := time.Since(start)

		if elapsed >= 2500*time.Millisecond {
			t.Fatalf("execCommand did not cancel subprocess on lease loss (elapsed=%s)", elapsed)
		}
		if !res.IsError {
			t.Fatalf("expected IsError=true after lease-loss cancellation, got res=%+v", res)
		}
		joined := strings.Join(res.Degraded, "\n")
		if !strings.Contains(joined, "lease") || !strings.Contains(joined, "code 75") {
			t.Fatalf("expected degraded note explaining lease loss (code 75), got Degraded=%q Text=%q", res.Degraded, res.Text)
		}
		mu.Lock()
		renews := *renewCalls
		wasReleased := *released
		mu.Unlock()
		if renews < 1 {
			t.Fatalf("expected at least 1 OpRenew call, got %d", renews)
		}
		if !wasReleased {
			t.Fatal("expected OpRelease after lease-loss cancellation")
		}
	})

	t.Run("runVerifyCommand cancels subprocess and records degraded note on OpRenew Code 75", func(t *testing.T) {
		sock, mu, renewCalls, released := startFencingBroker(t)
		reg := &Registry{deps: Deps{
			Root:            t.TempDir(),
			ExecContainment: ContainmentOff,
			LeaseBrokerSock: sock,
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
		start := time.Now()
		reg.runVerifyCommand(ctx, "sleep 20", report)
		elapsed := time.Since(start)

		if elapsed >= 2500*time.Millisecond {
			t.Fatalf("runVerifyCommand did not cancel subprocess on lease loss (elapsed=%s)", elapsed)
		}
		if report.Verdict != VerdictDegraded {
			t.Fatalf("expected VerdictDegraded on lease loss, got %+v", report)
		}
		joined := strings.Join(report.Degraded, "\n")
		if !strings.Contains(joined, "lease") || !strings.Contains(joined, "code 75") {
			t.Fatalf("expected degraded note explaining lease loss (code 75), got Degraded=%q", report.Degraded)
		}
		mu.Lock()
		renews := *renewCalls
		wasReleased := *released
		mu.Unlock()
		if renews < 1 {
			t.Fatalf("expected at least 1 OpRenew call, got %d", renews)
		}
		if !wasReleased {
			t.Fatal("expected OpRelease after lease-loss cancellation")
		}
	})
}

// A command that finished on its own keeps its result when the lease is found
// lost just as it ends; only a command the loss cut short is reported cancelled.
func TestMacLeaseLossAfterCommandEndedKeepsItsResult(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	lease := macLeaseHandle{ctx: ctx, release: func() {}, acquired: true}
	if warning, cancelled := lease.endedCommand(0, nil); cancelled != nil || warning != "" {
		t.Fatalf("a held lease reported cancelled=%v warning=%q", cancelled, warning)
	}
	cancel(&macLeaseLostError{reason: "renewal rejected (code 75)"})
	for _, exitCode := range []int{0, 1} {
		warning, cancelled := lease.endedCommand(exitCode, nil)
		if cancelled != nil || !strings.Contains(warning, "code 75") {
			t.Errorf("exit %d: cancelled=%v warning=%q, want the result kept with a warning", exitCode, cancelled, warning)
		}
	}
	for name, got := range map[string]error{
		"killed":    func() error { _, e := lease.endedCommand(-1, nil); return e }(),
		"cancelled": func() error { _, e := lease.endedCommand(0, context.Canceled); return e }(),
	} {
		if got == nil {
			t.Errorf("%s: the lease loss was not reported as the cause", name)
		}
	}
}
