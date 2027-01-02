//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mvcli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestDaemonClientReusesSocketAcrossControllerHandover(t *testing.T) {
	t.Run("real socket server FIFO handover beyond 315ms", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("socket-served mode needs peer credentials, which only darwin and linux provide")
		}
		dir := shortSocketDir(t)
		store := session.NewStore(filepath.Join(dir, "sessions"))
		t.Cleanup(func() { _ = store.Close() })

		sessID, err := session.NewID()
		if err != nil {
			t.Fatal(err)
		}
		sessLog := newSessionLog()
		if _, err := sessLog.Append(session.TurnStart, map[string]string{"prompt": "seed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Save(sessID, sessLog); err != nil {
			t.Fatal(err)
		}

		runner, err := serve.NewScheduleRunner(serve.ScheduleRunnerConfig{Store: store})
		if err != nil {
			t.Fatal(err)
		}
		sockPath := filepath.Join(dir, "serve.sock")
		ctx, cancel := context.WithCancel(t.Context())
		srv, err := serve.ListenSocket(ctx, serve.SocketConfig{
			Path:      sockPath,
			IdleExit:  time.Minute,
			Scheduler: runner,
			Options:   serve.Options{Modules: []serve.Module{serve.ScheduleModule{Runner: runner}}},
		})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if err := runner.Start(ctx); err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = srv.Serve(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			_ = runner.Close()
			<-done
		})

		// Controller 1 claims the socket and holds it past the legacy 315ms retry budget.
		ctrlConn, err := net.DialTimeout("unix", sockPath, time.Second)
		if err != nil {
			t.Fatalf("dial controller: %v", err)
		}
		defer func() { _ = ctrlConn.Close() }()
		if _, err := ctrlConn.Write([]byte(`{"id":"ctrl-1","op":"serve.status"}` + "\n")); err != nil {
			t.Fatalf("write controller status: %v", err)
		}
		ctrlReader := bufio.NewReader(ctrlConn)
		if _, err := ctrlReader.ReadBytes('\n'); err != nil {
			t.Fatalf("read controller status: %v", err)
		}

		// Start daemonClient mutating call while Controller 1 is active.
		client := &daemonClient{socketPath: sockPath}
		callErrCh := make(chan error, 1)
		go func() {
			_, err := client.CreateSchedule(t.Context(), serve.SessionScheduleCreateParams{
				SessionID: sessID,
				Prompt:    "after handover",
				DelayMS:   int64((time.Hour).Milliseconds()),
				WorkDir:   dir,
			})
			callErrCh <- err
		}()

		// Give daemonClient time to enqueue at s.queue[0] and hit at least one E_CONTROLLER_BUSY,
		// then connect a competing waiter behind it in FIFO order.
		time.Sleep(80 * time.Millisecond)
		competingConn, err := net.DialTimeout("unix", sockPath, time.Second)
		if err != nil {
			t.Fatalf("dial competing waiter: %v", err)
		}
		defer func() { _ = competingConn.Close() }()

		// Hold Controller 1 past the legacy 315ms window (500ms total), then disconnect.
		time.Sleep(450 * time.Millisecond)
		_ = ctrlConn.Close()

		select {
		case err := <-callErrCh:
			if err != nil {
				t.Fatalf("CreateSchedule across controller handover failed: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("CreateSchedule timed out waiting for handover")
		}
	})

	t.Run("single connection reused across busy retries", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "mock.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		var accepts atomic.Int32
		var requests atomic.Int32
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				accepts.Add(1)
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					r := bufio.NewReader(c)
					for {
						line, err := r.ReadBytes('\n')
						if err != nil {
							return
						}
						var req serve.Request
						if err := json.Unmarshal(line, &req); err != nil {
							return
						}
						n := requests.Add(1)
						var resp serve.Response
						if n < 4 {
							resp = serve.Response{
								ID: req.ID,
								Error: &serve.Error{
									Code:      serve.ErrControllerBusy,
									Retryable: true,
									Message:   "controller busy",
								},
							}
						} else {
							resp = serve.Response{
								ID:     req.ID,
								OK:     true,
								Result: json.RawMessage(`{"schedules":[]}`),
							}
						}
						out, _ := json.Marshal(resp)
						if _, err := c.Write(append(out, '\n')); err != nil {
							return
						}
					}
				}(conn)
			}
		}()

		client := &daemonClient{socketPath: sockPath}
		if _, err := client.ListSchedules(t.Context(), serve.SessionScheduleListParams{}); err != nil {
			t.Fatalf("ListSchedules: %v", err)
		}
		_ = ln.Close()
		<-serverDone

		if got := accepts.Load(); got != 1 {
			t.Errorf("accepted %d connections, want 1 (socket must be reused across busy retries)", got)
		}
		if got := requests.Load(); got != 4 {
			t.Errorf("handled %d requests, want 4", got)
		}
	})

	t.Run("stops immediately when daemon closes waiting connection", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "close.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		var accepts atomic.Int32
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				accepts.Add(1)
				r := bufio.NewReader(conn)
				line, err := r.ReadBytes('\n')
				if err == nil {
					var req serve.Request
					_ = json.Unmarshal(line, &req)
					resp, _ := json.Marshal(serve.Response{
						ID:    req.ID,
						Error: &serve.Error{Code: serve.ErrControllerBusy, Retryable: true, Message: "busy"},
					})
					_, _ = conn.Write(append(resp, '\n'))
				}
				_ = conn.Close()
			}
		}()

		client := &daemonClient{socketPath: sockPath}
		err = client.call(t.Context(), serve.OpSessionScheduleCreate, serve.SessionScheduleCreateParams{}, nil)
		if err == nil {
			t.Fatal("expected transport error when daemon closes waiting connection, got nil")
		}
		var srvErr *serve.Error
		if errors.As(err, &srvErr) {
			t.Fatalf("expected transport error after connection close, got serve.Error: %v", err)
		}
		if got := accepts.Load(); got != 1 {
			t.Errorf("accepted %d connections, want 1 (must not reconnect after waiting connection closes)", got)
		}
	})
}

func TestEnsureDaemonDoesNotSpawnOnLiveDaemonStatusErrors(t *testing.T) {
	makeMarkerExe := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		marker := filepath.Join(dir, "spawned.marker")
		exe := filepath.Join(dir, "fake-daemon")
		script := "#!/bin/sh\nprintf spawned > '" + marker + "'\nexit 1\n"
		if err := os.WriteFile(exe, []byte(script), 0o700); err != nil { //nolint:gosec // test executable
			t.Fatal(err)
		}
		return exe, marker
	}

	assertNotSpawned := func(t *testing.T, marker string) {
		t.Helper()
		time.Sleep(50 * time.Millisecond)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("EnsureDaemon spawned a duplicate daemon when Status failed against a live socket (marker %s exists)", marker)
		}
	}

	t.Run("connection closed immediately (maxSocketConns)", func(t *testing.T) {
		t.Setenv("MANVI_STATE_DIR", t.TempDir())
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "serve.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_ = conn.Close()
			}
		}()

		exe, marker := makeMarkerExe(t)
		client := &daemonClient{socketPath: sockPath, exe: exe}
		err = client.EnsureDaemon(t.Context())
		if err == nil {
			t.Fatal("expected error from closed connection, got nil")
		}
		if !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "read serve.status") && !strings.Contains(err.Error(), "write serve.status") {
			t.Errorf("expected transport error from Status, got: %v", err)
		}
		assertNotSpawned(t, marker)
	})

	t.Run("transient status timeout", func(t *testing.T) {
		t.Setenv("MANVI_STATE_DIR", t.TempDir())
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "serve.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		accepted := make(chan net.Conn, 4)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				accepted <- conn
			}
		}()
		t.Cleanup(func() {
			for {
				select {
				case c := <-accepted:
					_ = c.Close()
				default:
					return
				}
			}
		})

		exe, marker := makeMarkerExe(t)
		client := &daemonClient{socketPath: sockPath, exe: exe}
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		err = client.EnsureDaemon(ctx)
		if err == nil {
			t.Fatal("expected timeout error from EnsureDaemon, got nil")
		}
		assertNotSpawned(t, marker)
	})

	t.Run("permission denied on socket directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permission checks")
		}
		t.Setenv("MANVI_STATE_DIR", t.TempDir())
		dir := shortSocketDir(t)
		lockedDir := filepath.Join(dir, "locked")
		if err := os.Mkdir(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sockPath := filepath.Join(lockedDir, "serve.sock")
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

		exe, marker := makeMarkerExe(t)
		client := &daemonClient{socketPath: sockPath, exe: exe}
		err := client.EnsureDaemon(t.Context())
		if err == nil {
			t.Fatal("expected permission error from EnsureDaemon, got nil")
		}
		assertNotSpawned(t, marker)
	})
}

func TestOpenDaemonLogPreservesExistingLogAndReadsPostSpawnTail(t *testing.T) {
	t.Run("openDaemonLog appends without truncating", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "serve.log")

		f1, err := openDaemonLog(logPath)
		if err != nil {
			t.Fatalf("first openDaemonLog: %v", err)
		}
		if _, err := f1.WriteString("live daemon startup\n"); err != nil {
			_ = f1.Close()
			t.Fatal(err)
		}
		_ = f1.Close()

		f2, err := openDaemonLog(logPath)
		if err != nil {
			t.Fatalf("second openDaemonLog: %v", err)
		}
		if _, err := f2.WriteString("second daemon notice\n"); err != nil {
			_ = f2.Close()
			t.Fatal(err)
		}
		_ = f2.Close()

		got, err := os.ReadFile(logPath) //nolint:gosec // temp test file
		if err != nil {
			t.Fatal(err)
		}
		want := "live daemon startup\nsecond daemon notice\n"
		if string(got) != want {
			t.Errorf("serve.log = %q, want %q", string(got), want)
		}
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("log mode = %v, want 0600", info.Mode().Perm())
		}
	})

	t.Run("EnsureDaemon ignores stale pre-spawn log lines and preserves them", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MANVI_STATE_DIR", stateDir)
		logPath := serveDaemonLogPath()
		stale := "stale previous daemon error\n"
		if err := os.WriteFile(logPath, []byte(stale), 0o600); err != nil {
			t.Fatal(err)
		}

		dir := shortSocketDir(t)
		silentExe := filepath.Join(dir, "silent-fail")
		if err := os.WriteFile(silentExe, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // test executable
			t.Fatal(err)
		}
		client := &daemonClient{socketPath: filepath.Join(dir, "serve.sock"), exe: silentExe}
		err := client.EnsureDaemon(t.Context())
		if err == nil {
			t.Fatal("expected EnsureDaemon error for silent failing daemon")
		}
		if strings.Contains(err.Error(), "stale previous daemon error") {
			t.Errorf("EnsureDaemon reported stale pre-spawn log line: %v", err)
		}
		raw, err := os.ReadFile(logPath) //nolint:gosec // temp test file
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != stale {
			t.Errorf("serve.log after silent spawn = %q, want preserved %q", string(raw), stale)
		}

		// Now spawn a daemon that writes a fresh error line and verify both preservation and reporting.
		noisyExe := filepath.Join(dir, "noisy-fail")
		if err := os.WriteFile(noisyExe, []byte("#!/bin/sh\nprintf 'fresh startup failure\\n' >&2\nexit 1\n"), 0o700); err != nil { //nolint:gosec // test executable
			t.Fatal(err)
		}
		client.exe = noisyExe
		err = client.EnsureDaemon(t.Context())
		if err == nil || !strings.Contains(err.Error(), "fresh startup failure") {
			t.Errorf("EnsureDaemon err = %v, want fresh startup failure", err)
		}
		if strings.Contains(err.Error(), "stale previous daemon error") {
			t.Errorf("EnsureDaemon err included stale line: %v", err)
		}
		raw, err = os.ReadFile(logPath) //nolint:gosec // temp test file
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), stale) || !strings.Contains(string(raw), "fresh startup failure\n") {
			t.Errorf("serve.log = %q, want both stale and fresh lines preserved", string(raw))
		}
	})

	t.Run("lastLogLine handles missing, shrunk, and large logs", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing.log")
		if got := lastLogLine(missing, 0); got != "" {
			t.Errorf("missing file: got %q, want empty", got)
		}

		logPath := filepath.Join(dir, "serve.log")
		if err := os.WriteFile(logPath, []byte("rotated line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Offset larger than current file size simulates log truncation/rotation before read.
		if got := lastLogLine(logPath, 500); got != "rotated line" {
			t.Errorf("shrunk file: got %q, want %q", got, "rotated line")
		}

		// Write more than maxDaemonLogTail bytes after offset and verify tail cap still returns last line.
		prefix := "pre-spawn\n"
		bulk := strings.Repeat("x", maxDaemonLogTail+512) + "\nfinal capped line\n"
		if err := os.WriteFile(logPath, []byte(prefix+bulk), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := lastLogLine(logPath, int64(len(prefix))); got != "final capped line" {
			t.Errorf("large post-spawn log: got %q, want %q", got, "final capped line")
		}
	})
}
