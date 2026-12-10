package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestWorkGuardNilSafeAndCounts(t *testing.T) {
	var nilGuard *WorkGuard
	nilGuard.Acquire(WorkKindVerify)
	nilGuard.Release(WorkKindVerify)
	if nilGuard.ActiveCount() != 0 || nilGuard.Count(WorkKindVerify) != 0 || nilGuard.Seq() != 0 || nilGuard.Changed() != nil || nilGuard.BackgroundStatus() != nil {
		t.Fatal("nil WorkGuard did not return zero values")
	}

	g := NewWorkGuard()
	g.Acquire(WorkKindVerify)
	g.Acquire(WorkKindScan)
	g.Acquire(WorkKindEnhancement)
	g.Acquire(WorkKindReaper)
	g.Acquire(WorkKindFollowQueue)
	g.Acquire(WorkKindManaged)

	if g.ActiveCount() != 6 {
		t.Fatalf("ActiveCount = %d, want 6", g.ActiveCount())
	}
	bg := g.BackgroundStatus()
	if bg == nil || bg.Verifications != 1 || bg.Scans != 1 || bg.Enhancements != 1 || bg.Reapers != 1 || bg.FollowQueues != 1 || bg.Total != 5 {
		t.Fatalf("BackgroundStatus = %+v, want 1 of each non-managed kind and total 5", bg)
	}
	// Defensive extra release never goes negative.
	g.Release(WorkKindVerify)
	g.Release(WorkKindVerify)
	if g.Count(WorkKindVerify) != 0 || g.ActiveCount() != 5 {
		t.Fatalf("after extra release: verify=%d total=%d", g.Count(WorkKindVerify), g.ActiveCount())
	}
}

func TestSupervisorSubMillisecondConnectionsResetIdleTimer(t *testing.T) {
	idle := 180 * time.Millisecond
	h := startSocketServer(t, SocketConfig{Options: hostOpts(), IdleExit: idle})

	// Send brief connections every 60ms for 4x IdleExit. Each connection
	// completes in under a millisecond and must immediately reset the idle timer.
	deadline := time.Now().Add(4 * idle)
	for time.Now().Before(deadline) {
		if h.hasExited() {
			t.Fatalf("server exited while receiving periodic brief connections:\n%s", h.log.String())
		}
		c := h.dial()
		if !c.call(OpServeStatus, nil).OK {
			t.Fatal("serve.status failed")
		}
		c.close()
		time.Sleep(idle / 3)
	}
	if h.hasExited() {
		t.Fatalf("server exited prematurely:\n%s", h.log.String())
	}
	// Once connections stop, the server exits cleanly after IdleExit.
	h.await()
	if h.err != nil {
		t.Fatalf("idle exit returned error: %v", h.err)
	}
}

func TestSupervisorWorkGuardPreventsIdleExitAndReportsStatus(t *testing.T) {
	idle := 150 * time.Millisecond
	guard := NewWorkGuard()
	guard.Acquire(WorkKindVerify)
	guard.Acquire(WorkKindScan)

	h := startSocketServer(t, SocketConfig{
		Options:   hostOpts(),
		IdleExit:  idle,
		WorkGuard: guard,
	})

	// Hold past 3x IdleExit with no client connected.
	time.Sleep(3 * idle)
	if h.hasExited() {
		t.Fatalf("server exited while WorkGuard leases were held:\n%s", h.log.String())
	}

	c := h.dial()
	st := socketResult[ServeStatusResult](t, c.call(OpServeStatus, nil))
	if st.Background == nil || st.Background.Verifications != 1 || st.Background.Scans != 1 || st.Background.Total != 2 {
		t.Fatalf("serve.status background = %+v, want verifications=1 scans=1 total=2", st.Background)
	}
	c.close()

	// Release one lease: still busy with the remaining lease.
	guard.Release(WorkKindVerify)
	time.Sleep(2 * idle)
	if h.hasExited() {
		t.Fatalf("server exited while one WorkGuard lease was still held:\n%s", h.log.String())
	}

	// Release the last lease: idle timer starts immediately and server exits.
	guard.Release(WorkKindScan)
	h.await()
	if h.err != nil {
		t.Fatalf("idle exit returned error: %v", h.err)
	}
}

func TestSupervisorScanRunnerHoldsWorkGuardLease(t *testing.T) {
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials")
	}
	root := scanRepo(t, map[string]string{"main.go": "package main\nfunc main() {}\n"})
	entered := make(chan struct{})
	release := make(chan struct{})
	dm := &scanFakeDevmap{
		status: goodStatus(),
		deadWait: func(ctx context.Context) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		affected: func(string) string { return `{"items":[]}` },
	}
	scan, err := NewScanRunner(ScanDeps{
		Devmap: func(string) ScanDevmap { return dm },
		Text:   func(string) ScanText { return &scanFakeText{} },
		Board:  &scanFakeBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scan.Close() })

	idle := 150 * time.Millisecond
	sup, err := NewSupervisor(t.Context(), SupervisorConfig{
		Socket: SocketConfig{
			Path:     filepath.Join(socketTestDir(t), "s"),
			Options:  hostOpts(),
			IdleExit: idle,
		},
		Scan: scan,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = sup.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not stop")
		}
	})

	raw, _ := json.Marshal(GapScanParams{RepoRoot: root})
	if _, e := scan.Start(t.Context(), raw); e != nil {
		t.Fatalf("scan.Start: %v", e)
	}
	<-entered

	// Verify serve.status reports scans=1 and server stays alive with no client.
	c := dialSocket(t, sup.Path())
	st := socketResult[ServeStatusResult](t, c.call(OpServeStatus, nil))
	if st.Background == nil || st.Background.Scans != 1 || st.Background.Total != 1 {
		t.Fatalf("serve.status background = %+v, want scans=1", st.Background)
	}
	c.close()

	time.Sleep(3 * idle)
	select {
	case <-done:
		t.Fatalf("supervisor exited while scan was running: %v", runErr)
	default:
	}

	close(release)
	waitFor(t, "scan lease to release", func() bool { return sup.WorkGuard().Count(WorkKindScan) == 0 })

	select {
	case <-done:
		if runErr != nil {
			t.Fatalf("idle exit returned error: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not exit idle after scan completed")
	}
}

func TestSupervisorVerifyRunnerHoldsWorkGuardLease(t *testing.T) {
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials")
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	vh := newVerifyHarness(t, []string{"pkg/a.go is updated"}, nil)
	vh.critic.answer = func(ctx context.Context, prompt string, criteria int) (string, error) {
		close(entered)
		select {
		case <-release:
			return allPass(ctx, prompt, criteria)
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	writeFile(t, vh.repo, "pkg/a.go", "package pkg\nfunc A() { _ = 1 }\n")
	gitIn(t, vh.repo, "add", "pkg/a.go")
	gitIn(t, vh.repo, "commit", "-q", "-m", "change")

	idle := 150 * time.Millisecond
	sup, err := NewSupervisor(t.Context(), SupervisorConfig{
		Socket: SocketConfig{
			Path:     filepath.Join(socketTestDir(t), "s"),
			Options:  hostOpts(),
			IdleExit: idle,
		},
		Verify: vh.runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = sup.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not stop")
		}
	})

	params, _ := json.Marshal(VerifyTaskParams{
		RequestID: "v-guard-1",
		ItemID:    "t",
		Worktree:  vh.repo,
		Base:      vh.base,
		Head:      "HEAD",
	})
	if _, err := vh.runner.Start(t.Context(), params); err != nil {
		t.Fatalf("verify.Start: %v", err)
	}
	<-entered

	c := dialSocket(t, sup.Path())
	st := socketResult[ServeStatusResult](t, c.call(OpServeStatus, nil))
	if st.Background == nil || st.Background.Verifications != 1 || st.Background.Total != 1 {
		t.Fatalf("serve.status background = %+v, want verifications=1", st.Background)
	}
	c.close()

	time.Sleep(3 * idle)
	select {
	case <-done:
		t.Fatalf("supervisor exited while verification was running: %v", runErr)
	default:
	}

	close(release)
	waitFor(t, "verification lease to release", func() bool { return sup.WorkGuard().Count(WorkKindVerify) == 0 })

	select {
	case <-done:
		if runErr != nil {
			t.Fatalf("idle exit returned error: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not exit idle after verification completed")
	}
}

func TestSupervisorEnhancementRunnerHoldsWorkGuardLease(t *testing.T) {
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials")
	}
	client := enhancementFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	provider := &enhancementTestProvider{
		name: "local",
		cap:  llm.Capability{Model: "test-model", ContextWindow: 100000, MaxOutputTokens: 8192},
		stream: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
			close(started)
			select {
			case <-release:
				return nil, context.Canceled
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	runner := enhancementTestRunner(t, client, provider)

	idle := 150 * time.Millisecond
	sup, err := NewSupervisor(t.Context(), SupervisorConfig{
		Socket: SocketConfig{
			Path:     filepath.Join(socketTestDir(t), "s"),
			Options:  hostOpts(),
			IdleExit: idle,
		},
		Enhancement: runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = sup.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not stop")
		}
	})

	if _, err := runner.Generate(t.Context(), json.RawMessage(`{"id":"e","request_id":"gen-1","expected_revision":1}`)); err != nil {
		t.Fatalf("runner.Generate: %v", err)
	}
	<-started

	c := dialSocket(t, sup.Path())
	st := socketResult[ServeStatusResult](t, c.call(OpServeStatus, nil))
	if st.Background == nil || st.Background.Enhancements != 1 || st.Background.Total != 1 {
		t.Fatalf("serve.status background = %+v, want enhancements=1", st.Background)
	}
	c.close()

	time.Sleep(3 * idle)
	select {
	case <-done:
		t.Fatalf("supervisor exited while enhancement was running: %v", runErr)
	default:
	}

	close(release)
	waitFor(t, "enhancement lease to release", func() bool { return sup.WorkGuard().Count(WorkKindEnhancement) == 0 })

	select {
	case <-done:
		if runErr != nil {
			t.Fatalf("idle exit returned error: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not exit idle after enhancement completed")
	}
}

func TestSupervisorManagedReaperAndFollowQueueHoldWorkGuardLeases(t *testing.T) {
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials")
	}
	root := scanRepo(t, map[string]string{"CLAUDE.md": "project rules\n"})
	var session *managedTestSession
	m := unconfirmedLifecycle(t, root, &session)

	idle := 150 * time.Millisecond
	sup, err := NewSupervisor(t.Context(), SupervisorConfig{
		Socket: SocketConfig{
			Path:     filepath.Join(socketTestDir(t), "s"),
			Options:  hostOpts(),
			IdleExit: idle,
		},
		Managed: m.runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = sup.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not stop")
		}
	})

	// 1. Trigger a held checkout reaper via an unconfirmed exit.
	prepared, err := m.runner.Prepare(t.Context(), preparing("launch", `{"kind":"named","name":"registered"}`))
	if err != nil {
		t.Fatal(err)
	}
	activate(t, m, prepared)
	m.finished()
	waitFor(t, "reaper lease to be held", func() bool { return sup.WorkGuard().Count(WorkKindReaper) == 1 })

	// 2. Also arm a follow queue entry on the runner.
	followJob := &managedJob{id: "run-follow", followSet: true, followMessage: "next step", providerName: "claude", cwd: root, mode: "default"}
	m.runner.armFollow(followJob, "thread-1")
	if sup.WorkGuard().Count(WorkKindFollowQueue) != 1 {
		t.Fatalf("follow queue count = %d, want 1", sup.WorkGuard().Count(WorkKindFollowQueue))
	}

	c := dialSocket(t, sup.Path())
	st := socketResult[ServeStatusResult](t, c.call(OpServeStatus, nil))
	if st.Background == nil || st.Background.Reapers != 1 || st.Background.FollowQueues != 1 || st.Background.Total != 2 {
		t.Fatalf("serve.status background = %+v, want reapers=1 follow_queues=1 total=2", st.Background)
	}
	c.close()

	// Both reaper and armed follow keep the daemon alive past 3x IdleExit.
	time.Sleep(3 * idle)
	select {
	case <-done:
		t.Fatalf("supervisor exited while reaper and follow queue were active: %v", runErr)
	default:
	}

	// Confirm exit so reaper finishes and releases WorkKindReaper.
	session.confirmed.Store(true)
	waitFor(t, "reaper lease to release", func() bool { return sup.WorkGuard().Count(WorkKindReaper) == 0 })

	// Take and release follow queue to verify lease transitions.
	thread, ok := m.runner.takeFollow("run-follow")
	if !ok || thread != "thread-1" {
		t.Fatalf("takeFollow = (%q, %v), want (thread-1, true)", thread, ok)
	}
	if sup.WorkGuard().Count(WorkKindFollowQueue) != 0 {
		t.Fatalf("follow queue count after take = %d, want 0", sup.WorkGuard().Count(WorkKindFollowQueue))
	}
	m.runner.releaseFollow("run-follow", "thread-1")
	if sup.WorkGuard().Count(WorkKindFollowQueue) != 1 {
		t.Fatalf("follow queue count after release = %d, want 1", sup.WorkGuard().Count(WorkKindFollowQueue))
	}

	// Still stays alive while follow queue is armed.
	time.Sleep(2 * idle)
	select {
	case <-done:
		t.Fatalf("supervisor exited while follow queue was armed: %v", runErr)
	default:
	}

	// Consume the follow queue; now idle timer fires and supervisor exits.
	_, _ = m.runner.takeFollow("run-follow")
	select {
	case <-done:
		if runErr != nil {
			t.Fatalf("idle exit returned error: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not exit idle after reaper and follow queue cleared")
	}
}

func TestSupervisorDrainStateRejectsNonStatusWithServerDraining(t *testing.T) {
	drainEntered := make(chan struct{})
	drainRelease := make(chan struct{})

	h := startSocketServer(t, SocketConfig{
		Options:  hostOpts(),
		IdleExit: time.Hour,
		OnDrain: func(context.Context) error {
			close(drainEntered)
			<-drainRelease
			return nil
		},
	})
	path := h.srv.Path()

	// Connect an active controller first.
	ctrl := h.dial()
	if !ctrl.call(OpHello, nil).OK {
		t.Fatal("controller hello failed")
	}

	// Trigger shutdown (as SIGTERM does).
	h.cancel()
	<-drainEntered
	ctrl.expectClosed()

	// While draining, the socket is STILL bound on disk and the lockfile blocks
	// any racing daemon from starting on the same path.
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("socket was unlinked before drain finished: %v", err)
	}
	if _, err := ListenSocket(t.Context(), SocketConfig{Path: path, Options: hostOpts(), IdleExit: time.Hour}); err == nil || !strings.Contains(err.Error(), "already being served") {
		t.Fatalf("concurrent ListenSocket during drain was not refused: %v", err)
	}

	// A client connecting during draining gets serve.status (draining: true)
	// and retryable E_SERVER_DRAINING for all non-status requests.
	client := h.dial()
	st := socketResult[ServeStatusResult](t, client.call(OpServeStatus, nil))
	if !st.Draining || st.Controller {
		t.Fatalf("serve.status during drain = %+v, want draining=true controller=false", st)
	}
	for _, op := range []string{OpHello, OpServeTakeover, OpServeStopAll} {
		e := wantResponseCode(t, client.call(op, nil), ErrServerDraining)
		if !e.Retryable {
			t.Fatalf("%s returned non-retryable E_SERVER_DRAINING: %+v", op, e)
		}
	}

	// Release drain: teardown finishes, draining client closes, socket unlinks,
	// and lockfile is released so a replacement server can bind cleanly.
	close(drainRelease)
	h.await()
	if h.err != nil {
		t.Fatalf("Serve returned error: %v", h.err)
	}
	client.expectClosed()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket outlived teardown: %v", err)
	}

	next := startSocketServer(t, SocketConfig{Path: path, Options: hostOpts(), IdleExit: time.Hour})
	if !next.dial().call(OpHello, nil).OK {
		t.Fatal("replacement server could not serve after drain completed")
	}
}

func TestSupervisorDrainTimeoutForcesSocketTeardown(t *testing.T) {
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials")
	}
	// A managed session whose Close blocks longer than DrainTimeout.
	m := continuable(t, func(s *managedTestSession) {
		s.leaveOpen = true
		s.closeDelay = 2 * time.Second
	})
	m.startContinuable(1)
	m.awaitTurn(1)

	path := filepath.Join(socketTestDir(t), "s")
	sup, err := NewSupervisor(t.Context(), SupervisorConfig{
		Socket: SocketConfig{
			Path:     path,
			Options:  hostOpts(),
			IdleExit: time.Hour,
		},
		Managed:      m.runner,
		DrainTimeout: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan error, 1)
	go func() { exited <- sup.Run(ctx) }()

	cancel()
	select {
	case err := <-exited:
		if err == nil || !strings.Contains(err.Error(), "drain timed out") {
			t.Fatalf("expected drain timeout error, got: %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("supervisor did not bound drain timeout")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket was not unlinked after drain timeout: %v", err)
	}
}

func TestSocketConcurrentListenSerializesOnLockfile(t *testing.T) {
	dir := socketTestDir(t)
	path := filepath.Join(dir, "s")

	// Place a stale socket at the path first to exercise clearStaleSocket under
	// concurrent starts.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners atomic.Int32
	var losers atomic.Int32
	var winnerSrv *SocketServer
	var mu sync.Mutex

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
			if err == nil {
				winners.Add(1)
				mu.Lock()
				winnerSrv = srv
				mu.Unlock()
				return
			}
			if !strings.Contains(err.Error(), "already being served") {
				t.Errorf("unexpected refusal error: %v", err)
			}
			losers.Add(1)
		}()
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || losers.Load() != workers-1 {
		t.Fatalf("winners=%d losers=%d, want 1 and %d", winners.Load(), losers.Load(), workers-1)
	}

	// Start serving on the winning server and verify its socket is intact.
	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan error, 1)
	go func() { exited <- winnerSrv.Serve(ctx) }()
	c := dialSocket(t, path)
	if !c.call(OpHello, nil).OK {
		t.Fatal("winning server's socket was damaged by concurrent starters")
	}
	c.close()

	cancel()
	if err := <-exited; err != nil {
		t.Fatalf("winning server exit error: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket outlived winning server: %v", err)
	}
}
