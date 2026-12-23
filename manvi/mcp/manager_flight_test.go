package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const flightStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

func main() {
	mode := ""
	pidFile := ""
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	if len(os.Args) > 2 {
		pidFile = os.Args[2]
	}
	if pidFile != "" {
		if f, err := os.OpenFile(pidFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, os.Getpid())
			f.Close()
		}
	}

	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if mode == "hang-ignore-eof" {
				time.Sleep(time.Hour)
			}
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil {
			continue
		}
		id := q["id"]
		if id == nil {
			continue
		}
		method, _ := q["method"].(string)
		switch {
		case method == "initialize":
			switch mode {
			case "slow-init-slow-call":
				time.Sleep(1300 * time.Millisecond)
			case "delayed-init":
				time.Sleep(400 * time.Millisecond)
			case "hang-init", "hang-ignore-eof":
				continue
			}
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-11-25"},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		case method == "tools/call":
			if mode == "slow-init-slow-call" {
				time.Sleep(2500 * time.Millisecond)
			}
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "ok"}},
				},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		}
	}
}
`

var (
	flightStubOnce sync.Once
	flightStubPath string
	flightStubErr  error
)

func buildFlightStub(t *testing.T) string {
	t.Helper()
	flightStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mcp-flight-stub")
		if err != nil {
			flightStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(flightStubSource), 0o600); err != nil {
			flightStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("flight-stub"))
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			flightStubErr = fmt.Errorf("building flight stub: %w\n%s", err, out)
			return
		}
		flightStubPath = bin
	})
	if flightStubErr != nil {
		t.Fatal(flightStubErr)
	}
	return flightStubPath
}

func readSpawnPIDs(t *testing.T, path string) []int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, line := range strings.Fields(string(raw)) {
		pid, err := strconv.Atoi(line)
		if err != nil {
			t.Fatalf("invalid pid %q in %s: %v", line, path, err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func waitForSpawnPIDs(t *testing.T, path string, want int, timeout time.Duration) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pids := readSpawnPIDs(t, path)
		if len(pids) >= want {
			return pids
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d spawned pid(s) in %s; got %v", want, path, readSpawnPIDs(t, path))
	return nil
}

func TestStartupTimeoutSecondsValidationAndFingerprint(t *testing.T) {
	m := NewManager(t.TempDir())

	if err := m.RegisterServer(ServerConfig{
		Name:                  "neg",
		Command:               "echo",
		StartupTimeoutSeconds: -1,
	}); err == nil {
		t.Fatal("negative startup_timeout_seconds was accepted")
	}

	if err := m.RegisterServer(ServerConfig{
		Name:                  "over",
		Command:               "echo",
		StartupTimeoutSeconds: maxTimeoutSeconds + 1,
	}); err == nil {
		t.Fatal("startup_timeout_seconds over maxTimeoutSeconds was accepted")
	}

	if err := m.RegisterServer(ServerConfig{
		Name:                  "zero",
		Command:               "echo",
		StartupTimeoutSeconds: 0,
	}); err != nil {
		t.Fatalf("startup_timeout_seconds=0 was rejected: %v", err)
	}

	if err := m.RegisterServer(ServerConfig{
		Name:                  "max",
		Command:               "echo",
		StartupTimeoutSeconds: maxTimeoutSeconds,
	}); err != nil {
		t.Fatalf("startup_timeout_seconds=%d was rejected: %v", maxTimeoutSeconds, err)
	}

	// JSON decoding
	var decoded ServerConfig
	if err := json.Unmarshal([]byte(`{"command":"x","startup_timeout_seconds":45,"timeout_seconds":15}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.StartupTimeoutSeconds != 45 || decoded.TimeoutSeconds != 15 {
		t.Fatalf("decoded = %+v, want StartupTimeoutSeconds=45 TimeoutSeconds=15", decoded)
	}

	// Fingerprint stability when StartupTimeoutSeconds is zero vs non-zero.
	base := ServerConfig{Name: "s", Command: "echo", Args: []string{"hi"}}
	withZero := base
	withZero.StartupTimeoutSeconds = 0
	if Fingerprint(base) != Fingerprint(withZero) {
		t.Fatal("zero StartupTimeoutSeconds changed the authorization fingerprint")
	}
	if Fingerprint(base) != legacyFingerprint(base) {
		t.Fatal("omitting StartupTimeoutSeconds changed the legacy fingerprint baseline")
	}

	withStartup := base
	withStartup.StartupTimeoutSeconds = 45
	if Fingerprint(base) == Fingerprint(withStartup) {
		t.Fatal("non-zero StartupTimeoutSeconds did not change the authorization fingerprint")
	}

	withOtherStartup := base
	withOtherStartup.StartupTimeoutSeconds = 30
	if Fingerprint(withStartup) == Fingerprint(withOtherStartup) {
		t.Fatal("different StartupTimeoutSeconds values produced the same fingerprint")
	}
}

func TestTimeoutDurationValidationFingerprintAndReapproval(t *testing.T) {
	maxDur := time.Duration(maxTimeoutSeconds) * time.Second

	t.Run("a file-decoded declaration may not set the legacy timeout at all", func(t *testing.T) {
		m := NewManager(t.TempDir())
		cases := []struct {
			name    string
			timeout time.Duration
		}{
			{name: "neg-ns", timeout: -1},
			{name: "thirty-ns", timeout: 30},
			{name: "subsecond", timeout: 50 * time.Millisecond},
			{name: "exact-max", timeout: maxDur},
			{name: "over-by-1ns", timeout: maxDur + time.Nanosecond},
		}
		for _, tc := range cases {
			err := m.register(ServerConfig{
				Name:    tc.name,
				Command: "echo",
				Timeout: tc.timeout,
			}, OriginWorkspace, "mcp.json")
			if err == nil {
				t.Fatalf("%s (timeout=%s) was accepted from a declaration file", tc.name, tc.timeout)
			}
			for _, want := range []string{tc.name, "legacy", "timeout_seconds", strconv.Itoa(maxTimeoutSeconds)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s error %q does not mention %q", tc.name, err.Error(), want)
				}
			}
		}
		if got := len(m.Skipped()); got != len(cases) {
			t.Fatalf("Skipped() has %d entries, want %d: %+v", got, len(cases), m.Skipped())
		}
		if names := m.ServerNames(); len(names) != 0 {
			t.Fatalf("refused declarations were registered: %v", names)
		}
		if err := m.register(ServerConfig{Name: "zero", Command: "echo"}, OriginWorkspace, "mcp.json"); err != nil {
			t.Fatalf("a declaration that leaves timeout unset was refused: %v", err)
		}
	})

	t.Run("a program declaration keeps the [0, max] bound", func(t *testing.T) {
		m := NewManager(t.TempDir())
		for _, tc := range []struct {
			name    string
			timeout time.Duration
		}{
			{name: "neg-ns", timeout: -1},
			{name: "neg-sec", timeout: -time.Second},
			{name: "over-by-1ns", timeout: maxDur + time.Nanosecond},
			{name: "over-by-1s", timeout: maxDur + time.Second},
		} {
			err := m.RegisterServer(ServerConfig{Name: tc.name, Command: "echo", Timeout: tc.timeout})
			if err == nil {
				t.Fatalf("%s (timeout=%s) was accepted", tc.name, tc.timeout)
			}
			for _, want := range []string{tc.name, tc.timeout.String(), strconv.Itoa(maxTimeoutSeconds)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s error %q does not mention %q", tc.name, err.Error(), want)
				}
			}
		}
		for _, tc := range []struct {
			name    string
			timeout time.Duration
		}{
			{name: "zero", timeout: 0},
			{name: "subsecond", timeout: 50 * time.Millisecond},
			{name: "exact-max", timeout: maxDur},
		} {
			if err := m.RegisterServer(ServerConfig{Name: tc.name, Command: "echo", Timeout: tc.timeout}); err != nil {
				t.Fatalf("%s (timeout=%s) was rejected: %v", tc.name, tc.timeout, err)
			}
		}
	})

	t.Run("fingerprint stability and sensitivity", func(t *testing.T) {
		base := ServerConfig{Name: "s", Command: "echo", Args: []string{"hi"}}
		withZero := base
		withZero.Timeout = 0
		if Fingerprint(base) != Fingerprint(withZero) {
			t.Fatal("zero Timeout changed the authorization fingerprint")
		}
		if Fingerprint(base) != legacyFingerprint(base) {
			t.Fatal("omitting Timeout changed the legacy fingerprint baseline")
		}
		withTimeout := base
		withTimeout.Timeout = 50 * time.Millisecond
		if Fingerprint(base) == Fingerprint(withTimeout) {
			t.Fatal("non-zero Timeout did not change the authorization fingerprint")
		}
		withOtherTimeout := base
		withOtherTimeout.Timeout = maxDur
		if Fingerprint(withTimeout) == Fingerprint(withOtherTimeout) {
			t.Fatal("different Timeout values produced the same fingerprint")
		}
	})

	t.Run("an earlier approval does not let a legacy timeout load", func(t *testing.T) {
		cfg := ServerConfig{Name: "legacy-timeout", Command: "echo", Timeout: 30 * time.Second}
		for name, approve := range map[string]func(t *testing.T){
			"in the environment": func(t *testing.T) {
				isolateTrust(t)
				t.Setenv(TrustListEnv, legacyFingerprint(cfg)+","+Fingerprint(cfg))
			},
			"in the trust file": func(t *testing.T) {
				writeTrust(t, isolateTrust(t), legacyFingerprint(cfg), Fingerprint(cfg))
			},
		} {
			t.Run(name, func(t *testing.T) {
				approve(t)
				m := NewManager(t.TempDir())
				err := m.register(cfg, OriginWorkspace, "mcp.json")
				if err == nil {
					t.Fatal("an approved declaration that sets the legacy timeout was registered")
				}
				if !strings.Contains(err.Error(), "timeout_seconds") {
					t.Errorf("refusal does not name timeout_seconds: %v", err)
				}
			})
		}
	})
}

func TestStartupTimeoutResolution(t *testing.T) {
	cases := []struct {
		name string
		cfg  ServerConfig
		want time.Duration
	}{
		{
			name: "StartupTimeoutSeconds wins over Timeout and TimeoutSeconds",
			cfg:  ServerConfig{StartupTimeoutSeconds: 45, Timeout: 2 * time.Second, TimeoutSeconds: 15},
			want: 45 * time.Second,
		},
		{
			name: "falls back to Timeout when StartupTimeoutSeconds is zero",
			cfg:  ServerConfig{Timeout: 2500 * time.Millisecond, TimeoutSeconds: 15},
			want: 2500 * time.Millisecond,
		},
		{
			name: "falls back to TimeoutSeconds when StartupTimeoutSeconds and Timeout are zero",
			cfg:  ServerConfig{TimeoutSeconds: 15},
			want: 15 * time.Second,
		},
		{
			name: "falls back to defaultInitTimeout when all are zero",
			cfg:  ServerConfig{},
			want: defaultInitTimeout,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := startupTimeout(tc.cfg); got != tc.want {
				t.Fatalf("startupTimeout(%+v) = %s, want %s", tc.cfg, got, tc.want)
			}
		})
	}
}

func TestManagerStartupTimeoutGovernsInitializeWhileTimeoutSecondsGovernsCalls(t *testing.T) {
	stub := buildFlightStub(t)
	pidFile := filepath.Join(t.TempDir(), "pids")

	m := NewManager(t.TempDir())
	t.Cleanup(m.CloseAll)
	if err := m.RegisterServer(ServerConfig{
		Name:                  "slowboot",
		Command:               stub,
		Args:                  []string{"slow-init-slow-call", pidFile},
		StartupTimeoutSeconds: 3,
		TimeoutSeconds:        1,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Initialize takes ~1.3s, which exceeds TimeoutSeconds (1s) but fits within
	// StartupTimeoutSeconds (3s).
	client, err := m.Client(ctx, "slowboot")
	if err != nil {
		t.Fatalf("expected startup to succeed under StartupTimeoutSeconds=3, got: %v", err)
	}
	if !client.Alive() {
		t.Fatal("expected live client after startup")
	}

	// Subsequent CallTool takes ~2.5s, which must time out under TimeoutSeconds (1s).
	start := time.Now()
	_, err = m.CallTool(ctx, "slowboot", "ping", map[string]any{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected CallTool to time out under TimeoutSeconds=1")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CallTool err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed < 700*time.Millisecond || elapsed > 2200*time.Millisecond {
		t.Fatalf("CallTool elapsed = %s, expected near 1s TimeoutSeconds", elapsed)
	}
}

func TestManagerDetachedFlightSurvivesLeaderCancellation(t *testing.T) {
	stub := buildFlightStub(t)
	pidFile := filepath.Join(t.TempDir(), "pids")

	m := NewManager(t.TempDir())
	t.Cleanup(m.CloseAll)
	if err := m.RegisterServer(ServerConfig{
		Name:                  "shared",
		Command:               stub,
		Args:                  []string{"delayed-init", pidFile},
		StartupTimeoutSeconds: 5,
	}); err != nil {
		t.Fatal(err)
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()

	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := m.Client(leaderCtx, "shared")
		leaderErrCh <- err
	}()

	// Wait until the leader has spawned the server and the flight is in progress.
	waitForSpawnPIDs(t, pidFile, 1, 5*time.Second)

	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWaiter()
	type waiterRes struct {
		client *Client
		err    error
	}
	waiterCh := make(chan waiterRes, 1)
	go func() {
		c, err := m.Client(waiterCtx, "shared")
		waiterCh <- waiterRes{c, err}
	}()

	// Give the waiter a moment to attach to the in-flight connection, then cancel leader.
	time.Sleep(40 * time.Millisecond)
	cancelLeader()

	select {
	case err := <-leaderErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not return after cancellation")
	}

	select {
	case res := <-waiterCh:
		if res.err != nil {
			t.Fatalf("waiter failed after leader canceled: %v", res.err)
		}
		if res.client == nil || !res.client.Alive() {
			t.Fatal("waiter did not receive a live client")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not receive initialized client")
	}

	pids := readSpawnPIDs(t, pidFile)
	if len(pids) != 1 {
		t.Fatalf("server spawned %d times (%v), want exactly 1", len(pids), pids)
	}
}

func TestManagerStartupTimeoutWithMultipleWaitersSpawnsOnce(t *testing.T) {
	stub := buildFlightStub(t)
	pidFile := filepath.Join(t.TempDir(), "pids")

	m := NewManager(t.TempDir())
	t.Cleanup(m.CloseAll)
	if err := m.RegisterServer(ServerConfig{
		Name:                  "hung",
		Command:               stub,
		Args:                  []string{"hang-init", pidFile},
		StartupTimeoutSeconds: 1,
	}); err != nil {
		t.Fatal(err)
	}

	const waiters = 3
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	errs := make([]error, waiters)
	var wg sync.WaitGroup
	wg.Add(waiters)
	for i := range waiters {
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = m.Client(ctx, "hung")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiter %d: err = %v, want context.DeadlineExceeded", i, err)
		}
	}

	pids := readSpawnPIDs(t, pidFile)
	if len(pids) != 1 {
		t.Fatalf("server spawned %d times (%v), want exactly 1 (no sequential respawns)", len(pids), pids)
	}
}
