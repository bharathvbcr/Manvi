package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

type fakeMaviProvider struct {
	mu        sync.Mutex
	pid       int
	events    chan codingagent.Event
	responses chan codingagent.Response
	done      chan struct{}
	closed    bool
}

func newFakeMaviProvider(pid int) *fakeMaviProvider {
	return &fakeMaviProvider{
		pid:       pid,
		events:    make(chan codingagent.Event, 16),
		responses: make(chan codingagent.Response, 4),
		done:      make(chan struct{}),
	}
}

func (f *fakeMaviProvider) PID() int                         { return f.pid }
func (f *fakeMaviProvider) Initialize(context.Context) error { return nil }
func (f *fakeMaviProvider) Effective() codingagent.Effective {
	return codingagent.Effective{Model: "fake-model"}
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
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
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
	c1, err := net.Dial("unix", sockPath)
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

	// Verify ActiveCount keeps the daemon alive while disconnected.
	if managed.ActiveCount() < 1 {
		t.Fatalf("expected ActiveCount >= 1 for live Mavi session, got %d", managed.ActiveCount())
	}

	// Client 2 reconnects, calls serve.status, sees sess-remote-1 alive, and answers req-42.
	c2, err := net.Dial("unix", sockPath)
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

func TestMaviStartAcpAdapterForwardsProgramArgsEnvAndRejectsInvalid(t *testing.T) {
	var captured codingagent.Options
	provider := newFakeMaviProvider(5151)
	managed, err := NewMaviManagedRunner(func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
		captured = opts
		return provider, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = managed.Close() }()

	// Missing program for provider "acp" must be rejected.
	badRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-acp-bad",
		Provider:  "acp",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := managed.MaviStart(context.Background(), badRaw); serr == nil {
		t.Fatalf("expected error when acp program is omitted")
	}

	// Non-acp provider with program/args must be rejected.
	badClaudeRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-claude-bad",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
		Program:   "/usr/bin/custom-acp",
	})
	if _, serr := managed.MaviStart(context.Background(), badClaudeRaw); serr == nil {
		t.Fatalf("expected error when program is supplied for non-acp provider")
	}

	// Valid ACP session forwards program, args, env, and model to the managed factory.
	cwd := t.TempDir()
	okRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "sess-acp-1",
		Provider:  "acp",
		Cwd:       cwd,
		Mode:      "ask",
		Program:   "/usr/local/bin/custom-acp",
		Args:      []string{"--stdio", "--profile", "dev"},
		Env:       map[string]string{"ACP_TRACE": "1"},
		Model:     "custom-model-1",
	})
	res, serr := managed.MaviStart(context.Background(), okRaw)
	if serr != nil {
		t.Fatalf("MaviStart acp failed: %+v", serr)
	}
	if res.SessionID != "sess-acp-1" || res.PID != 5151 {
		t.Fatalf("unexpected MaviStartResult: %+v", res)
	}
	if captured.Provider != "acp" || captured.Program != "/usr/local/bin/custom-acp" {
		t.Fatalf("captured provider/program mismatch: %+v", captured)
	}
	if len(captured.Args) != 3 || captured.Args[0] != "--stdio" || captured.Args[2] != "dev" {
		t.Fatalf("captured args mismatch: %+v", captured.Args)
	}
	if len(captured.ExtraEnv) != 1 || captured.ExtraEnv[0] != "ACP_TRACE=1" {
		t.Fatalf("captured extra env mismatch: %+v", captured.ExtraEnv)
	}
	if captured.Model != "custom-model-1" {
		t.Fatalf("captured model = %q, want custom-model-1", captured.Model)
	}
	stopRaw, _ := json.Marshal(MaviControlParams{SessionID: "sess-acp-1"})
	if _, serr := managed.MaviStop(stopRaw); serr != nil {
		t.Fatalf("MaviStop failed: %+v", serr)
	}
}
