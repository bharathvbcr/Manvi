package devcouncil

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// testMacBroker implements the exact forge-sched/internal/lease v1 Unix socket
// protocol for hermetic cross-component testing in Manvi.
type testMacBroker struct {
	mu       sync.Mutex
	heavyCap int
	lightCap int
	leases   map[string]macLeaseInfo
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
	ln, err := net.Listen("unix", sock)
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
		leases:   map[string]macLeaseInfo{},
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
		info := macLeaseInfo{
			ID:         id,
			Class:      w.req.Class,
			Slot:       fmt.Sprintf("%s-%d", w.req.Class, count+1),
			Holder:     w.req.Holder,
			PID:        w.req.PID,
			AcquiredAt: time.Now(),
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
	var resp macLeaseResponse
	switch req.Op {
	case "acquire":
		ch := make(chan macLeaseResponse, 1)
		b.mu.Lock()
		b.reapLocked()
		w := &testWaiter{req: req, resp: ch}
		b.waiters = append(b.waiters, w)
		b.scheduleLocked()
		b.mu.Unlock()
		resp = <-ch
	case "release":
		b.mu.Lock()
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
	case "status":
		b.mu.Lock()
		b.reapLocked()
		b.scheduleLocked()
		leases := make([]macLeaseInfo, 0, len(b.leases))
		for _, l := range b.leases {
			leases = append(leases, l)
		}
		waiting := make([]macLeaseWaiterInfo, 0, len(b.waiters))
		for _, w := range b.waiters {
			waiting = append(waiting, macLeaseWaiterInfo{
				Class:    w.req.Class,
				Priority: w.req.Priority,
				Holder:   w.req.Holder,
				PID:      w.req.PID,
			})
		}
		b.mu.Unlock()
		resp = macLeaseResponse{
			V:       1,
			OK:      true,
			Tier:    "clear",
			RawTier: "clear",
			Slots:   map[string]int{"heavy": b.heavyCap, "light": b.lightCap},
			Leases:  leases,
			Waiting: waiting,
		}
	}
	out, _ := json.Marshal(resp)
	_, _ = conn.Write(append(out, '\n'))
}

func TestMacLeaseSanitizedEnvAndForgeRouteEnvOmitWaylodeShimWhenBrokerActive(t *testing.T) {
	shimDir := filepath.Join(t.TempDir(), "lease-bin")
	if err := os.Mkdir(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	sock := filepath.Join(t.TempDir(), "mac-lease.sock")

	t.Setenv("WAYLODE_LEASE_BIN", shimDir)
	t.Setenv("GITPULSE_LEASE_BIN", shimDir)
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("MANVI_LEASE_SOCK", sock)

	checkNoShim := func(t *testing.T, label string, env []string) {
		t.Helper()
		for _, kv := range env {
			if strings.HasPrefix(kv, "WAYLODE_LEASE_BIN=") || strings.HasPrefix(kv, "GITPULSE_LEASE_BIN=") {
				t.Errorf("%s forwarded legacy shim env %s when host broker is active", label, kv)
			}
			if strings.HasPrefix(kv, "PATH=") {
				p := strings.TrimPrefix(kv, "PATH=")
				for _, entry := range filepath.SplitList(p) {
					if filepath.Clean(entry) == filepath.Clean(shimDir) {
						t.Errorf("%s kept WAYLODE_LEASE_BIN %q on PATH (%q) when host broker is active", label, shimDir, p)
					}
				}
			}
		}
	}

	checkNoShim(t, "sanitizedEnv", sanitizedEnv(workDir))
	frEnv := forgeRouteEnvFor(workDir, true, sock)
	checkNoShim(t, "forgeRouteEnvFor", frEnv)
	if !slices.Contains(frEnv, "FORGE_MAC_LEASE_SOCK="+sock) {
		t.Errorf("forgeRouteEnvFor did not forward FORGE_MAC_LEASE_SOCK=%s", sock)
	}

	// Backward compatibility: when host broker is NOT active, sanitizedEnv still prepends WAYLODE_LEASE_BIN.
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")
	t.Setenv("PATH", "/usr/bin"+string(os.PathListSeparator)+"/bin")
	legacyEnv := sanitizedEnv(workDir)
	foundShim := false
	for _, kv := range legacyEnv {
		if strings.HasPrefix(kv, "PATH=") {
			parts := filepath.SplitList(strings.TrimPrefix(kv, "PATH="))
			if len(parts) > 0 && parts[0] == shimDir {
				foundShim = true
			}
		}
	}
	if !foundShim {
		t.Fatalf("legacy fallback without host broker did not preserve WAYLODE_LEASE_BIN on PATH")
	}
}

func TestMacLeaseAcquiredBeforeContainedCommandAndReleasedOnCompletionAndCrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket broker test requires unix")
	}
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

	// Run runVerifyCommand against the host broker and prove the lease is held while
	// the command executes, then released immediately on completion.
	marker := filepath.Join(t.TempDir(), "started")
	gateFile := filepath.Join(t.TempDir(), "continue")
	cmd := fmt.Sprintf("touch %q; while [ ! -f %q ]; do sleep 0.02; done", marker, gateFile)

	reg := &Registry{deps: Deps{
		Root:            root,
		ExecContainment: ContainmentOff,
		LeaseBrokerSock: sock,
	}}
	report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		reg.runVerifyCommand(context.Background(), "go test ./... && "+cmd, report)
	}()

	// Wait until the command is running, or check that the lease is acquired.
	// Note: "go test ./..." would actually invoke go; use a heavy-classified verify.sh invocation instead.
	_ = os.WriteFile(gateFile, []byte("go"), 0o644)
	<-done

	// Now run a deterministic heavy command (verify.sh) that pauses so we can inspect active lease mid-flight.
	marker2 := filepath.Join(t.TempDir(), "started2")
	gateFile2 := filepath.Join(t.TempDir(), "continue2")
	verifyScript := filepath.Join(root, "verify.sh")
	scriptBody := fmt.Sprintf("#!/bin/sh\ntouch %q\nwhile [ ! -f %q ]; do sleep 0.02; done\nexit 0\n", marker2, gateFile2)
	if err := os.WriteFile(verifyScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	report2 := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		reg.runVerifyCommand(context.Background(), "sh verify.sh", report2)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker2); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	client := macLeaseClient{socket: sock}
	st, err := client.do(context.Background(), macLeaseRequest{Op: "status"})
	if err != nil || !st.OK {
		t.Fatalf("status while running failed: st=%+v err=%v", st, err)
	}
	if len(st.Leases) != 1 || st.Leases[0].Class != "heavy" || st.Leases[0].PID != os.Getpid() || st.Leases[0].Holder != "manvi:verify" {
		t.Fatalf("expected 1 active PID-bound heavy lease for manvi:verify, got %+v", st.Leases)
	}

	if err := os.WriteFile(gateFile2, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	<-done2
	if report2.Verdict != VerdictPassed {
		t.Fatalf("verify command failed: %+v", report2)
	}

	stAfter, err := client.do(context.Background(), macLeaseRequest{Op: "status"})
	if err != nil || !stAfter.OK || len(stAfter.Leases) != 0 {
		t.Fatalf("expected lease to be released after completion, got %+v err=%v", stAfter.Leases, err)
	}

	// Prove crash / orphan reaping: bind a lease to a child process, SIGKILL it without releasing,
	// and verify the broker reaps the orphaned lease.
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	cPID := sleeper.Process.Pid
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

	stReaped, err := client.do(context.Background(), macLeaseRequest{Op: "status"})
	if err != nil || !stReaped.OK || len(stReaped.Leases) != 0 {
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
	if runtime.GOOS == "windows" {
		t.Skip("unix socket broker test requires unix")
	}
	sock, broker := startTestMacLeaseBroker(t, 1, 2)
	client := macLeaseClient{socket: sock}

	// Hold the single heavy slot while two verify commands queue with different priorities.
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
		rel, _, err := reg.acquireMacLease(context.Background(), "cargo test", "adhoc", "manvi:adhoc")
		if err == nil {
			order <- "adhoc"
			rel()
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := client.do(context.Background(), macLeaseRequest{Op: "status"})
		if len(st.Waiting) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	go func() {
		rel, _, err := reg.acquireMacLease(context.Background(), "cargo test", "gate", "manvi:gate")
		if err == nil {
			order <- "gate"
			rel()
		}
	}()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := client.do(context.Background(), macLeaseRequest{Op: "status"})
		if len(st.Waiting) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Release the initial hold -> gate must be granted before adhoc.
	if _, err := client.do(context.Background(), macLeaseRequest{Op: "release", ID: hold.Lease.ID}); err != nil {
		t.Fatal(err)
	}
	first := <-order
	second := <-order
	if first != "gate" || second != "adhoc" {
		t.Fatalf("expected priority order [gate, adhoc], got [%s, %s] (events=%v)", first, second, broker.events)
	}
}

func TestMacLeaseFailsOpenCleanlyWhenBrokerNotRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test requires unix")
	}
	root := t.TempDir()
	reg := &Registry{deps: Deps{
		Root:            root,
		ExecContainment: ContainmentOff,
		LeaseBrokerSock: filepath.Join(t.TempDir(), "not-running.sock"),
	}}
	report := &PathReport{Verdict: VerdictPassed, Source: "verify_command"}
	reg.runVerifyCommand(context.Background(), "true", report)
	if report.Verdict != VerdictPassed {
		t.Fatalf("expected verify command to fail open and pass when broker is down, got %+v", report)
	}
	if len(report.Degraded) == 0 || !strings.Contains(report.Degraded[0], "mac lease broker unreachable") {
		t.Fatalf("expected clear degraded note when broker is down, got %+v", report.Degraded)
	}
}
