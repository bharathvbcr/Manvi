package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

func TestCheckShimPlatformSupportExplicitlyReportsUnsupportedPlatforms(t *testing.T) {
	if err := checkShimPlatformSupportWith(false, true, nil); !errors.Is(err, ErrShimUnsupportedPlatform) {
		t.Fatalf("unixSupported=false: got %v, want ErrShimUnsupportedPlatform", err)
	}
	if err := checkShimPlatformSupportWith(true, false, nil); !errors.Is(err, ErrShimUnsupportedPlatform) {
		t.Fatalf("peerSupported=false: got %v, want ErrShimUnsupportedPlatform", err)
	}
	if err := checkShimPlatformSupportWith(true, true, codingagent.ErrProcessStartUnsupported); !errors.Is(err, ErrShimUnsupportedPlatform) {
		t.Fatalf("procStartUnsupported: got %v, want ErrShimUnsupportedPlatform", err)
	}
	if err := checkShimPlatformSupportWith(true, true, nil); err != nil {
		t.Fatalf("supported platform: got %v, want nil", err)
	}
}

func TestShimServerSecurityBufferAndReconnectReplay(t *testing.T) {
	dir, err := os.MkdirTemp("", "mvshim-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "run.sock")

	fake := &managedTestSession{
		ctx:    t.Context(),
		config: codingagent.Effective{Cwd: dir, Model: "test-model"},
		events: make(chan codingagent.Event, 32),
	}
	fake.config.Thread.ID = "thread-shim"

	cfg := ShimLaunchConfig{
		RunID:           "run-buf",
		OwnerID:         "manvi-owner-1",
		SessionID:       "sess-1",
		SocketPath:      sockPath,
		BufferMaxEvents: 3, // Small cap to verify bounded eviction
	}
	srv, err := NewShimServer(t.Context(), cfg, fake)
	if err != nil {
		t.Fatalf("NewShimServer: %v", err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _, _ = srv.Close() })

	// Verify mode 0600 on the shim Unix socket.
	info, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("shim socket mode = %v, want 0600 socket", info.Mode())
	}

	// Verify peer-UID mismatch is refused.
	origPeer := srv.peer
	srv.peer = func(*net.UnixConn) (uint32, error) { return uint32(os.Geteuid()) + 1, nil }
	if _, _, err := DialShim(t.Context(), sockPath, 0); err == nil {
		t.Fatal("expected DialShim to fail when peer UID does not match")
	}
	srv.peer = origPeer

	// Connect client 1, initialize, start turn, read first event, then Detach().
	c1, st, err := DialShim(t.Context(), sockPath, 0)
	if err != nil {
		t.Fatalf("DialShim c1: %v", err)
	}
	if st.RunID != "run-buf" {
		t.Fatalf("status.RunID = %q, want run-buf", st.RunID)
	}
	if err := c1.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := c1.StartTurn(t.Context(), "hello"); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	// managedTestSession.StartTurn emits a synthetic TurnID event; read until we see "first".
	fake.events <- codingagent.Event{TurnID: "t1", Text: "first"}
	var gotFirst bool
	for range 4 {
		ev, err := c1.Next(t.Context())
		if err != nil {
			t.Fatalf("c1.Next: %v", err)
		}
		if ev.Text == "first" {
			gotFirst = true
			break
		}
	}
	if !gotFirst {
		t.Fatal("did not receive 'first' event on c1")
	}
	lastSeq := c1.LastSeq()
	if err := c1.Detach(); err != nil {
		t.Fatalf("c1.Detach: %v", err)
	}

	// Emit 4 events while detached; BufferMaxEvents=3 should evict the oldest and keep the latest 3.
	fake.events <- codingagent.Event{Text: "ev-2"}
	fake.events <- codingagent.Event{Text: "ev-3"}
	fake.events <- codingagent.Event{Text: "ev-4"}
	fake.events <- codingagent.Event{Text: "ev-5", Status: "completed"}

	waitFor(t, "shim to buffer events while detached", func() bool {
		return srv.statusSnapshot().LastSeq >= lastSeq+4
	})
	snap := srv.statusSnapshot()
	if snap.DroppedEvents == 0 {
		t.Fatalf("expected bounded buffer to drop oldest event when exceeding BufferMaxEvents=3, got dropped=%d", snap.DroppedEvents)
	}
	if fake.closed.Load() {
		t.Fatal("provider session was closed when client detached")
	}

	// Reconnect client 2 from lastSeq and verify buffered events replay cleanly.
	c2, st2, err := DialShim(t.Context(), sockPath, lastSeq)
	if err != nil {
		t.Fatalf("DialShim c2: %v", err)
	}
	if !st2.Initialized || !st2.TurnStarted {
		t.Fatalf("expected adopted shim status initialized=true turnStarted=true, got %+v", st2)
	}
	var gotTexts []string
	for {
		ev, err := c2.Next(t.Context())
		if err != nil {
			t.Fatalf("c2.Next: %v", err)
		}
		gotTexts = append(gotTexts, ev.Text)
		if ev.Status == "completed" {
			break
		}
	}
	if len(gotTexts) != 3 || gotTexts[0] != "ev-3" || gotTexts[1] != "ev-4" || gotTexts[2] != "ev-5" {
		t.Fatalf("replayed texts = %v, want [ev-3 ev-4 ev-5]", gotTexts)
	}

	// Explicit Close terminates the underlying provider session.
	if _, err := c2.Close(); err != nil {
		t.Fatalf("c2.Close: %v", err)
	}
	if !fake.closed.Load() {
		t.Fatal("expected underlying provider session to be closed on explicit Close()")
	}
}

func TestManagedRunnerDetachAndAdoptCompletesWithoutWorkLoss(t *testing.T) {
	root := t.TempDir()
	common := fixtureGitDir(t, root)
	dbPath := filepath.Join(t.TempDir(), "profile.sqlite")
	client := storeguard.NewClient(t, testsupport.DCStore(t), dbPath)
	enhancementCall(t, client, "repositories.put", fmt.Sprintf(`{"id":"r","request_id":"r","expected_revision":0,"name":"Repo","identity_key":%q}`, "local:"+common))
	enhancementCall(t, client, "items.put", `{"id":"t","request_id":"t","expected_revision":0,"title":"Adopt fixture","repository_ids":["r"],"primary_repository_id":"r"}`)
	prepare := fmt.Sprintf(`{"id":"run-adopt","request_id":"prep","expected_revision":0,"kind":"managed","task_id":"t","source_revision":1,"repository_id":"r","repository_revision":1,"provider":"claude","permission_mode":"ask","cwd":%q,"git_dir":%q,"git_common_dir":%q,"head_oid":null}`, root, common, common)
	enhancementCall(t, client, "runs.prepare", prepare)

	stateDir, err := os.MkdirTemp("", "mvstate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	fake := &managedTestSession{
		ctx:       t.Context(),
		config:    codingagent.Effective{Cwd: root, Model: "fixture"},
		events:    make(chan codingagent.Event, 32),
		leaveOpen: true,
	}
	fake.config.Thread.ID = "thread-adopt"
	var shimSrv *ShimServer
	t.Cleanup(func() {
		if shimSrv != nil {
			_, _ = shimSrv.Close()
		}
	})

	runner1, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("factory should not be called directly when shims enabled")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.EnableShims("/bin/true", stateDir); err != nil {
		t.Fatalf("EnableShims: %v", err)
	}
	runner1.shimLauncher = func(ctx context.Context, _ string, cfg ShimLaunchConfig) (*ShimClient, ShimReady, error) {
		srv, serr := NewShimServer(context.Background(), cfg, fake)
		if serr != nil {
			return nil, ShimReady{}, serr
		}
		shimSrv = srv
		go func() { _ = srv.Serve() }()
		c, _, derr := DialShim(ctx, cfg.SocketPath, 0)
		if derr != nil {
			return nil, ShimReady{}, derr
		}
		return c, srv.Ready(), nil
	}

	prepared, err := runner1.Prepare(t.Context(), json.RawMessage(`{"id":"run-adopt","request_id":"p1","expected_revision":1}`))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := runner1.Activate(t.Context(), json.RawMessage(fmt.Sprintf(`{"id":"run-adopt","owner_id":%q,"session_id":%q,"process_id":%d,"process_start":"fixture-start"}`, prepared.Owner, prepared.Session, prepared.PID))); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	waitFor(t, "shim turn to start", func() bool {
		return shimSrv != nil && shimSrv.statusSnapshot().TurnStarted
	})

	// Planned upgrade: Detach runner1 without killing the shim or provider.
	if err := runner1.Detach(); err != nil {
		t.Fatalf("runner1.Detach: %v", err)
	}
	if fake.closed.Load() {
		t.Fatal("provider was closed during Detach()")
	}

	// Provider emits progress and completes while daemon is down.
	fake.events <- codingagent.Event{TurnID: "turn-1", Text: "buffered-during-restart "}
	fake.events <- codingagent.Event{Text: "finished-cleanly", Status: "completed"}

	// Start runner2 and adopt the live shim.
	runner2, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("unexpected factory call")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner2.Close() })
	if err := runner2.EnableShims("/bin/true", stateDir); err != nil {
		t.Fatalf("runner2.EnableShims: %v", err)
	}
	summary, err := runner2.Adopt(t.Context())
	if err != nil {
		t.Fatalf("runner2.Adopt: %v", err)
	}
	if len(summary.Adopted) != 1 || summary.Adopted[0] != "run-adopt" {
		t.Fatalf("Adopt summary = %+v, want Adopted=[run-adopt]", summary)
	}

	// Wait for adopted run to finish and verify store recorded the buffered output and exited cleanly.
	waitFor(t, "adopted run to finish", func() bool {
		return runner2.LiveJobCount() == 0
	})
	raw, err := client.Workbench(t.Context(), "runs.get", json.RawMessage(`{"id":"run-adopt"}`))
	if err != nil {
		t.Fatalf("runs.get: %v", err)
	}
	var got struct {
		Item struct {
			State  string `json:"state"`
			Output string `json:"output"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode runs.get: %v", err)
	}
	if got.Item.State != "exited" {
		t.Fatalf("run state = %q, want exited (raw=%s)", got.Item.State, string(raw))
	}
	if got.Item.Output != "buffered-during-restart finished-cleanly" {
		t.Fatalf("run output = %q, want %q", got.Item.Output, "buffered-during-restart finished-cleanly")
	}
}

func TestManagedRunnerAdoptReloadsPersistedCheckoutHoldForLiveProcess(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "project rules\n"})
	common := fixtureGitDir(t, root)
	dbPath := filepath.Join(t.TempDir(), "profile.sqlite")
	client := storeguard.NewClient(t, testsupport.DCStore(t), dbPath)
	enhancementCall(t, client, "repositories.put", fmt.Sprintf(`{"id":"r","request_id":"r","expected_revision":0,"name":"Repo","identity_key":%q}`, "local:"+common))
	enhancementCall(t, client, "items.put", `{"id":"t","request_id":"t","expected_revision":0,"title":"Hold fixture","repository_ids":["r"],"primary_repository_id":"r"}`)

	stateDir, err := os.MkdirTemp("", "mvhold-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	st, err := codingagent.ProcessStart(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}

	runner, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("unused")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	if err := runner.SetStateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	// Prevent reaper from killing the sleep process during this assertion.
	prevSig := signalProcessGroup
	signalProcessGroup = func(int) {}
	t.Cleanup(func() { signalProcessGroup = prevSig })

	if err := runner.saveManifest(RunManifest{
		RunID:        "run-held",
		OwnerID:      "manvi-old",
		SessionID:    "s1",
		ProcessID:    cmd.Process.Pid,
		ProcessStart: strconv.FormatInt(st, 10),
		CheckoutRoot: root,
		Held:         true,
		HeldSince:    time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	summary, err := runner.Adopt(t.Context())
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if len(summary.Held) != 1 || summary.Held[0] != "run-held" {
		t.Fatalf("Adopt summary = %+v, want Held=[run-held]", summary)
	}
	if blocked := runner.BlockedCheckouts(); len(blocked) != 1 || blocked[0].Kind != "hold" || blocked[0].RunID != "run-held" {
		t.Fatalf("BlockedCheckouts = %+v, want hold for run-held", blocked)
	}
}
