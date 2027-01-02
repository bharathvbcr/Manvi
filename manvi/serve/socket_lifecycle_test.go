package serve

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type stubHoldSession struct {
	ManagedSession
}

// TestWatchIdleDelaysExitForAllBackgroundRunners verifies that watchIdle stays
// alive while any of VerifyRunner, ScanRunner (active or stopping),
// EnhancementRunner (active inference or active automatic work), ManagedRunner
// process reapers, or armed follow-up queues are active, and exits once they clear.
func TestWatchIdleDelaysExitForAllBackgroundRunners(t *testing.T) {
	idle := 120 * time.Millisecond

	t.Run("verify runner active job", func(t *testing.T) {
		vr := &VerifyRunner{jobs: map[string]*verifyJob{"req-1": {cancel: func() {}, done: make(chan struct{})}}}
		h := startSocketServer(t, SocketConfig{
			Options:            hostOpts(),
			IdleExit:           idle,
			BackgroundActivity: CombineBackgroundActivity(nil, vr, nil, nil),
		})
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while VerifyRunner had an active job:\n%s", h.log.String())
		}
		vr.mu.Lock()
		delete(vr.jobs, "req-1")
		vr.mu.Unlock()
		h.await()
		if h.err != nil {
			t.Fatalf("idle exit returned error: %v", h.err)
		}
	})

	t.Run("scan runner active and stopping", func(t *testing.T) {
		sr := &ScanRunner{
			jobs:   map[string]*scanJob{},
			active: map[string]*scanJob{"/repo": {cancel: func() {}}},
		}
		h := startSocketServer(t, SocketConfig{
			Options:            hostOpts(),
			IdleExit:           idle,
			BackgroundActivity: CombineBackgroundActivity(nil, nil, sr, nil),
		})
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while ScanRunner had an active scan:\n%s", h.log.String())
		}
		// Move from active to stopping (simulates Cancel while goroutine is still winding down).
		sr.mu.Lock()
		delete(sr.active, "/repo")
		sr.stopping = 1
		sr.mu.Unlock()
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while ScanRunner had a stopping scan:\n%s", h.log.String())
		}
		sr.mu.Lock()
		sr.stopping = 0
		sr.mu.Unlock()
		h.await()
		if h.err != nil {
			t.Fatalf("idle exit returned error: %v", h.err)
		}
	})

	t.Run("enhancement runner active inference", func(t *testing.T) {
		er := &EnhancementRunner{
			active: &enhancementJob{id: "enh-1", cancel: func() {}, done: make(chan struct{})},
		}
		h := startSocketServer(t, SocketConfig{
			Options:            hostOpts(),
			IdleExit:           idle,
			BackgroundActivity: CombineBackgroundActivity(nil, nil, nil, er),
		})
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while EnhancementRunner had active inference:\n%s", h.log.String())
		}
		er.mu.Lock()
		er.active = nil
		er.mu.Unlock()
		h.await()
		if h.err != nil {
			t.Fatalf("idle exit returned error: %v", h.err)
		}
	})

	t.Run("enhancement runner running automatic work", func(t *testing.T) {
		er := &EnhancementRunner{
			automatic: &automaticWorker{status: AutomaticStatus{OK: true, State: "waiting"}},
		}
		h := startSocketServer(t, SocketConfig{
			Options:            hostOpts(),
			IdleExit:           idle,
			BackgroundActivity: CombineBackgroundActivity(nil, nil, nil, er),
		})
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while EnhancementRunner automatic worker was waiting:\n%s", h.log.String())
		}
		// Transitioning automatic worker to idle allows the daemon to idle-exit.
		er.mu.Lock()
		er.automatic.status = AutomaticStatus{OK: true, State: "idle"}
		er.mu.Unlock()
		h.await()
		if h.err != nil {
			t.Fatalf("idle exit returned error: %v", h.err)
		}
	})

	t.Run("managed hold reaper active", func(t *testing.T) {
		hold := &blockedCheckout{session: stubHoldSession{}, runID: "run-1", gaveUp: false}
		// A failed-restore record (session == nil) has no reaper and must not block idle exit.
		failedRestore := &blockedCheckout{reason: "restore failed"}
		mr := &ManagedRunner{
			jobs:    map[string]*managedJob{},
			follows: map[string]*armedFollow{},
			blocked: []*blockedCheckout{hold, failedRestore},
		}
		h := startSocketServer(t, SocketConfig{
			Options:            hostOpts(),
			Managed:            mr,
			IdleExit:           idle,
			BackgroundActivity: CombineBackgroundActivity(mr, nil, nil, nil),
		})
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while ManagedRunner had an active process reaper:\n%s", h.log.String())
		}
		// Once the reaper gives up (or releases), idle exit proceeds despite failedRestore.
		mr.mu.Lock()
		hold.gaveUp = true
		mr.mu.Unlock()
		h.await()
		if h.err != nil {
			t.Fatalf("idle exit returned error: %v", h.err)
		}
	})

	t.Run("managed armed follow queue", func(t *testing.T) {
		follow := &armedFollow{threadID: "t1", message: "next step", taken: false}
		mr := &ManagedRunner{
			jobs:    map[string]*managedJob{},
			follows: map[string]*armedFollow{"run-1": follow},
		}
		h := startSocketServer(t, SocketConfig{
			Options:            hostOpts(),
			Managed:            mr,
			IdleExit:           idle,
			BackgroundActivity: CombineBackgroundActivity(mr, nil, nil, nil),
		})
		time.Sleep(3 * idle)
		if h.hasExited() {
			t.Fatalf("server exited while ManagedRunner had an armed follow queue:\n%s", h.log.String())
		}
		// Once the follow-up is taken, it no longer holds the server alive.
		mr.mu.Lock()
		follow.taken = true
		mr.mu.Unlock()
		h.await()
		if h.err != nil {
			t.Fatalf("idle exit returned error: %v", h.err)
		}
	})
}

// TestWatchIdleSubMillisecondServeStatusResetsTimer proves that brief
// serve.status health checks completing in under a millisecond reset the idle
// timer even when watchIdle polls on a 1-second interval.
func TestWatchIdleSubMillisecondServeStatusResetsTimer(t *testing.T) {
	setForTest(t, &idlePollInterval, time.Second)
	idle := 1500 * time.Millisecond
	h := startSocketServer(t, SocketConfig{
		Options:  hostOpts(),
		IdleExit: idle,
	})

	// Send brief serve.status connections every 700ms for 2.8s (well past IdleExit).
	// Each connection finishes in < 1ms, between the 1-second poll ticks.
	for i := range 4 {
		time.Sleep(700 * time.Millisecond)
		if h.hasExited() {
			t.Fatalf("server exited before health check %d despite periodic sub-millisecond serve.status calls:\n%s", i+1, h.log.String())
		}
		c := h.dial()
		resp := c.call(OpServeStatus, nil)
		if !resp.OK {
			t.Fatalf("serve.status failed: %+v", resp.Error)
		}
		c.close()
	}
	if h.hasExited() {
		t.Fatalf("server exited while periodic sub-millisecond serve.status checks were active:\n%s", h.log.String())
	}

	// Once health checks stop, the server exits cleanly after IdleExit.
	h.await()
	if h.err != nil {
		t.Fatalf("idle exit returned error: %v", h.err)
	}
}

// TestListenSocketConcurrentStaleSocketRace launches multiple ListenSocket
// calls simultaneously against a stale socket path and verifies that exactly
// one succeeds, its bound socket remains intact, and the sibling lockfile is 0600.
func TestListenSocketConcurrentStaleSocketRace(t *testing.T) {
	dir := socketTestDir(t)
	path := filepath.Join(dir, "s")

	// Create a stale socket file that nothing is listening on.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}

	const workers = 12
	start := make(chan struct{})
	type result struct {
		srv *SocketServer
		err error
	}
	results := make(chan result, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			srv, err := ListenSocket(t.Context(), SocketConfig{
				Path:     path,
				Options:  hostOpts(),
				IdleExit: time.Hour,
			})
			results <- result{srv: srv, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	var winner *SocketServer
	var errs []error
	for r := range results {
		if r.err == nil {
			if winner != nil {
				_ = r.srv.Close()
				t.Fatal("more than one concurrent ListenSocket succeeded")
			}
			winner = r.srv
		} else {
			errs = append(errs, r.err)
		}
	}
	if winner == nil {
		t.Fatalf("no concurrent ListenSocket succeeded; errors: %v", errs)
	}
	if len(errs) != workers-1 {
		t.Fatalf("expected %d failures, got %d", workers-1, len(errs))
	}

	// Verify sibling lockfile exists with 0600 permissions.
	lockInfo, err := os.Lstat(path + ".lock")
	if err != nil {
		t.Fatalf("stat lockfile: %v", err)
	}
	if !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm() != socketFileMode {
		t.Fatalf("lockfile mode = %v, want regular 0600", lockInfo.Mode())
	}

	// Serve on the winner and verify its bound socket was never unlinked by losers.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- winner.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	c := dialSocket(t, path)
	if !c.call(OpHello, HelloParams{Protocol: ProtocolVersion}).OK {
		t.Fatal("winner socket failed to serve hello")
	}
	if info, err := os.Lstat(path); err != nil || !os.SameFile(info, winner.made) {
		t.Fatalf("socket file at %s is not the winner's bound socket: %v", path, err)
	}
}

// TestListenSocketRefusesSymlinkedLockfile ensures O_NOFOLLOW rejects a symlink
// at <socket>.lock without touching its target.
func TestListenSocketRefusesSymlinkedLockfile(t *testing.T) {
	dir := socketTestDir(t)
	target := filepath.Join(dir, "precious")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	if err := os.Symlink(target, path+".lock"); err != nil {
		t.Fatal(err)
	}
	_, err := ListenSocket(t.Context(), SocketConfig{
		Path:     path,
		Options:  hostOpts(),
		IdleExit: time.Hour,
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symlink refusal for lockfile, got: %v", err)
	}
	if got := readSocketTestFile(t, target); got != "keep" {
		t.Fatalf("symlink target was modified: %q", got)
	}
}

// TestSocketShutdownClosesRunnersBeforeUnlinkAndUnlock verifies that
// managed.Close(), runner.Close(), scan.Close(), and verify.Close() finish
// before the Unix socket file is unlinked and <socket>.lock is released.
func TestSocketShutdownClosesRunnersBeforeUnlinkAndUnlock(t *testing.T) {
	dir := socketTestDir(t)
	path := filepath.Join(dir, "s")
	uid := uint32(os.Geteuid()) // #nosec G115 -- peerCredSupported platforms have non-negative uid

	mr := &ManagedRunner{jobs: map[string]*managedJob{}, follows: map[string]*armedFollow{}}
	er := &EnhancementRunner{}
	sr := &ScanRunner{jobs: map[string]*scanJob{}, active: map[string]*scanJob{}}
	vr := &VerifyRunner{jobs: map[string]*verifyJob{}}

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	onShutdownEntered := make(chan struct{})
	releaseShutdown := make(chan struct{})
	var shutdownCheckErr error

	h := startSocketServer(t, SocketConfig{
		Path:     path,
		Options:  hostOpts(),
		Managed:  mr,
		IdleExit: time.Hour,
		OnShutdown: func() error {
			close(onShutdownEntered)
			<-releaseShutdown

			// Socket file must still exist and <socket>.lock must still be held
			// while runners are closing.
			if _, err := os.Lstat(path); err != nil {
				shutdownCheckErr = errors.Join(shutdownCheckErr, err)
			}
			if lock, err := acquireSocketLock(path, uid); err == nil {
				_ = lock.Release()
				shutdownCheckErr = errors.Join(shutdownCheckErr, errors.New("lockfile was released before OnShutdown completed"))
			}

			var err error
			err = errors.Join(err, mr.Close())
			record("managed.Close")
			err = errors.Join(err, er.Close())
			record("runner.Close")
			err = errors.Join(err, sr.Close())
			record("scan.Close")
			err = errors.Join(err, vr.Close())
			record("verify.Close")

			// Even right after runners finish closing, unlink and unlock happen
			// only after OnShutdown returns.
			if _, statErr := os.Lstat(path); statErr != nil {
				shutdownCheckErr = errors.Join(shutdownCheckErr, errors.New("socket unlinked before OnShutdown returned"))
			}
			return err
		},
	})

	// Trigger shutdown.
	h.cancel()

	select {
	case <-onShutdownEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("OnShutdown was not called during shutdown")
	}

	// While OnShutdown is blocked closing runners, a concurrent daemon start
	// must be refused because <socket>.lock is still held.
	if _, err := ListenSocket(t.Context(), SocketConfig{Path: path, Options: hostOpts(), IdleExit: time.Hour}); err == nil {
		t.Fatal("a restarting daemon bound the socket while the exiting daemon was still closing runners")
	}

	close(releaseShutdown)
	h.await()
	if h.err != nil {
		t.Fatalf("Serve returned error: %v", h.err)
	}
	if shutdownCheckErr != nil {
		t.Fatalf("shutdown ordering violation: %v", shutdownCheckErr)
	}

	wantOrder := []string{"managed.Close", "runner.Close", "scan.Close", "verify.Close"}
	if len(events) != len(wantOrder) {
		t.Fatalf("got events %v, want %v", events, wantOrder)
	}
	for i, w := range wantOrder {
		if events[i] != w {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", i, events[i], w, events)
		}
	}

	// After Serve returns, the socket must be unlinked and the lockfile released
	// so a restarting daemon can bind immediately.
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket file was not unlinked after shutdown: %v", err)
	}
	next, err := ListenSocket(t.Context(), SocketConfig{Path: path, Options: hostOpts(), IdleExit: time.Hour})
	if err != nil {
		t.Fatalf("restarting daemon could not bind after lockfile release: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Fatalf("closing successor server: %v", err)
	}
}

// TestListenSocketWaitsForExitingDaemonOnShutdownHandoff verifies that a
// successor daemon started right after the outgoing daemon closes its listener
// (so serve.sock returns ECONNREFUSED) waits for OnShutdown to finish and
// release <socket>.lock instead of failing immediately with a lock-held error.
func TestListenSocketWaitsForExitingDaemonOnShutdownHandoff(t *testing.T) {
	dir := socketTestDir(t)
	path := filepath.Join(dir, "s")

	onShutdownEntered := make(chan struct{})
	releaseShutdown := make(chan struct{})

	h := startSocketServer(t, SocketConfig{
		Path:     path,
		Options:  hostOpts(),
		IdleExit: time.Hour,
		OnShutdown: func() error {
			close(onShutdownEntered)
			<-releaseShutdown
			return nil
		},
	})

	// Trigger shutdown and wait until OnShutdown is running and serve.sock
	// refuses connections (the exact moment a host like Waylode spawns a
	// replacement daemon).
	h.cancel()

	select {
	case <-onShutdownEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("OnShutdown was not called during shutdown")
	}

	waitFor(t, "serve.sock to refuse connections", func() bool {
		conn, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(t.Context(), "unix", path)
		if err == nil {
			_ = conn.Close()
			return false
		}
		return errors.Is(err, syscall.ECONNREFUSED)
	})

	type listenResult struct {
		srv *SocketServer
		err error
	}
	successorCh := make(chan listenResult, 1)
	go func() {
		srv, err := ListenSocket(t.Context(), SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
		})
		successorCh <- listenResult{srv: srv, err: err}
	}()

	// The successor must wait while OnShutdown is still in progress (never
	// binding early or failing immediately on EWOULDBLOCK).
	select {
	case res := <-successorCh:
		if res.srv != nil {
			_ = res.srv.Close()
		}
		close(releaseShutdown)
		t.Fatalf("successor returned before OnShutdown completed: srv=%v err=%v", res.srv != nil, res.err)
	case <-time.After(120 * time.Millisecond):
	}

	// Let OnShutdown finish so the exiting daemon unlinks the socket and
	// releases <socket>.lock.
	close(releaseShutdown)
	h.await()
	if h.err != nil {
		t.Fatalf("exiting server Serve returned error: %v", h.err)
	}

	var res listenResult
	select {
	case res = <-successorCh:
	case <-time.After(5 * time.Second):
		t.Fatal("successor ListenSocket did not bind after OnShutdown completed")
	}
	if res.err != nil {
		t.Fatalf("successor ListenSocket failed during shutdown handoff: %v", res.err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- res.srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	c := dialSocket(t, path)
	if !c.call(OpHello, HelloParams{Protocol: ProtocolVersion}).OK {
		t.Fatal("successor socket failed to serve hello")
	}
}

func countOpenFDs(t *testing.T) (int, bool) {
	t.Helper()
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		entries, err := os.ReadDir(dir)
		if err == nil {
			return len(entries), true
		}
	}
	return 0, false
}

// TestListenSocketHandoffBoundedWaitAndContextCancel verifies that:
//   - a cancelled ctx returns the lock-held error promptly without leaking FDs,
//   - an expired lock-wait deadline returns the lock-held error promptly without
//     leaking FDs across retries,
//   - an actively listening daemon still causes ListenSocket to fail fast.
func TestListenSocketHandoffBoundedWaitAndContextCancel(t *testing.T) {
	t.Run("expired lock-wait deadline returns promptly without FD leak", func(t *testing.T) {
		setForTest(t, &socketLockWait, 150*time.Millisecond)
		setForTest(t, &socketLockPollInterval, 10*time.Millisecond)

		dir := socketTestDir(t)
		path := filepath.Join(dir, "s")
		onShutdownEntered := make(chan struct{})
		releaseShutdown := make(chan struct{})

		h := startSocketServer(t, SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
			OnShutdown: func() error {
				close(onShutdownEntered)
				<-releaseShutdown
				return nil
			},
		})
		t.Cleanup(func() {
			select {
			case <-releaseShutdown:
			default:
				close(releaseShutdown)
			}
		})

		h.cancel()
		select {
		case <-onShutdownEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("OnShutdown was not called")
		}
		waitFor(t, "serve.sock to refuse connections", func() bool {
			conn, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(t.Context(), "unix", path)
			if err == nil {
				_ = conn.Close()
				return false
			}
			return errors.Is(err, syscall.ECONNREFUSED)
		})

		beforeFDs, hasFDs := countOpenFDs(t)
		start := time.Now()
		_, err := ListenSocket(t.Context(), SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
		})
		elapsed := time.Since(start)
		afterFDs, _ := countOpenFDs(t)

		close(releaseShutdown)
		h.await()

		if err == nil || !errors.Is(err, errSocketLockHeld) || !strings.Contains(err.Error(), "already being served") {
			t.Fatalf("expected lock-held error on expired deadline, got: %v", err)
		}
		if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
			t.Fatalf("ListenSocket elapsed = %s, want ~150ms bounded wait", elapsed)
		}
		if hasFDs && afterFDs-beforeFDs > 2 {
			t.Fatalf("file descriptors leaked during retries: before=%d after=%d", beforeFDs, afterFDs)
		}
	})

	t.Run("cancelled context returns promptly without FD leak", func(t *testing.T) {
		setForTest(t, &socketLockWait, 5*time.Second)
		setForTest(t, &socketLockPollInterval, 10*time.Millisecond)

		dir := socketTestDir(t)
		path := filepath.Join(dir, "s")
		onShutdownEntered := make(chan struct{})
		releaseShutdown := make(chan struct{})

		h := startSocketServer(t, SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
			OnShutdown: func() error {
				close(onShutdownEntered)
				<-releaseShutdown
				return nil
			},
		})
		t.Cleanup(func() {
			select {
			case <-releaseShutdown:
			default:
				close(releaseShutdown)
			}
		})

		h.cancel()
		select {
		case <-onShutdownEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("OnShutdown was not called")
		}
		waitFor(t, "serve.sock to refuse connections", func() bool {
			conn, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(t.Context(), "unix", path)
			if err == nil {
				_ = conn.Close()
				return false
			}
			return errors.Is(err, syscall.ECONNREFUSED)
		})

		beforeFDs, hasFDs := countOpenFDs(t)
		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := ListenSocket(ctx, SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
		})
		elapsed := time.Since(start)
		afterFDs, _ := countOpenFDs(t)

		close(releaseShutdown)
		h.await()

		if err == nil || !errors.Is(err, errSocketLockHeld) || !strings.Contains(err.Error(), "already being served") {
			t.Fatalf("expected lock-held error on cancelled ctx, got: %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("ListenSocket did not return promptly on ctx cancel: elapsed=%s", elapsed)
		}
		if hasFDs && afterFDs-beforeFDs > 2 {
			t.Fatalf("file descriptors leaked on ctx cancel: before=%d after=%d", beforeFDs, afterFDs)
		}
	})

	t.Run("active listening daemon fails fast", func(t *testing.T) {
		setForTest(t, &socketLockWait, 5*time.Second)

		dir := socketTestDir(t)
		path := filepath.Join(dir, "s")
		h := startSocketServer(t, SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
		})
		defer h.stop()

		start := time.Now()
		_, err := ListenSocket(t.Context(), SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
		})
		elapsed := time.Since(start)

		if err == nil || !errors.Is(err, errSocketLockHeld) || !strings.Contains(err.Error(), "already being served") {
			t.Fatalf("expected lock-held error against active daemon, got: %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("ListenSocket against active daemon did not fail fast: elapsed=%s", elapsed)
		}
	})
}
