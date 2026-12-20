//go:build linux || darwin

package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

func shortMemguardSockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mg-manvi-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "mg.sock")
}

func TestMemguardClientReceivesSnapshotAndStewardConsumesDirectIPCWithMirrorFallback(t *testing.T) {
	sockPath := shortMemguardSockPath(t)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	var connMu sync.Mutex
	var conns []net.Conn
	connReady := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connMu.Lock()
			conns = append(conns, c)
			connMu.Unlock()
			connReady <- c
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		connMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connMu.Unlock()
	})

	client := NewMemguardClient(sockPath, io.Discard)
	t.Cleanup(func() { _ = client.Close() })

	var serverConn net.Conn
	select {
	case serverConn = <-connReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MemguardClient to connect")
	}

	mirrorPath := filepath.Join(t.TempDir(), "memguard", "state.json")
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := now
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	var directCalls atomic.Int32
	steward := NewHostResourceSteward(HostResourceConfig{
		StateFile:         mirrorPath,
		StateMaxAge:       hosttelemetry.DefaultMaxAge,
		SkipInitialSample: true,
		Now:               getNow,
		directSample: func(ctx context.Context, diskPath string) hosttelemetry.HostSnapshot {
			directCalls.Add(1)
			return hosttelemetry.HostSnapshot{
				PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureNormal),
				SampledAtUnixMS: getNow().UnixMilli(),
			}
		},
		diskFreeGiB: func(string) (float64, bool) { return 88.0, true },
	})
	steward.SetMemguardStatusSource(client.Status)
	steward.SetMemguardSnapshotSource(client.LatestSnapshot)

	// 1. Daemon streams a HostSnapshot over IPC; MemguardClient retains it and
	// HostResourceSteward consumes it directly without kernel polling.
	snap1 := hosttelemetry.HostSnapshot{
		PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureWarning),
		Load1:           hosttelemetry.Float64Ptr(6.0),
		Load1PerCPU:     hosttelemetry.Float64Ptr(1.5),
		CPUs:            4,
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(2 * 1024 * 1024 * 1024),
		PhysBytes:       hosttelemetry.Uint64Ptr(64 * 1024 * 1024 * 1024),
		MemAvailMiB:     hosttelemetry.Float64Ptr(4096),
		DiskFreeGiB:     hosttelemetry.Float64Ptr(12), // overwritten by steward's own diskFreeGiB
		SampledAtUnixMS: now.UnixMilli(),
	}
	payload, err := json.Marshal(memguardEvent{Type: "snapshot", Snapshot: &snap1})
	if err != nil {
		t.Fatalf("marshal snapshot event: %v", err)
	}
	if _, err := serverConn.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write snapshot event: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		if got, ok := client.LatestSnapshot(); ok && got.SampledAtUnixMS == snap1.SampledAtUnixMS {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for MemguardClient.LatestSnapshot")
		}
		time.Sleep(5 * time.Millisecond)
	}

	st := steward.Tick(context.Background())
	if directCalls.Load() != 0 {
		t.Fatalf("directSample called %d times while IPC snapshot was fresh, want 0", directCalls.Load())
	}
	if st.Sample.PressureLevel == nil || *st.Sample.PressureLevel != hosttelemetry.PressureWarning {
		t.Fatalf("steward pressure_level = %v, want %d", st.Sample.PressureLevel, hosttelemetry.PressureWarning)
	}
	if st.Sample.DiskFreeGiB == nil || *st.Sample.DiskFreeGiB != 88.0 {
		t.Fatalf("steward disk_free_gib = %v, want 88.0 (own statfs)", st.Sample.DiskFreeGiB)
	}

	// 2. Disconnect the daemon socket; MemguardClient clears its IPC snapshot
	// and HostResourceSteward falls back to the user-owned mirror file.
	_ = ln.Close()
	_ = serverConn.Close()
	deadline = time.Now().Add(3 * time.Second)
	for client.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for MemguardClient disconnect")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := client.LatestSnapshot(); ok {
		t.Fatal("expected LatestSnapshot to return false while disconnected")
	}

	later := now.Add(3 * time.Second)
	clockMu.Lock()
	curNow = later
	clockMu.Unlock()

	snap2 := snap1.Clone()
	snap2.PressureLevel = hosttelemetry.IntPtr(hosttelemetry.PressureCritical)
	snap2.SampledAtUnixMS = later.UnixMilli()
	if err := hosttelemetry.WriteSnapshotAtomic(mirrorPath, snap2); err != nil {
		t.Fatalf("WriteSnapshotAtomic mirror: %v", err)
	}

	st2 := steward.Tick(context.Background())
	if directCalls.Load() != 0 {
		t.Fatalf("directSample called %d times when user mirror was fresh, want 0", directCalls.Load())
	}
	if st2.Sample.PressureLevel == nil || *st2.Sample.PressureLevel != hosttelemetry.PressureCritical {
		t.Fatalf("steward fallback pressure_level = %v, want %d", st2.Sample.PressureLevel, hosttelemetry.PressureCritical)
	}
	if st2.Sample.SampledAtUnixMS != later.UnixMilli() {
		t.Fatalf("steward fallback sampled_at = %d, want %d", st2.Sample.SampledAtUnixMS, later.UnixMilli())
	}
}

func TestCrossComponentAgentMirrorAcceptedByReadHostStateSnapshotAndPreFixRejected(t *testing.T) {
	sockPath := shortMemguardSockPath(t)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	snap := hosttelemetry.HostSnapshot{
		PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureWarning),
		Load1:           hosttelemetry.Float64Ptr(3.2),
		Load1PerCPU:     hosttelemetry.Float64Ptr(0.8),
		CPUs:            4,
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(1024 * 1024 * 1024),
		PhysBytes:       hosttelemetry.Uint64Ptr(64 * 1024 * 1024 * 1024),
		MemAvailMiB:     hosttelemetry.Float64Ptr(6144),
		DiskFreeGiB:     hosttelemetry.Float64Ptr(100),
		SampledAtUnixMS: now.UnixMilli(),
	}

	// Simulated daemon IPC server streams snapshot event on connect.
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		line, err := json.Marshal(memguardEvent{Type: "snapshot", Snapshot: &snap})
		if err != nil {
			return
		}
		_, _ = conn.Write(append(line, '\n'))
	}()

	// Pre-fix daemon-only output: no user mirror exists yet, and a file owned by
	// a different UID (root=0 when running as non-root user) is rejected by
	// hostStateFileTrusted.
	mirrorPath := filepath.Join(t.TempDir(), "memguard", "state.json")
	if _, err := readHostStateSnapshot(mirrorPath, now.Add(time.Second), hosttelemetry.DefaultMaxAge); err == nil {
		t.Fatal("expected pre-fix missing user mirror to fail readHostStateSnapshot")
	}

	// Simulated agent receives the IPC snapshot event and mirrors it atomically
	// as the current user with 0700/0600 permissions.
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("dial simulated daemon: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sc := bufio.NewScanner(conn)
	if !sc.Scan() {
		t.Fatalf("expected snapshot line from daemon: %v", sc.Err())
	}
	var ev memguardEvent
	if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
		t.Fatalf("unmarshal snapshot line: %v", err)
	}
	if ev.Type != "snapshot" || ev.Snapshot == nil {
		t.Fatalf("got event %+v, want snapshot", ev)
	}
	if err := hosttelemetry.WriteSnapshotAtomic(mirrorPath, *ev.Snapshot); err != nil {
		t.Fatalf("agent WriteSnapshotAtomic: %v", err)
	}

	// Post-fix: readHostStateSnapshot accepts the user-owned 0700/0600 mirror.
	got, err := readHostStateSnapshot(mirrorPath, now.Add(time.Second), hosttelemetry.DefaultMaxAge)
	if err != nil {
		t.Fatalf("readHostStateSnapshot(mirror) = %v, want nil", err)
	}
	if got.SampledAtUnixMS != snap.SampledAtUnixMS {
		t.Fatalf("sampled_at = %d, want %d", got.SampledAtUnixMS, snap.SampledAtUnixMS)
	}
	if got.PressureLevel == nil || *got.PressureLevel != hosttelemetry.PressureWarning {
		t.Fatalf("pressure_level = %v, want %d", got.PressureLevel, hosttelemetry.PressureWarning)
	}

	// Verify strict uid == euid trust check still rejects a file owned by a
	// different UID (simulating pre-fix root-owned daemon output).
	fi, err := os.Stat(mirrorPath)
	if err != nil {
		t.Fatalf("stat mirror: %v", err)
	}
	otherEUID := os.Geteuid() + 1
	if err := hostStateFileTrusted(fi, otherEUID); !errors.Is(err, errHostStateUntrusted) {
		t.Fatalf("hostStateFileTrusted(otherEUID) = %v, want errHostStateUntrusted", err)
	}
}
