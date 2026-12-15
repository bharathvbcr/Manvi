package serve

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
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
	ln, err := net.Listen("unix", sockPath)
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

	var logBuf bytes.Buffer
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

	var logBuf bytes.Buffer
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
