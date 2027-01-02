package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

type fakeMaviProvider struct {
	mu          sync.Mutex
	pid         int
	model       string
	events      chan codingagent.Event
	responses   chan codingagent.Response
	done        chan struct{}
	closed      bool
	nextErr     error
	onClose     func()
	closeCalled atomic.Bool
}

func newFakeMaviProvider(pid int) *fakeMaviProvider {
	return &fakeMaviProvider{
		pid:       pid,
		model:     "fake-model",
		events:    make(chan codingagent.Event, 64),
		responses: make(chan codingagent.Response, 4),
		done:      make(chan struct{}),
	}
}

func (f *fakeMaviProvider) PID() int                         { return f.pid }
func (f *fakeMaviProvider) Initialize(context.Context) error { return nil }
func (f *fakeMaviProvider) Effective() codingagent.Effective {
	f.mu.Lock()
	defer f.mu.Unlock()
	return codingagent.Effective{Model: f.model}
}
func (f *fakeMaviProvider) SetModel(_ context.Context, model string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.model = model
	return model, nil
}
func (f *fakeMaviProvider) StartTurn(context.Context, string) error    { return nil }
func (f *fakeMaviProvider) ContinueTurn(context.Context, string) error { return nil }
func (f *fakeMaviProvider) Done() <-chan struct{}                      { return f.done }

func (f *fakeMaviProvider) Next(ctx context.Context) (codingagent.Event, error) {
	select {
	case ev := <-f.events:
		return ev, nil
	case <-ctx.Done():
		return codingagent.Event{}, ctx.Err()
	case <-f.done:
		f.mu.Lock()
		err := f.nextErr
		f.mu.Unlock()
		if err != nil {
			return codingagent.Event{}, err
		}
		return codingagent.Event{}, context.Canceled
	}
}

func (f *fakeMaviProvider) ValidateResponse(_ codingagent.Request, resp codingagent.Response) error {
	if resp.Decision != "allow" && resp.Decision != "deny" {
		return os.ErrInvalid
	}
	return nil
}

func (f *fakeMaviProvider) Respond(_ context.Context, _ codingagent.Request, resp codingagent.Response) error {
	f.responses <- resp
	return nil
}

func (f *fakeMaviProvider) Close() (codingagent.Exit, error) {
	if f.onClose != nil {
		f.onClose()
	}
	f.closeCalled.Store(true)
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		close(f.done)
	}
	f.mu.Unlock()
	return codingagent.Exit{}, nil
}

func TestMaviFingerprintRepoAndNonRepo(t *testing.T) {
	dir := t.TempDir()
	// Outside a git repository -> in_repo: false.
	raw, _ := json.Marshal(MaviFingerprintParams{Dir: dir})
	res, serr := MaviFingerprint(context.Background(), raw)
	if serr != nil {
		t.Fatalf("unexpected error outside git: %+v", serr)
	}
	if res.InRepo {
		t.Fatalf("expected InRepo=false outside git, got %+v", res)
	}

	// Initialize a git repository with tracked, modified, deleted, and untracked files.
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "gone.txt"), []byte("bye\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-qm", "init")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	raw, _ = json.Marshal(MaviFingerprintParams{Dir: repo})
	res, serr = MaviFingerprint(context.Background(), raw)
	if serr != nil {
		t.Fatalf("fingerprint failed: %+v", serr)
	}
	if !res.InRepo || res.Root == "" {
		t.Fatalf("expected InRepo=true with root, got %+v", res)
	}
	byPath := map[string]MaviFingerprintEntry{}
	for _, e := range res.Entries {
		byPath[e.Path] = e
	}
	if got := byPath["a.txt"]; got.Code != " M" || got.Len == nil || *got.Len != 8 || got.MtimeNS == nil {
		t.Fatalf("unexpected a.txt entry: %+v", got)
	}
	if got := byPath["gone.txt"]; got.Code != " D" || got.Len != nil {
		t.Fatalf("unexpected gone.txt entry: %+v", got)
	}
	if got := byPath["new.txt"]; got.Code != "??" || got.Len == nil || *got.Len != 3 {
		t.Fatalf("unexpected new.txt entry: %+v", got)
	}
}

func TestMaviSocketSessionSurvivesReconnectAndPreservesApproval(t *testing.T) {
	if !peerCredSupported {
		t.Skip("peer credentials unsupported on this platform")
	}
	provider := newFakeMaviProvider(4242)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	sockDir := filepath.Join(socketTestDir(t), "s")
	sockPath := filepath.Join(sockDir, "serve.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := ListenSocket(ctx, SocketConfig{
		Path:     sockPath,
		Options:  Options{HardRules: true, Modules: []Module{MaviModule{Managed: managed}}},
		Managed:  managed,
		IdleExit: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	rpc := func(conn net.Conn, r *bufio.Reader, id, op string, params any) Response {
		t.Helper()
		req := map[string]any{"id": id, "op": op}
		if params != nil {
			req["params"] = params
		}
		b, _ := json.Marshal(req)
		b = append(b, '\n')
		if _, err := conn.Write(b); err != nil {
			t.Fatalf("write %s: %v", op, err)
		}
		line, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read %s: %v", op, err)
		}
		var resp Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("unmarshal %s: %v (%s)", op, err, line)
		}
		if !resp.OK {
			t.Fatalf("%s failed: %+v", op, resp.Error)
		}
		return resp
	}

	// Client 1 starts a Mavi session, triggers an approval request, and disconnects.
	c1, err := (&net.Dialer{}).DialContext(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	r1 := bufio.NewReader(c1)
	rpc(c1, r1, "1", OpMaviStart, MaviStartParams{
		SessionID: "sess-remote-1",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	provider.events <- codingagent.Event{
		Request: &codingagent.Request{
			ID:      "req-42",
			Kind:    "approval",
			Payload: `{"tool_name":"Bash","input":{"command":"ls"}}`,
		},
	}
	pollResp := rpc(c1, r1, "2", OpMaviPoll, MaviPollParams{SessionID: "sess-remote-1", WaitMS: 100})
	pollBytes, _ := json.Marshal(pollResp.Result)
	var poll1 MaviPollResult
	if err := json.Unmarshal(pollBytes, &poll1); err != nil {
		t.Fatal(err)
	}
	if len(poll1.Pending) != 1 || poll1.Pending[0].ID != "req-42" {
		t.Fatalf("expected pending req-42, got %+v", poll1)
	}
	// Simulate SSH disconnect!
	_ = c1.Close()
	awaitDisconnectSeen(t, srv)

	// Verify ActiveCount keeps the daemon alive while disconnected.
	if managed.ActiveCount() < 1 {
		t.Fatalf("expected ActiveCount >= 1 for live Mavi session, got %d", managed.ActiveCount())
	}

	// Client 2 reconnects, calls serve.status, sees sess-remote-1 alive, and answers req-42.
	c2, err := (&net.Dialer{}).DialContext(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	r2 := bufio.NewReader(c2)

	statusResp := rpc(c2, r2, "3", OpServeStatus, nil)
	statusBytes, _ := json.Marshal(statusResp.Result)
	var status ServeStatusResult
	if err := json.Unmarshal(statusBytes, &status); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, j := range status.Jobs {
		if j.SessionID == "sess-remote-1" && j.Provider == "claude" && j.ProcessID == 4242 {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected serve.status to list sess-remote-1, got %+v", status.Jobs)
	}

	// Answer the pending approval request raised before the disconnect.
	rpc(c2, r2, "4", OpMaviAnswer, MaviAnswerParams{
		SessionID: "sess-remote-1",
		RequestID: "req-42",
		Decision:  "allow",
	})
	select {
	case resp := <-provider.responses:
		if resp.Decision != "allow" {
			t.Fatalf("expected decision=allow, got %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for approval response after reconnect")
	}

	// Clean stop.
	rpc(c2, r2, "5", OpMaviStop, MaviControlParams{SessionID: "sess-remote-1"})
	if !strings.Contains(status.OwnerID, "manvi-") {
		t.Fatalf("unexpected owner_id %q", status.OwnerID)
	}
}

func TestMaviSessionSequentialCompletionAndEviction(t *testing.T) {
	var mu sync.Mutex
	providers := map[string]*fakeMaviProvider{}
	var nextPID atomic.Int32
	nextPID.Store(1000)

	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			p := newFakeMaviProvider(int(nextPID.Add(1)))
			mu.Lock()
			providers[fmt.Sprintf("p-%d", p.pid)] = p
			mu.Unlock()
			return p, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	currentTime := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	managed.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}

	cwd := t.TempDir()
	// Run 70 sequential sessions (> maxMaviSessions=32 and > maxRetainedFinishedMaviSessions=64).
	const totalRuns = 70
	for i := 1; i <= totalRuns; i++ {
		sessID := fmt.Sprintf("sess-seq-%03d", i)
		startRaw, _ := json.Marshal(MaviStartParams{
			SessionID: sessID,
			Provider:  "claude",
			Cwd:       cwd,
			Mode:      "ask",
		})
		res, serr := managed.MaviStart(context.Background(), startRaw)
		if serr != nil {
			t.Fatalf("session %d (%s) failed to start: %+v", i, sessID, serr)
		}
		mu.Lock()
		p := providers[fmt.Sprintf("p-%d", res.PID)]
		mu.Unlock()
		p.mu.Lock()
		p.nextErr = fmt.Errorf("completed-%03d", i)
		p.mu.Unlock()
		_, _ = p.Close()

		// Wait for pumpMaviSession to finish.
		managed.mu.Lock()
		entry := managed.maviSessions[sessID]
		managed.mu.Unlock()
		select {
		case <-entry.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("session %s did not finish", sessID)
		}

		// Verify recently completed session can still be polled for final exit_error.
		pollRaw, _ := json.Marshal(MaviPollParams{SessionID: sessID, WaitMS: 10})
		pollRes, perr := managed.MaviPoll(context.Background(), pollRaw)
		if perr != nil {
			t.Fatalf("poll after completion for %s: %+v", sessID, perr)
		}
		if !pollRes.Ended || pollRes.ExitError != fmt.Sprintf("completed-%03d", i) {
			t.Fatalf("expected ended=true exit_error=completed-%03d, got %+v", i, pollRes)
		}

		clockMu.Lock()
		currentTime = currentTime.Add(time.Second)
		clockMu.Unlock()
	}

	if got := managed.ActiveCount(); got != 0 {
		t.Fatalf("expected ActiveCount=0 after sequential completions, got %d", got)
	}
	managed.mu.Lock()
	retainedCount := len(managed.maviSessions)
	managed.mu.Unlock()
	if retainedCount > maxRetainedFinishedMaviSessions+1 {
		t.Fatalf("expected retained finished sessions <= %d, got %d", maxRetainedFinishedMaviSessions+1, retainedCount)
	}

	// Advance past maviFinishedTTL and start one more session; all expired finished entries must be pruned.
	clockMu.Lock()
	currentTime = currentTime.Add(maviFinishedTTL + time.Minute)
	clockMu.Unlock()

	startRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-after-ttl",
		Provider:  "claude",
		Cwd:       cwd,
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), startRaw); serr != nil {
		t.Fatalf("start after TTL failed: %+v", serr)
	}
	managed.mu.Lock()
	afterTTLCount := len(managed.maviSessions)
	managed.mu.Unlock()
	if afterTTLCount != 1 {
		t.Fatalf("expected only 1 live session after TTL prune, got %d", afterTTLCount)
	}
}

func TestMaviPollRingBufferCursorPaginationAndReplay(t *testing.T) {
	provider := newFakeMaviProvider(5151)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	startRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-ring-1",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), startRaw); serr != nil {
		t.Fatalf("MaviStart: %+v", serr)
	}

	managed.mu.Lock()
	entry := managed.maviSessions["sess-ring-1"]
	managed.mu.Unlock()
	entry.mu.Lock()
	entry.maxRingEvents = 8
	entry.maxRingBytes = 4096
	entry.maxPollBytes = 512
	entry.mu.Unlock()

	// Push 12 events (exceeding ring capacity of 8 -> seqs 1..4 dropped, 5..12 retained).
	for i := 1; i <= 12; i++ {
		provider.events <- codingagent.Event{Text: fmt.Sprintf("ev-%02d", i)}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		entry.mu.Lock()
		last := entry.lastSeq
		entry.mu.Unlock()
		if last >= 12 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 12 events to be buffered (lastSeq=%d)", last)
		}
		time.Sleep(5 * time.Millisecond)
	}

	poll := func(afterSeq *uint64, maxEvents int) MaviPollResult {
		t.Helper()
		raw, _ := json.Marshal(MaviPollParams{
			SessionID: "sess-ring-1",
			WaitMS:    10,
			AfterSeq:  afterSeq,
			MaxEvents: maxEvents,
		})
		res, perr := managed.MaviPoll(context.Background(), raw)
		if perr != nil {
			t.Fatalf("MaviPoll: %+v", perr)
		}
		return res
	}

	// Cursor poll from 0 with max_events=3 reports 4 dropped events and returns seqs 5..7.
	zero := uint64(0)
	p1 := poll(&zero, 3)
	if p1.DroppedEvents != 4 || p1.NextSeq != 7 || !p1.HasMore || len(p1.Events) != 3 {
		t.Fatalf("unexpected first cursor page: %+v", p1)
	}
	if p1.Events[0].Text != "ev-05" || p1.Events[2].Text != "ev-07" {
		t.Fatalf("unexpected first page texts: %+v", p1.Events)
	}

	// Re-polling with the same after_seq=0 replays the exact same page (disconnect-safe).
	p1Replay := poll(&zero, 3)
	if p1Replay.DroppedEvents != 4 || p1Replay.NextSeq != 7 || !p1Replay.HasMore || len(p1Replay.Events) != 3 || p1Replay.Events[0].Text != "ev-05" {
		t.Fatalf("expected identical replay for after_seq=0, got %+v", p1Replay)
	}

	// Paginate forward to the tail.
	c7 := p1.NextSeq
	p2 := poll(&c7, 3)
	if p2.DroppedEvents != 0 || p2.NextSeq != 10 || !p2.HasMore || len(p2.Events) != 3 || p2.Events[0].Text != "ev-08" {
		t.Fatalf("unexpected second cursor page: %+v", p2)
	}
	c10 := p2.NextSeq
	p3 := poll(&c10, 3)
	if p3.DroppedEvents != 0 || p3.NextSeq != 12 || p3.HasMore || len(p3.Events) != 2 || p3.Events[1].Text != "ev-12" {
		t.Fatalf("unexpected third cursor page: %+v", p3)
	}

	// Legacy callers omitting after_seq advance their internal cursor without breaking cursor callers.
	leg1 := poll(nil, 4)
	if leg1.DroppedEvents != 4 || leg1.NextSeq != 8 || !leg1.HasMore || len(leg1.Events) != 4 {
		t.Fatalf("unexpected legacy page 1: %+v", leg1)
	}
	leg2 := poll(nil, 10)
	if leg2.DroppedEvents != 0 || leg2.NextSeq != 12 || leg2.HasMore || len(leg2.Events) != 4 {
		t.Fatalf("unexpected legacy page 2: %+v", leg2)
	}
	leg3 := poll(nil, 10)
	if len(leg3.Events) != 0 || leg3.NextSeq != 12 || leg3.HasMore {
		t.Fatalf("expected empty caught-up legacy poll, got %+v", leg3)
	}

	// A single event larger than maxPollBytes must still be returned so polling never stalls.
	bigText := strings.Repeat("A", 1024)
	provider.events <- codingagent.Event{Text: bigText}
	provider.events <- codingagent.Event{Text: "after-big"}
	deadline = time.Now().Add(2 * time.Second)
	for {
		entry.mu.Lock()
		last := entry.lastSeq
		entry.mu.Unlock()
		if last >= 14 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for oversized event (lastSeq=%d)", last)
		}
		time.Sleep(5 * time.Millisecond)
	}

	c12 := uint64(12)
	bigPage := poll(&c12, 10)
	if len(bigPage.Events) != 1 || bigPage.Events[0].Text != bigText || bigPage.NextSeq != 13 || !bigPage.HasMore {
		t.Fatalf("expected single oversized event with has_more=true, got len=%d next=%d has_more=%t", len(bigPage.Events), bigPage.NextSeq, bigPage.HasMore)
	}
	c13 := bigPage.NextSeq
	afterBig := poll(&c13, 10)
	if len(afterBig.Events) != 1 || afterBig.Events[0].Text != "after-big" || afterBig.NextSeq != 14 || afterBig.HasMore {
		t.Fatalf("expected trailing event after oversized event, got %+v", afterBig)
	}
}

func TestMaviManagedRunnerCloseWaitsForSlowProviderAndRejectsConcurrentStart(t *testing.T) {
	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	var closeFinished atomic.Bool

	provider := newFakeMaviProvider(6161)
	provider.onClose = func() {
		select {
		case <-closeStarted:
		default:
			close(closeStarted)
		}
		<-releaseClose
		closeFinished.Store(true)
	}

	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}

	startRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-slow-close",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), startRaw); serr != nil {
		t.Fatalf("MaviStart: %+v", serr)
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- managed.Close()
	}()

	select {
	case <-closeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for provider Close to start")
	}

	// ManagedRunner.Close must wait while provider.Close is still in flight.
	select {
	case err := <-closeDone:
		t.Fatalf("ManagedRunner.Close returned early before provider Close finished: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseClose)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("ManagedRunner.Close failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ManagedRunner.Close")
	}
	if !closeFinished.Load() {
		t.Fatal("expected provider Close to have completed before ManagedRunner.Close returned")
	}

	// Concurrent MaviStart racing with Close must not orphan a newly created provider.
	factoryEntered := make(chan struct{})
	releaseFactory := make(chan struct{})
	racedProvider := newFakeMaviProvider(6262)

	managed2, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			close(factoryEntered)
			<-releaseFactory
			return racedProvider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}

	startErrCh := make(chan *Error, 1)
	go func() {
		raw, _ := json.Marshal(MaviStartParams{
			SessionID: "sess-race",
			Provider:  "claude",
			Cwd:       t.TempDir(),
			Mode:      "ask",
		})
		_, serr := managed2.MaviStart(context.Background(), raw)
		startErrCh <- serr
	}()

	<-factoryEntered
	if err := managed2.Close(); err != nil {
		t.Fatalf("managed2.Close: %v", err)
	}
	close(releaseFactory)

	serr := <-startErrCh
	if serr == nil || serr.Code != ErrRunEnded {
		t.Fatalf("expected ErrRunEnded for MaviStart racing with Close, got %+v", serr)
	}
	if !racedProvider.closeCalled.Load() {
		t.Fatal("expected raced provider to be closed when MaviStart detected runner closed")
	}
	managed2.mu.Lock()
	remaining := len(managed2.maviSessions)
	managed2.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected no orphaned maviSessions after race, got %d", remaining)
	}
}

func TestMaviModuleStandaloneBudgetOperations(t *testing.T) {
	provider := newFakeMaviProvider(7171)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	opts := Options{Modules: []Module{MaviModule{Managed: managed}}}
	call := func(id, op string, params any) Response {
		t.Helper()
		resps := roundTrip(t, opts, Request{ID: id, Op: op, Params: mustJSON(t, params)})
		if len(resps) != 1 {
			t.Fatalf("%s: expected 1 response, got %d", op, len(resps))
		}
		return resps[0]
	}

	r1 := call("1", OpMaviStart, MaviStartParams{
		SessionID:   "sess-unreg",
		Provider:    "claude",
		Cwd:         t.TempDir(),
		Mode:        "ask",
		BudgetGroup: "team-alpha",
	})
	if r1.OK || r1.Error == nil || !strings.Contains(r1.Error.Message, OpBudgetRegister) {
		t.Fatalf("expected unregistered budget_group rejection, got %+v", r1)
	}

	r2 := call("2", OpBudgetRegister, BudgetRegisterParams{
		GroupID:      "team-alpha",
		MaxBudgetUSD: 5.0,
	})
	if !r2.OK {
		t.Fatalf("work.budget.register failed: %+v", r2.Error)
	}

	r3 := call("3", OpBudgetStatus, BudgetStatusParams{GroupID: "team-alpha"})
	if !r3.OK {
		t.Fatalf("work.budget.status failed: %+v", r3.Error)
	}

	r4 := call("4", OpMaviStart, MaviStartParams{
		SessionID:   "sess-reg",
		Provider:    "claude",
		Cwd:         t.TempDir(),
		Mode:        "ask",
		BudgetGroup: "team-alpha",
	})
	if !r4.OK {
		t.Fatalf("work.mavi.start with registered budget_group failed: %+v", r4.Error)
	}

	r5 := call("5", OpBudgetRecord, BudgetRecordParams{
		GroupID: "team-alpha",
		CostUSD: 1.25,
	})
	if !r5.OK {
		t.Fatalf("work.budget.record failed: %+v", r5.Error)
	}
	var status BudgetGroupStatus
	b, _ := json.Marshal(r5.Result)
	if err := json.Unmarshal(b, &status); err != nil {
		t.Fatal(err)
	}
	if status.GroupID != "team-alpha" || status.SpentUSD != 1.25 || status.RemainingUSD != 3.75 || status.Exhausted {
		t.Fatalf("unexpected budget status after record: %+v", status)
	}

	r6 := call("6", OpMaviStop, MaviControlParams{SessionID: "sess-reg"})
	if !r6.OK {
		t.Fatalf("work.mavi.stop failed: %+v", r6.Error)
	}

	r7 := call("7", OpBudgetRelease, BudgetReleaseParams{GroupID: "team-alpha"})
	if !r7.OK {
		t.Fatalf("work.budget.release failed: %+v", r7.Error)
	}
}

func TestMaviPollReportsEndedOnlyAfterBacklogIsDelivered(t *testing.T) {
	provider := newFakeMaviProvider(5252)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	startRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-ended-backlog",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), startRaw); serr != nil {
		t.Fatalf("MaviStart: %+v", serr)
	}
	managed.mu.Lock()
	entry := managed.maviSessions["sess-ended-backlog"]
	managed.mu.Unlock()

	for i := 1; i <= 5; i++ {
		provider.events <- codingagent.Event{Text: fmt.Sprintf("tail-%d", i)}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		entry.mu.Lock()
		last := entry.lastSeq
		entry.mu.Unlock()
		if last >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 5 buffered events (lastSeq=%d)", last)
		}
		time.Sleep(5 * time.Millisecond)
	}
	provider.mu.Lock()
	provider.nextErr = fmt.Errorf("session finished")
	provider.mu.Unlock()
	_, _ = provider.Close()
	select {
	case <-entry.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish")
	}

	poll := func(afterSeq *uint64) MaviPollResult {
		t.Helper()
		raw, _ := json.Marshal(MaviPollParams{SessionID: "sess-ended-backlog", WaitMS: 10, AfterSeq: afterSeq, MaxEvents: 2})
		res, perr := managed.MaviPoll(context.Background(), raw)
		if perr != nil {
			t.Fatalf("MaviPoll: %+v", perr)
		}
		return res
	}

	// Legacy caller: a caller that stops on ended must still see all five events.
	var got []string
	for page := 0; page < 10; page++ {
		res := poll(nil)
		for _, ev := range res.Events {
			got = append(got, ev.Text)
		}
		if res.Ended {
			if res.HasMore {
				t.Fatalf("ended reported with has_more on page %d: %+v", page, res)
			}
			if res.ExitError != "session finished" {
				t.Fatalf("final page exit_error = %q, want %q", res.ExitError, "session finished")
			}
			break
		}
		if res.ExitError != "" {
			t.Fatalf("exit_error reported before ended on page %d: %+v", page, res)
		}
	}
	if strings.Join(got, ",") != "tail-1,tail-2,tail-3,tail-4,tail-5" {
		t.Fatalf("legacy caller that stops on ended received %v", got)
	}

	// Cursor caller: the same rule holds for an explicit after_seq.
	zero := uint64(0)
	first := poll(&zero)
	if first.Ended || !first.HasMore || len(first.Events) != 2 {
		t.Fatalf("cursor page 1 = %+v, want 2 events, has_more, not ended", first)
	}
	four := uint64(4)
	last := poll(&four)
	if !last.Ended || last.HasMore || len(last.Events) != 1 || last.Events[0].Text != "tail-5" {
		t.Fatalf("cursor last page = %+v, want tail-5 and ended", last)
	}
}

func TestMaviStartForwardsModel(t *testing.T) {
	var gotOpts codingagent.Options
	provider := newFakeMaviProvider(4321)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
			gotOpts = opts
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	cwd := t.TempDir()
	raw, err := json.Marshal(map[string]any{
		"session_id": "sess-model",
		"provider":   "manvi",
		"cwd":        cwd,
		"mode":       "ask",
		"model":      "qwen2.5-coder:14b",
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	res, serr := managed.MaviStart(context.Background(), raw)
	if serr != nil {
		t.Fatalf("MaviStart: %+v", serr)
	}
	if res.SessionID != "sess-model" {
		t.Fatalf("session_id = %q, want %q", res.SessionID, "sess-model")
	}
	if gotOpts.Model != "qwen2.5-coder:14b" {
		t.Fatalf("codingagent.Options.Model = %q, want %q", gotOpts.Model, "qwen2.5-coder:14b")
	}
}

func TestMaviStartTrimsModelBeforeForwarding(t *testing.T) {
	var gotOpts codingagent.Options
	provider := newFakeMaviProvider(4322)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
			gotOpts = opts
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	raw, err := json.Marshal(map[string]any{
		"session_id": "sess-model-trim",
		"provider":   "manvi",
		"cwd":        t.TempDir(),
		"mode":       "ask",
		"model":      "  qwen2.5-coder:14b\t\n",
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	if _, serr := managed.MaviStart(context.Background(), raw); serr != nil {
		t.Fatalf("MaviStart: %+v", serr)
	}
	if gotOpts.Model != "qwen2.5-coder:14b" {
		t.Fatalf("codingagent.Options.Model = %q, want the trimmed %q", gotOpts.Model, "qwen2.5-coder:14b")
	}
}

func TestMaviStartRefusesModelForProvidersThatIgnoreIt(t *testing.T) {
	for _, providerName := range []string{"claude", "codex", "agy"} {
		t.Run(providerName, func(t *testing.T) {
			started := false
			managed, err := NewMaviManagedRunner(
				func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
					started = true
					return newFakeMaviProvider(4323), nil
				},
				func(err error) string { return err.Error() },
			)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = managed.Close() }()

			raw, err := json.Marshal(map[string]any{
				"session_id": "sess-model-" + providerName,
				"provider":   providerName,
				"cwd":        t.TempDir(),
				"mode":       "ask",
				"model":      "some-model",
			})
			if err != nil {
				t.Fatalf("marshal params: %v", err)
			}
			_, serr := managed.MaviStart(context.Background(), raw)
			if serr == nil || serr.Code != ErrBadRequest || !strings.Contains(serr.Message, "model") {
				t.Fatalf("MaviStart(%s, model) = %+v, want E_BAD_REQUEST naming model", providerName, serr)
			}
			if started {
				t.Fatalf("provider %s was started although its adapter would ignore model", providerName)
			}
		})
	}
}

func TestMaviStartBlankModelIsAcceptedForEveryProvider(t *testing.T) {
	var gotOpts codingagent.Options
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
			gotOpts = opts
			return newFakeMaviProvider(4324), nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	raw, err := json.Marshal(map[string]any{
		"session_id": "sess-model-blank",
		"provider":   "claude",
		"cwd":        t.TempDir(),
		"mode":       "ask",
		"model":      "   ",
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	if _, serr := managed.MaviStart(context.Background(), raw); serr != nil {
		t.Fatalf("MaviStart with a blank model: %+v", serr)
	}
	if gotOpts.Model != "" {
		t.Fatalf("codingagent.Options.Model = %q, want empty", gotOpts.Model)
	}
}

// maviModelByteBound is the wire bound work.mavi.start documents for model.
const maviModelByteBound = 256

func TestMaviStartRefusesMalformedModel(t *testing.T) {
	cases := map[string]string{
		"oversized":        strings.Repeat("m", maviModelByteBound+1),
		"leading dash":     "--dangerously-skip-permissions",
		"padded dash":      "  -m",
		"embedded newline": "qwen\nmodel",
		"embedded tab":     "qwen\tcoder",
		"embedded NUL":     "qwen\x00coder",
		"C1 control":       "qwen\u0085coder",
		"escape sequence":  "qwen\x1b[31m",
	}
	for name, model := range cases {
		t.Run(name, func(t *testing.T) {
			started := false
			managed, err := NewMaviManagedRunner(
				func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
					started = true
					return newFakeMaviProvider(4325), nil
				},
				func(err error) string { return err.Error() },
			)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = managed.Close() }()

			raw, err := json.Marshal(map[string]any{
				"session_id": "sess-model-bad",
				"provider":   "manvi",
				"cwd":        t.TempDir(),
				"mode":       "ask",
				"model":      model,
			})
			if err != nil {
				t.Fatalf("marshal params: %v", err)
			}
			_, serr := managed.MaviStart(context.Background(), raw)
			if serr == nil || serr.Code != ErrBadRequest || !strings.Contains(serr.Message, "model") {
				t.Fatalf("MaviStart(model=%q) = %+v, want E_BAD_REQUEST naming model", model, serr)
			}
			if started {
				t.Fatalf("provider started with malformed model %q", model)
			}
		})
	}
}

func TestMaviStartAcceptsModelAtTheByteBound(t *testing.T) {
	var gotOpts codingagent.Options
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
			gotOpts = opts
			return newFakeMaviProvider(4326), nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	model := "hf.co/org/" + strings.Repeat("q", maviModelByteBound-len("hf.co/org/"))
	raw, err := json.Marshal(map[string]any{
		"session_id": "sess-model-bound",
		"provider":   "manvi",
		"cwd":        t.TempDir(),
		"mode":       "ask",
		"model":      model,
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	if _, serr := managed.MaviStart(context.Background(), raw); serr != nil {
		t.Fatalf("MaviStart with a %d-byte model: %+v", len(model), serr)
	}
	if gotOpts.Model != model {
		t.Fatalf("codingagent.Options.Model = %q, want %q", gotOpts.Model, model)
	}
}

func TestMaviSetModelUpdatesManviSessionAndRejectsInvalid(t *testing.T) {
	var manviFake *fakeMaviProvider
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
			f := newFakeMaviProvider(4330)
			if opts.Model != "" {
				f.model = opts.Model
			}
			if opts.Provider == "manvi" {
				manviFake = f
			}
			return f, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	// Start a manvi session and a claude session.
	startManvi, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-manvi-switch",
		Provider:  "manvi",
		Cwd:       t.TempDir(),
		Mode:      "ask",
		Model:     "qwen2.5-coder:7b",
	})
	if _, serr := managed.MaviStart(context.Background(), startManvi); serr != nil {
		t.Fatalf("MaviStart(manvi): %+v", serr)
	}

	startClaude, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-claude-switch",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), startClaude); serr != nil {
		t.Fatalf("MaviStart(claude): %+v", serr)
	}

	// Valid switch on manvi session succeeds.
	switchRaw, _ := json.Marshal(MaviSetModelParams{
		SessionID: "sess-manvi-switch",
		Model:     "  llama3.3:70b  ",
	})
	res, serr := managed.MaviSetModel(context.Background(), switchRaw)
	if serr != nil {
		t.Fatalf("MaviSetModel(manvi): %+v", serr)
	}
	if res.SessionID != "sess-manvi-switch" || res.Model != "llama3.3:70b" {
		t.Fatalf("unexpected MaviSetModel result: %+v", res)
	}
	if manviFake == nil || manviFake.Effective().Model != "llama3.3:70b" {
		t.Fatalf("provider effective model = %q, want llama3.3:70b", manviFake.Effective().Model)
	}

	// Non-manvi provider is refused.
	claudeSwitchRaw, _ := json.Marshal(MaviSetModelParams{
		SessionID: "sess-claude-switch",
		Model:     "opus",
	})
	if _, serr := managed.MaviSetModel(context.Background(), claudeSwitchRaw); serr == nil || serr.Code != ErrBadRequest {
		t.Fatalf("MaviSetModel(claude) = %+v, want E_BAD_REQUEST", serr)
	}

	// Invalid model names are refused and keep previous model.
	for _, bad := range []string{"", "   ", "-flag", "bad\nmodel", strings.Repeat("a", maxMaviModelBytes+1)} {
		raw, _ := json.Marshal(MaviSetModelParams{
			SessionID: "sess-manvi-switch",
			Model:     bad,
		})
		if _, serr := managed.MaviSetModel(context.Background(), raw); serr == nil || serr.Code != ErrBadRequest {
			t.Fatalf("MaviSetModel(model=%q) = %+v, want E_BAD_REQUEST", bad, serr)
		}
	}
	if manviFake.Effective().Model != "llama3.3:70b" {
		t.Fatalf("model mutated after invalid switches: %q", manviFake.Effective().Model)
	}
}

func TestMaviFinishedSessionsEvictOnTTLWithoutMaviStart(t *testing.T) {
	var (
		mu        sync.Mutex
		providers = map[string]*fakeMaviProvider{}
		nextPID   = 7100
	)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			mu.Lock()
			nextPID++
			pid := nextPID
			p := newFakeMaviProvider(pid)
			providers[fmt.Sprintf("p-%d", pid)] = p
			mu.Unlock()
			return p, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()
	managed.maviFinishedTTL = 60 * time.Millisecond

	cwd := t.TempDir()
	start := func(id string) (*fakeMaviProvider, *maviSessionEntry) {
		t.Helper()
		raw, _ := json.Marshal(MaviStartParams{
			SessionID: id,
			Provider:  "claude",
			Cwd:       cwd,
			Mode:      "ask",
		})
		res, serr := managed.MaviStart(context.Background(), raw)
		if serr != nil {
			t.Fatalf("MaviStart(%s): %+v", id, serr)
		}
		mu.Lock()
		p := providers[fmt.Sprintf("p-%d", res.PID)]
		mu.Unlock()
		managed.mu.Lock()
		entry := managed.maviSessions[id]
		managed.mu.Unlock()
		return p, entry
	}

	// Start two sessions: finish the first while keeping the second live.
	p1, e1 := start("sess-ttl-1")
	p2, e2 := start("sess-ttl-2")
	_, _ = p1.Close()
	select {
	case <-e1.done:
	case <-time.After(2 * time.Second):
		t.Fatal("sess-ttl-1 did not finish")
	}

	// Without calling MaviStart again, sess-ttl-1 must be evicted once its TTL
	// elapses, while live sess-ttl-2 stays retained.
	deadline := time.Now().Add(2 * time.Second)
	for {
		managed.mu.Lock()
		_, has1 := managed.maviSessions["sess-ttl-1"]
		_, has2 := managed.maviSessions["sess-ttl-2"]
		managed.mu.Unlock()
		if !has1 {
			if !has2 {
				t.Fatal("live sess-ttl-2 was evicted while still running")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for sess-ttl-1 TTL eviction without MaviStart")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Now end sess-ttl-2 and verify the timer arms again and evicts it too.
	_, _ = p2.Close()
	select {
	case <-e2.done:
	case <-time.After(2 * time.Second):
		t.Fatal("sess-ttl-2 did not finish")
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		managed.mu.Lock()
		remaining := len(managed.maviSessions)
		timerNil := managed.maviEvictTimer == nil
		managed.mu.Unlock()
		if remaining == 0 && timerNil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for sess-ttl-2 eviction (remaining=%d timerNil=%v)", remaining, timerNil)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMaviFinishedCapEnforcedOnSessionEndWithoutMaviStart(t *testing.T) {
	provider := newFakeMaviProvider(7200)
	managed, err := NewMaviManagedRunner(
		func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
			return provider, nil
		},
		func(err error) string { return err.Error() },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	now := base.Add(2 * time.Minute)
	managed.now = func() time.Time { return now }

	// Seed maxRetainedFinishedMaviSessions already-finished entries.
	managed.mu.Lock()
	for i := 0; i < maxRetainedFinishedMaviSessions; i++ {
		doneCh := make(chan struct{})
		close(doneCh)
		id := fmt.Sprintf("sess-old-%03d", i)
		managed.maviSessions[id] = &maviSessionEntry{
			id:      id,
			cancel:  func() {},
			ended:   true,
			endedAt: base.Add(time.Duration(i) * time.Second),
			done:    doneCh,
		}
	}
	managed.mu.Unlock()

	raw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-newest",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), raw); serr != nil {
		t.Fatalf("MaviStart: %+v", serr)
	}
	managed.mu.Lock()
	newest := managed.maviSessions["sess-newest"]
	managed.mu.Unlock()

	// End sess-newest without any subsequent MaviStart; cap must apply immediately.
	_, _ = provider.Close()
	select {
	case <-newest.done:
	case <-time.After(2 * time.Second):
		t.Fatal("sess-newest did not finish")
	}

	managed.mu.Lock()
	count := len(managed.maviSessions)
	_, hasOldest := managed.maviSessions["sess-old-000"]
	_, hasNewest := managed.maviSessions["sess-newest"]
	timer := managed.maviEvictTimer
	managed.mu.Unlock()
	if count != maxRetainedFinishedMaviSessions {
		t.Fatalf("retained finished sessions = %d, want %d", count, maxRetainedFinishedMaviSessions)
	}
	if hasOldest {
		t.Fatal("oldest finished session sess-old-000 was not evicted when cap was exceeded")
	}
	if !hasNewest {
		t.Fatal("newest finished session sess-newest should be retained")
	}
	if timer == nil {
		t.Fatal("expected maviEvictTimer to be armed for remaining finished sessions")
	}

	// Close must stop and clear the timer; a late callback must be a safe no-op.
	if err := managed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	managed.mu.Lock()
	afterCloseTimer := managed.maviEvictTimer
	managed.mu.Unlock()
	if afterCloseTimer != nil {
		t.Fatal("expected maviEvictTimer to be nil after Close")
	}
	managed.onMaviEvictTimer(timer)
}
