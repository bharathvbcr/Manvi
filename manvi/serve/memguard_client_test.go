package serve

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// fakeMemguardStore is a minimal in-memory managedStore for testing ManagedRunner
// coordination with memguard without needing the external dcstore binary.
type fakeMemguardStore struct {
	mu           sync.Mutex
	run          managedRun
	finishReason string
	finishState  string
	finishOut    string
}

func newFakeMemguardStore(id, cwd string) *fakeMemguardStore {
	s := &fakeMemguardStore{
		run: managedRun{
			ID:             id,
			Revision:       1,
			Kind:           "managed",
			State:          "prepared",
			Provider:       "codex",
			Mode:           "ask",
			Cwd:            cwd,
			SourceRevision: 1,
		},
	}
	s.run.Brief.Markdown = "Test managed task brief"
	return s
}

func (s *fakeMemguardStore) Workbench(_ context.Context, method string, input json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch method {
	case "runs.get":
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: s.run})
	case "runs.claim":
		var in struct {
			Owner   string `json:"owner_id"`
			Session string `json:"session_id"`
		}
		_ = json.Unmarshal(input, &in)
		s.run.Owner = in.Owner
		s.run.Session = in.Session
		s.run.State = "claimed"
		s.run.Revision++
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: s.run})
	case "runs.started":
		s.run.State = "running"
		s.run.Revision++
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: s.run})
	case "runs.protocol":
		var in struct {
			Thread        string `json:"provider_thread_id"`
			State         string `json:"provider_state"`
			Configuration string `json:"effective_configuration"`
		}
		_ = json.Unmarshal(input, &in)
		s.run.Thread = in.Thread
		s.run.ProviderState = in.State
		s.run.Configuration = in.Configuration
		s.run.Revision++
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: s.run})
	case "runs.finish":
		var in struct {
			Outcome       string `json:"outcome"`
			Reason        string `json:"reason"`
			ProviderState string `json:"provider_state"`
		}
		_ = json.Unmarshal(input, &in)
		s.run.State = in.Outcome
		if in.ProviderState != "" {
			s.run.ProviderState = in.ProviderState
		}
		s.run.Revision++
		s.finishOut = in.Outcome
		s.finishReason = in.Reason
		s.finishState = s.run.ProviderState
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: s.run})
	case "decisions.list":
		return json.RawMessage(`{"items":[]}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (s *fakeMemguardStore) CreateDecision(_ context.Context, _ store.DecisionRequest) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (s *fakeMemguardStore) ClaimDecision(_ context.Context, _ store.DecisionRequest, _ string, _ int64) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

type mockMemguardServer struct {
	path string
	ln   net.Listener

	mu   sync.Mutex
	conn net.Conn
	msgs chan memguardMsg
}

// shortSocketDir makes a directory short enough to hold a unix socket and
// removes it when the test ends. macOS caps a socket path at 104 bytes, which a
// t.TempDir() path can exceed, so POSIX hosts use /tmp; Windows has no /tmp, and
// its own temp directory is short enough for its 108-byte limit.
func shortSocketDir(t *testing.T, pattern string) string {
	t.Helper()
	parent := "/tmp"
	if runtime.GOOS == "windows" {
		parent = ""
	}
	dir, err := os.MkdirTemp(parent, pattern)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startMockMemguardServer(t *testing.T) *mockMemguardServer {
	t.Helper()
	dir := shortSocketDir(t, "manvi-mg-*")
	sockPath := filepath.Join(dir, "memguard.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := &mockMemguardServer{
		path: sockPath,
		ln:   ln,
		msgs: make(chan memguardMsg, 32),
	}
	t.Cleanup(func() {
		_ = ln.Close()
		srv.mu.Lock()
		if srv.conn != nil {
			_ = srv.conn.Close()
		}
		srv.mu.Unlock()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conn = conn
			srv.mu.Unlock()
			go func(c net.Conn) {
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var m memguardMsg
					if json.Unmarshal(sc.Bytes(), &m) == nil {
						srv.msgs <- m
					}
				}
			}(conn)
		}
	}()
	return srv
}

func (s *mockMemguardServer) send(t *testing.T, line string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		c := s.conn
		s.mu.Unlock()
		if c != nil {
			if _, err := fmt.Fprintln(c, line); err != nil {
				t.Fatalf("mock memguard send: %v", err)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mock memguard server never received a client connection")
}

func (s *mockMemguardServer) awaitMsg(t *testing.T, wantType string) memguardMsg {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case m := <-s.msgs:
			if m.Type == wantType {
				return m
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q message from Manvi", wantType)
		}
	}
}

func newTestManagedRunnerWithStore(t *testing.T, st managedStore, factory ManagedFactory) *ManagedRunner {
	t.Helper()
	r := &ManagedRunner{
		client:       st,
		factory:      factory,
		failureText:  func(err error) string { return err.Error() },
		jobs:         make(map[string]*managedJob),
		follows:      make(map[string]*armedFollow),
		history:      make(map[string]*runHistoryEntry),
		historyOrder: list.New(),
		pool:         NewBudgetPool(),
		maviSessions: make(map[string]*maviSessionEntry),
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func waitUntil(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestMemguardClientPausesAdmissionOnWarningAndSwap(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	st := newFakeMemguardStore("run-admit", root)
	var sessions []*ctxOnlySession
	var mu sync.Mutex
	runner := newTestManagedRunnerWithStore(t, st, ctxOnlyFactory(&sessions, &mu))

	var logBuf syncBuffer
	client := NewMemguardClient(srv.path, &logBuf)
	runner.SetMemguardClient(client)
	waitUntil(t, client.Connected, "memguard client did not connect")

	prepReq := json.RawMessage(`{"id":"run-admit","request_id":"req-1","expected_revision":1}`)

	// 1. Warning pressure pauses new runs with a retryable E_BUSY error.
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := client.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	_, err := runner.Prepare(context.Background(), prepReq)
	var se *Error
	if !errors.As(err, &se) || se.Code != ErrBusy || !se.Retryable {
		t.Fatalf("want retryable E_BUSY under warning pressure, got %v", err)
	}

	// 2. Normal pressure but hot swap still pauses new runs.
	srv.send(t, `{"type":"pressure","level":1,"swap_hot":true,"swap_frac":0.82,"swap_frac_limit":0.75}`)
	waitUntil(t, func() bool {
		lvl, hot, _ := client.PressureState()
		return lvl == 1 && hot
	}, "client did not observe swap_hot")

	_, err = runner.Prepare(context.Background(), prepReq)
	if !errors.As(err, &se) || se.Code != ErrBusy || !se.Retryable || !strings.Contains(se.Message, "swap") {
		t.Fatalf("want retryable E_BUSY naming swap under hot swap, got %v", err)
	}

	// 3. Pressure and swap return to normal: admission resumes.
	srv.send(t, `{"type":"pressure","level":1,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, hot, _ := client.PressureState()
		return lvl == 1 && !hot
	}, "client did not observe pressure recovery")

	prepared, err := runner.Prepare(context.Background(), prepReq)
	if err != nil {
		t.Fatalf("Prepare failed after pressure cleared: %v", err)
	}
	if prepared.ID != "run-admit" || prepared.PID != 123 {
		t.Fatalf("unexpected prepared result: %+v", prepared)
	}
}

func TestMemguardPreTerminateCancelsCleanlyWithoutHoldingCheckout(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	st := newFakeMemguardStore("run-mg", root)
	var sessions []*ctxOnlySession
	var mu sync.Mutex
	runner := newTestManagedRunnerWithStore(t, st, ctxOnlyFactory(&sessions, &mu))

	var logBuf syncBuffer
	client := NewMemguardClient(srv.path, &logBuf)
	runner.SetMemguardClient(client)
	waitUntil(t, client.Connected, "memguard client did not connect")

	prepared, err := runner.Prepare(context.Background(), json.RawMessage(`{"id":"run-mg","request_id":"req-1","expected_revision":1}`))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Manvi registers the active job's PGID with memguard.
	reg := srv.awaitMsg(t, "register")
	if reg.JobID != "run-mg" || reg.PGID != 123 || reg.DrainMS <= 0 || reg.DrainMS > memguardMaxDrain.Milliseconds() {
		t.Fatalf("unexpected register message: %+v", reg)
	}

	activateReq := json.RawMessage(fmt.Sprintf(`{"id":"run-mg","owner_id":%q,"session_id":%q,"process_id":123,"process_start":"birth-1"}`, prepared.Owner, prepared.Session))
	if _, err := runner.Activate(context.Background(), activateReq); err != nil {
		t.Fatalf("Activate: %v", err)
	}

	runner.mu.Lock()
	job := runner.jobs["run-mg"]
	runner.mu.Unlock()
	if job == nil {
		t.Fatal("missing active job run-mg")
	}

	// memguard emits a pre_terminate warning for this registered group.
	srv.send(t, `{"type":"pre_terminate","job_id":"run-mg","pgid":123,"pid":123,"name":"codex","reason":"over-cap","drain_ms":3000}`)

	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not drain and finish after memguard pre_terminate")
	}

	// Manvi unregisters the finished job.
	unreg := srv.awaitMsg(t, "unregister")
	if unreg.JobID != "run-mg" || unreg.PGID != 123 {
		t.Fatalf("unexpected unregister message: %+v", unreg)
	}

	// Session was closed cleanly and checkout was NOT held.
	mu.Lock()
	closed := len(sessions) == 1 && sessions[0].closed.Load()
	mu.Unlock()
	if !closed {
		t.Fatal("expected provider session to be closed cleanly")
	}
	if blocked := runner.BlockedCheckouts(); len(blocked) != 0 {
		t.Fatalf("checkout was unexpectedly held after coordinated drain: %+v", blocked)
	}

	// Memory-pressure cancellation reason is logged and persisted to the store.
	if !strings.Contains(logBuf.String(), "host memory pressure") || !strings.Contains(logBuf.String(), "over-cap") {
		t.Fatalf("memguard log missing cancellation reason: %q", logBuf.String())
	}
	st.mu.Lock()
	reason, state, out := st.finishReason, st.finishState, st.finishOut
	st.mu.Unlock()
	if out != "exited" || state != "interrupted" {
		t.Fatalf("want outcome=exited provider_state=interrupted, got outcome=%q state=%q", out, state)
	}
	if !strings.Contains(reason, "host memory pressure") || !strings.Contains(reason, "over-cap") {
		t.Fatalf("persisted run finish reason missing memory-pressure cause: %q", reason)
	}
}

func TestMemguardClientUnreachableDoesNotBlockManagedRunner(t *testing.T) {
	client := NewMemguardClient(filepath.Join(t.TempDir(), "does-not-exist.sock"), nil)
	if err := client.AdmissionError(); err != nil {
		t.Fatalf("disconnected client should not block admission, got %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = client.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on unreachable memguard socket")
	}
}

func TestMemguardClientRejectsUntrustedPeerUID(t *testing.T) {
	srv := startMockMemguardServer(t)
	var logBuf syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	client := &MemguardClient{
		socketPath:    srv.path,
		log:           &logBuf,
		peerUID:       func(*net.UnixConn) (uint32, error) { return uint32(os.Geteuid()) + 1234, nil },
		ctx:           ctx,
		cancel:        cancel,
		pressureLevel: memguardPressureNormal,
		regs:          make(map[memguardRegKey]memguardReg),
	}
	client.wg.Add(1)
	go client.run()
	t.Cleanup(func() { _ = client.Close() })

	waitUntil(t, func() bool {
		return strings.Contains(logBuf.String(), "refusing untrusted memguard socket")
	}, "client did not log refusal of untrusted peer UID")

	if client.Connected() {
		t.Fatal("client connected to a socket served by an unauthorized peer UID")
	}
}

type multiSessionStore struct {
	mu   sync.Mutex
	runs map[string]managedRun
}

func newMultiSessionStore(runs ...managedRun) *multiSessionStore {
	m := make(map[string]managedRun, len(runs))
	for _, r := range runs {
		m[r.ID] = r
	}
	return &multiSessionStore{runs: m}
}

func (s *multiSessionStore) Workbench(_ context.Context, method string, input json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var idIn struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(input, &idIn)
	run := s.runs[idIn.ID]
	switch method {
	case "runs.get":
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: run})
	case "runs.claim":
		var in struct {
			Owner   string `json:"owner_id"`
			Session string `json:"session_id"`
		}
		_ = json.Unmarshal(input, &in)
		run.Owner = in.Owner
		run.Session = in.Session
		run.State = "claimed"
		run.Revision++
		s.runs[run.ID] = run
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: run})
	case "runs.started":
		run.State = "running"
		run.Revision++
		s.runs[run.ID] = run
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: run})
	case "runs.protocol":
		run.Revision++
		s.runs[run.ID] = run
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: run})
	case "runs.finish":
		var in struct {
			Outcome       string `json:"outcome"`
			ProviderState string `json:"provider_state"`
		}
		_ = json.Unmarshal(input, &in)
		run.State = in.Outcome
		if in.ProviderState != "" {
			run.ProviderState = in.ProviderState
		}
		run.Revision++
		s.runs[run.ID] = run
		return json.Marshal(struct {
			Item managedRun `json:"item"`
		}{Item: run})
	case "decisions.list":
		return json.RawMessage(`{"items":[]}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (s *multiSessionStore) CreateDecision(_ context.Context, _ store.DecisionRequest) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (s *multiSessionStore) ClaimDecision(_ context.Context, _ store.DecisionRequest, _ string, _ int64) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

type pidSession struct {
	*ctxOnlySession
	pid int
}

func (p *pidSession) PID() int { return p.pid }

func TestMemguardClientForwardsChildPGIDsAndDrainsOnlyTargetedSession(t *testing.T) {
	srv := startMockMemguardServer(t)
	rootA := t.TempDir()
	rootB := t.TempDir()
	runA := managedRun{ID: "run-a", Revision: 1, Kind: "managed", State: "prepared", Provider: "manvi", Mode: "ask", Cwd: rootA, SourceRevision: 1}
	runA.Brief.Markdown = "task A"
	runB := managedRun{ID: "run-b", Revision: 1, Kind: "managed", State: "prepared", Provider: "manvi", Mode: "ask", Cwd: rootB, SourceRevision: 1}
	runB.Brief.Markdown = "task B"
	st := newMultiSessionStore(runA, runB)

	var (
		mu       sync.Mutex
		nextPID  = 2000
		hooks    = map[string]func(int, bool){}
		sessions = map[string]*pidSession{}
	)
	factory := func(ctx context.Context, opts codingagent.Options) (ManagedSession, error) {
		mu.Lock()
		nextPID++
		pid := nextPID
		s := &pidSession{ctxOnlySession: &ctxOnlySession{}, pid: pid}
		if opts.Cwd == rootA {
			hooks["run-a"] = opts.OnChildPGID
			sessions["run-a"] = s
		} else {
			hooks["run-b"] = opts.OnChildPGID
			sessions["run-b"] = s
		}
		mu.Unlock()
		return s, nil
	}

	runner := newTestManagedRunnerWithStore(t, st, factory)
	var logBuf syncBuffer
	client := NewMemguardClient(srv.path, &logBuf)
	runner.SetMemguardClient(client)
	waitUntil(t, client.Connected, "memguard client did not connect")

	prepA, err := runner.Prepare(context.Background(), json.RawMessage(`{"id":"run-a","request_id":"req-a","expected_revision":1}`))
	if err != nil {
		t.Fatalf("Prepare(run-a): %v", err)
	}
	regA := srv.awaitMsg(t, "register")
	if regA.JobID != "run-a" || regA.PGID != prepA.PID {
		t.Fatalf("unexpected register for run-a: %+v", regA)
	}

	prepB, err := runner.Prepare(context.Background(), json.RawMessage(`{"id":"run-b","request_id":"req-b","expected_revision":1}`))
	if err != nil {
		t.Fatalf("Prepare(run-b): %v", err)
	}
	regB := srv.awaitMsg(t, "register")
	if regB.JobID != "run-b" || regB.PGID != prepB.PID {
		t.Fatalf("unexpected register for run-b: %+v", regB)
	}
	if prepA.PID == prepB.PID {
		t.Fatalf("concurrent runs collided on PID %d", prepA.PID)
	}

	if _, err := runner.Activate(context.Background(), json.RawMessage(fmt.Sprintf(`{"id":"run-a","owner_id":%q,"session_id":%q,"process_id":%d,"process_start":"b-a"}`, prepA.Owner, prepA.Session, prepA.PID))); err != nil {
		t.Fatalf("Activate(run-a): %v", err)
	}
	if _, err := runner.Activate(context.Background(), json.RawMessage(fmt.Sprintf(`{"id":"run-b","owner_id":%q,"session_id":%q,"process_id":%d,"process_start":"b-b"}`, prepB.Owner, prepB.Session, prepB.PID))); err != nil {
		t.Fatalf("Activate(run-b): %v", err)
	}

	// Simulate devcouncil_exec_command spawning child PGID 3001 inside run-a's worker.
	mu.Lock()
	hookA := hooks["run-a"]
	mu.Unlock()
	if hookA == nil {
		t.Fatal("OnChildPGID was not passed to factory")
	}
	hookA(3001, true)
	regChild := srv.awaitMsg(t, "register")
	if regChild.JobID != "run-a" || regChild.PGID != 3001 {
		t.Fatalf("unexpected child PGID register: %+v", regChild)
	}

	// Memguard sends pre_terminate targeting child PGID 3001 of run-a.
	srv.send(t, `{"type":"pre_terminate","job_id":"run-a","pgid":3001,"pid":3001,"name":"go-build","reason":"over-cap","drain_ms":3000}`)

	runner.mu.Lock()
	jobA := runner.jobs["run-a"]
	jobB := runner.jobs["run-b"]
	runner.mu.Unlock()

	select {
	case <-jobA.done:
	case <-time.After(3 * time.Second):
		t.Fatal("run-a did not drain after pre_terminate on its child build PGID")
	}

	// Both run-a's worker PGID and child build PGID must be unregistered.
	unregSeen := map[int]bool{}
	for len(unregSeen) < 2 {
		m := srv.awaitMsg(t, "unregister")
		if m.JobID != "run-a" {
			t.Fatalf("unexpected unregister for non-targeted job: %+v", m)
		}
		unregSeen[m.PGID] = true
	}
	if !unregSeen[prepA.PID] || !unregSeen[3001] {
		t.Fatalf("expected unregisters for worker %d and child 3001, got %+v", prepA.PID, unregSeen)
	}

	// Sibling session run-b must still be running and unclosed.
	select {
	case <-jobB.done:
		t.Fatal("sibling session run-b was unexpectedly terminated")
	default:
	}
	mu.Lock()
	bClosed := sessions["run-b"].closed.Load()
	mu.Unlock()
	if bClosed {
		t.Fatal("sibling session run-b provider was unexpectedly closed")
	}
}

// syncBuffer is a log sink safe to read while the client's goroutine writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startPeerTestClient(t *testing.T, path string, log io.Writer, peer func(*net.UnixConn) (uint32, error)) *MemguardClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	client := &MemguardClient{
		socketPath:    path,
		log:           log,
		peerUID:       peer,
		ctx:           ctx,
		cancel:        cancel,
		pressureLevel: memguardPressureNormal,
		regs:          make(map[memguardRegKey]memguardReg),
	}
	client.wg.Add(1)
	go client.run()
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// A refused peer leaves the client disconnected, which admission reads as no
// memguard gate. host.resources.status must say so, and the refusal is logged
// once rather than on every reconnect attempt.
func TestMemguardRefusedPeerIsReportedInResourceStatus(t *testing.T) {
	srv := startMockMemguardServer(t)
	var logBuf syncBuffer
	client := startPeerTestClient(t, srv.path, &logBuf, func(*net.UnixConn) (uint32, error) {
		return uint32(os.Geteuid()) + 1234, nil
	})
	steward := NewHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.SetMemguardStatusSource(client.Status)

	waitUntil(t, func() bool {
		mg := steward.Status().Memguard
		return mg != nil && mg.Peer == MemguardPeerRefused
	}, "host.resources.status did not report the refused memguard peer")
	mg := steward.Status().Memguard
	if mg.Connected || mg.Socket != srv.path || !strings.Contains(mg.PeerDetail, "uid") {
		t.Fatalf("memguard status = %+v, want disconnected, socket %q and the refused uid", mg, srv.path)
	}
	// Let several reconnect attempts pass; the refusal is logged once.
	time.Sleep(4 * memguardMinReconnect)
	if n := strings.Count(logBuf.String(), "refusing untrusted memguard socket"); n != 1 {
		t.Fatalf("refusal logged %d times, want once:\n%s", n, logBuf.String())
	}
}

// On a platform without unix peer credentials the connection is used, the
// status says it was not verified, and the log says so once.
func TestMemguardUnverifiablePeerIsUsedAndSaidOnce(t *testing.T) {
	srv := startMockMemguardServer(t)
	var logBuf syncBuffer
	client := startPeerTestClient(t, srv.path, &logBuf, func(*net.UnixConn) (uint32, error) {
		return 0, errMemguardPeerCredUnsupported
	})
	waitUntil(t, client.Connected, "client did not connect to an unverifiable peer")
	st := client.Status()
	if st.Peer != MemguardPeerUnverified || !st.Connected {
		t.Fatalf("status = %+v, want connected and unverified", st)
	}
	if n := strings.Count(logBuf.String(), "without verifying its server"); n != 1 {
		t.Fatalf("unverified peer logged %d times, want once:\n%s", n, logBuf.String())
	}
}

// A trusted peer is reported verified, and a steward with no memguard source
// leaves the field out.
func TestMemguardVerifiedPeerStatus(t *testing.T) {
	srv := startMockMemguardServer(t)
	client := startPeerTestClient(t, srv.path, io.Discard, func(*net.UnixConn) (uint32, error) {
		return uint32(os.Geteuid()), nil
	})
	waitUntil(t, client.Connected, "client did not connect to a trusted peer")
	if st := client.Status(); st.Peer != MemguardPeerVerified {
		t.Fatalf("status = %+v, want verified", st)
	}
	if got := NewHostResourceSteward(HostResourceConfig{SkipInitialSample: true}).Status().Memguard; got != nil {
		t.Fatalf("steward without a memguard client reported %+v", got)
	}
}

// Every unregister memguard receives names both the job and the group. A
// child's unregister, a worker whose PID is unknown (0), and the job's final
// sweep never send a job-only line, which memguard would apply to every
// group of the job, the worker's included.
func TestMemguardUnregistersAlwaysCarryJobAndPGID(t *testing.T) {
	srv := startMockMemguardServer(t)
	client := NewMemguardClient(srv.path, io.Discard)
	t.Cleanup(func() { _ = client.Close() })
	waitUntil(t, client.Connected, "memguard client did not connect")
	r := &ManagedRunner{}
	r.SetMemguardClient(client)

	job := &managedJob{id: "run-pg", childPGIDs: map[int]struct{}{}}
	r.memguardRegister(job.id, 100) // the worker
	r.memguardRegister(job.id, 200) // a child group
	job.childPGIDs[200] = struct{}{}
	for range 2 {
		srv.awaitMsg(t, "register")
	}

	r.memguardUnregister(job.id, 0)   // a worker with no known PID
	r.memguardUnregister("", 200)     // no job
	r.memguardUnregisterJob(job, 100) // the job's final sweep: worker, then children

	var got []memguardMsg
	for range 2 {
		got = append(got, srv.awaitMsg(t, "unregister"))
	}
	select {
	case m := <-srv.msgs:
		t.Fatalf("unexpected extra message %+v", m)
	case <-time.After(150 * time.Millisecond):
	}
	seen := map[int]bool{}
	for _, m := range got {
		if m.JobID != "run-pg" || m.PGID <= 0 {
			t.Fatalf("unregister %+v lacks a job id or a pgid", m)
		}
		seen[m.PGID] = true
	}
	if !seen[100] || !seen[200] {
		t.Fatalf("unregisters %+v, want one for the worker (100) and one for the child (200)", got)
	}
	client.mu.Lock()
	left := len(client.regs)
	client.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d registrations left after the job's sweep", left)
	}
}

// A child group the worker reports after the job's final sweep is not
// registered: nothing would ever unregister it.
func TestMemguardChildStartAfterSweepIsNotRegistered(t *testing.T) {
	srv := startMockMemguardServer(t)
	client := NewMemguardClient(srv.path, io.Discard)
	t.Cleanup(func() { _ = client.Close() })
	waitUntil(t, client.Connected, "memguard client did not connect")
	r := &ManagedRunner{}
	r.SetMemguardClient(client)

	job := &managedJob{id: "run-late"}
	r.jobChildPGID(job, 300, true)
	if m := srv.awaitMsg(t, "register"); m.PGID != 300 || m.JobID != "run-late" {
		t.Fatalf("register = %+v, want run-late/300", m)
	}
	r.memguardUnregisterJob(job, 100)
	for range 2 {
		srv.awaitMsg(t, "unregister")
	}
	r.jobChildPGID(job, 301, true) // late: the job is gone
	select {
	case m := <-srv.msgs:
		t.Fatalf("late child start reached memguard: %+v", m)
	case <-time.After(150 * time.Millisecond):
	}
	client.mu.Lock()
	left := len(client.regs)
	client.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d registrations left after the sweep and a late child start", left)
	}
}
