package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

func TestParseTUIArgsContinue(t *testing.T) {
	t.Run("short flag -c", func(t *testing.T) {
		opts, err := parseTUIArgs([]string{"-c"})
		if err != nil {
			t.Fatalf("parseTUIArgs(-c): %v", err)
		}
		if !opts.continueLast {
			t.Fatalf("expected continueLast=true for -c")
		}
	})

	t.Run("long flag --continue", func(t *testing.T) {
		opts, err := parseTUIArgs([]string{"--continue", "-p", "check status"})
		if err != nil {
			t.Fatalf("parseTUIArgs(--continue): %v", err)
		}
		if !opts.continueLast || opts.prompt != "check status" {
			t.Fatalf("got %+v, want continueLast=true prompt='check status'", opts)
		}
	})

	t.Run("mutually exclusive with --resume", func(t *testing.T) {
		if _, err := parseTUIArgs([]string{"-c", "--resume", "abc"}); err == nil {
			t.Fatalf("expected error when combining -c and --resume")
		}
		if _, err := parseTUIArgs([]string{"--resume", "abc", "--continue"}); err == nil {
			t.Fatalf("expected error when combining --resume and --continue")
		}
	})
}

func TestParseScheduleWhen(t *testing.T) {
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)

	t.Run("relative duration", func(t *testing.T) {
		got, err := parseScheduleWhen("15m", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(15m): %v", err)
		}
		want := now.Add(15 * time.Minute)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("rfc3339 future", func(t *testing.T) {
		got, err := parseScheduleWhen("2026-06-15T16:30:00Z", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(rfc3339): %v", err)
		}
		want := time.Date(2026, 6, 15, 16, 30, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("clock HH:MM later today", func(t *testing.T) {
		got, err := parseScheduleWhen("15:45", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(15:45): %v", err)
		}
		want := time.Date(2026, 6, 15, 15, 45, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("clock HH:MM already passed rolls to tomorrow", func(t *testing.T) {
		got, err := parseScheduleWhen("13:15", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(13:15): %v", err)
		}
		want := time.Date(2026, 6, 16, 13, 15, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("rejects invalid or past inputs", func(t *testing.T) {
		for _, bad := range []string{"", "0s", "-5m", "2026-06-15T13:00:00Z", "not-a-time"} {
			if _, err := parseScheduleWhen(bad, now); err == nil {
				t.Errorf("expected error for %q", bad)
			}
		}
	})
}

func TestScheduleSlashCommandsAndDaemonApprovalRoundTrip(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("socket-served mode needs peer credentials, which only darwin and linux provide")
	}
	dir, err := os.MkdirTemp("/tmp", "mvsched-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	storeDir := filepath.Join(dir, "sessions")
	store := session.NewStore(storeDir)
	t.Cleanup(func() { _ = store.Close() })

	// Seed a saved session so scheduling has a durable target.
	sessID, err := session.NewID()
	if err != nil {
		t.Fatalf("session.NewID: %v", err)
	}
	sessLog := newSessionLog()
	if _, err := sessLog.Append(session.TurnStart, map[string]string{"prompt": "seed"}); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	if _, err := store.Save(sessID, sessLog); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	approvalDecided := make(chan ui.Decision, 1)
	schedRunner, err := serve.NewScheduleRunner(serve.ScheduleRunnerConfig{
		Store: store,
		Exec: func(ctx context.Context, sched session.Schedule, approver ui.Approver) error {
			dec, err := approver.Approve(ctx, ui.Request{
				Rule:      "command.shell",
				Subject:   "command",
				Path:      "rm -rf build/",
				Reason:    "shell execution",
				Grantable: true,
			})
			if err != nil {
				return err
			}
			approvalDecided <- dec
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewScheduleRunner: %v", err)
	}

	sockDir := filepath.Join(dir, "sock")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(sockDir, "serve.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:      sockPath,
		IdleExit:  10 * time.Second,
		Scheduler: schedRunner,
		Options: serve.Options{
			Modules: []serve.Module{
				serve.ScheduleModule{Runner: schedRunner},
			},
		},
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}

	if err := schedRunner.Start(ctx); err != nil {
		t.Fatalf("schedRunner.Start: %v", err)
	}
	t.Cleanup(func() { _ = schedRunner.Close() })

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()

	// Wait for the unix socket to accept connections.
	client := &daemonClient{socketPath: sockPath}
	var readyErr error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, readyErr = client.ListSchedules(ctx, serve.SessionScheduleListParams{}); readyErr == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if readyErr != nil {
		t.Fatalf("daemon not ready: %v", readyErr)
	}

	host := &harnessHost{
		store:         store,
		storeDir:      storeDir,
		daemon:        client,
		noDaemonSpawn: true,
		sessions: map[string]*tuiSession{
			"S1": {storeID: sessID, log: sessLog},
		},
	}

	// 1. /schedule 10m summarize test failures
	var out bytes.Buffer
	if _, err := handleScheduleSlashCommand(ctx, commandEnv{host: host, sessionID: "S1", out: &out}, []string{"10m", "summarize", "test", "failures"}); err != nil {
		t.Fatalf("/schedule create: %v", err)
	}
	if !strings.Contains(out.String(), "registered with manvi serve daemon") {
		t.Fatalf("expected daemon registration confirmation, got %q", out.String())
	}

	// 2. /schedule list
	out.Reset()
	if _, err := handleScheduleSlashCommand(ctx, commandEnv{host: host, sessionID: "S1", out: &out}, []string{"list"}); err != nil {
		t.Fatalf("/schedule list: %v", err)
	}
	if !strings.Contains(out.String(), "summarize test failures") {
		t.Fatalf("expected prompt in /schedule list output, got %q", out.String())
	}

	// 3. /schedule cancel <id>
	listed, err := client.ListSchedules(ctx, serve.SessionScheduleListParams{
		SessionID: sessID,
		Status:    string(session.SchedulePending),
	})
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListSchedules: len=%d err=%v", len(listed), err)
	}
	out.Reset()
	if _, err := handleScheduleSlashCommand(ctx, commandEnv{host: host, sessionID: "S1", out: &out}, []string{"cancel", listed[0].ID[:8]}); err != nil {
		t.Fatalf("/schedule cancel: %v", err)
	}
	if !strings.Contains(strings.ToLower(out.String()), "cancelled") {
		t.Fatalf("expected cancel confirmation, got %q", out.String())
	}

	// 4. Schedule an immediate wake-up that parks on a gated approval, then decide it via daemonClient.
	_, err = client.CreateSchedule(ctx, serve.SessionScheduleCreateParams{
		SessionID: sessID,
		Prompt:    "clean build artifacts",
		RunAt:     time.Now().UTC().Add(20 * time.Millisecond).Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("CreateSchedule immediate: %v", err)
	}

	var approvalID string
	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) {
		approvals, err := client.ListApprovals(ctx, sessID)
		if err == nil && len(approvals) > 0 {
			approvalID = approvals[0].ApprovalID
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatalf("timed out waiting for parked approval in daemon")
	}

	if _, err := client.DecideApproval(ctx, serve.SessionApprovalsDecideParams{
		ApprovalID: approvalID,
		Allow:      true,
		Reason:     "approved in test",
	}); err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}

	select {
	case dec := <-approvalDecided:
		if !dec.Allow || dec.Reason != "approved in test" {
			t.Fatalf("unexpected approval decision: %+v", dec)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for parked turn to receive decision")
	}

	cancel()
	<-errCh
}

func TestSyncDaemonOnceForwardsQuestionChoicesAndMultiSelect(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("socket-served mode needs peer credentials, which only darwin and linux provide")
	}
	dir, err := os.MkdirTemp("/tmp", "mvschedq-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	storeDir := filepath.Join(dir, "sessions")
	store := session.NewStore(storeDir)
	t.Cleanup(func() { _ = store.Close() })

	sessID, err := session.NewID()
	if err != nil {
		t.Fatalf("session.NewID: %v", err)
	}
	sessLog := newSessionLog()
	if _, err := sessLog.Append(session.TurnStart, map[string]string{"prompt": "seed"}); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	if _, err := store.Save(sessID, sessLog); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	type askOutcome struct {
		answers []devcouncil.QuestionAnswer
		err     error
	}
	outcomeCh := make(chan askOutcome, 4)
	schedRunner, err := serve.NewScheduleRunner(serve.ScheduleRunnerConfig{
		Store: store,
		Exec: func(ctx context.Context, sched session.Schedule, approver ui.Approver) error {
			asker := devcouncil.ApproverAsker{Approver: approver}
			var qs []devcouncil.Question
			switch sched.Prompt {
			case "ask-both":
				qs = []devcouncil.Question{
					{
						Question:      "Choose release channel",
						Options:       []string{"canary", "stable"},
						IsMultiSelect: false,
					},
					{
						Question:      "Choose verification suites",
						Options:       []string{"unit", "integration", "fuzz"},
						IsMultiSelect: true,
					},
				}
			case "ask-deny":
				qs = []devcouncil.Question{
					{
						Question: "Deploy now?",
						Options:  []string{"yes", "no"},
					},
				}
			}
			answers, askErr := asker.AskQuestions(ctx, qs)
			outcomeCh <- askOutcome{answers: answers, err: askErr}
			return askErr
		},
	})
	if err != nil {
		t.Fatalf("NewScheduleRunner: %v", err)
	}

	sockDir := filepath.Join(dir, "sock")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(sockDir, "serve.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:      sockPath,
		IdleExit:  10 * time.Second,
		Scheduler: schedRunner,
		Options: serve.Options{
			Modules: []serve.Module{
				serve.ScheduleModule{Runner: schedRunner},
			},
		},
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	if err := schedRunner.Start(ctx); err != nil {
		t.Fatalf("schedRunner.Start: %v", err)
	}
	t.Cleanup(func() { _ = schedRunner.Close() })

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()

	client := &daemonClient{socketPath: sockPath}
	deadline := time.Now().Add(3 * time.Second)
	var readyErr error
	for time.Now().Before(deadline) {
		if _, readyErr = client.ListSchedules(ctx, serve.SessionScheduleListParams{}); readyErr == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if readyErr != nil {
		t.Fatalf("daemon not ready: %v", readyErr)
	}

	approvalActions := make(chan tui.ActionApprovalRequest, 8)
	host := &harnessHost{
		store:         store,
		storeDir:      storeDir,
		daemon:        client,
		noDaemonSpawn: true,
		sessions: map[string]*tuiSession{
			"S1": {id: "S1", storeID: sessID, log: sessLog},
		},
		daemonPost: func(a tui.Action) {
			if req, ok := a.(tui.ActionApprovalRequest); ok {
				approvalActions <- req
			}
		},
	}

	waitForCard := func(t *testing.T) tui.ActionApprovalRequest {
		t.Helper()
		waitDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(waitDeadline) {
			host.syncDaemonOnce(ctx)
			select {
			case act := <-approvalActions:
				return act
			default:
				time.Sleep(20 * time.Millisecond)
			}
		}
		t.Fatal("timed out waiting for syncDaemonOnce to emit ActionApprovalRequest")
		return tui.ActionApprovalRequest{}
	}

	// 1. Single-select and multi-select questions flow through syncDaemonOnce to ApprovalCard and back to AskQuestions.
	if _, err := client.CreateSchedule(ctx, serve.SessionScheduleCreateParams{
		SessionID: sessID,
		Prompt:    "ask-both",
		RunAt:     time.Now().UTC().Add(15 * time.Millisecond).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("CreateSchedule ask-both: %v", err)
	}

	q1 := waitForCard(t)
	if !q1.Request.IsQuestion() {
		t.Fatalf("first synced request IsQuestion() = false, want true (choices=%v)", q1.Request.Choices)
	}
	if !slices.Equal(q1.Request.Choices, []string{"canary", "stable"}) {
		t.Fatalf("first synced Choices = %v, want [canary stable]", q1.Request.Choices)
	}
	if q1.Request.MultiSelect {
		t.Fatalf("first synced MultiSelect = true, want false")
	}
	// Dispatch into a real tui.App to verify the card opens in question mode.
	app := tui.NewApp(tui.Dark(), nil)
	app.Dispatch(tui.ActionSessionAdded{ID: "S1", Title: "S1"})
	app.Dispatch(q1)
	if card := app.Current().Approval(); card == nil {
		t.Fatal("expected ApprovalCard to open for first synced question")
	}
	q1.Reply <- ui.Decision{Allow: true, Chosen: []string{"stable"}}

	q2 := waitForCard(t)
	if !q2.Request.IsQuestion() {
		t.Fatalf("second synced request IsQuestion() = false, want true (choices=%v)", q2.Request.Choices)
	}
	if !slices.Equal(q2.Request.Choices, []string{"unit", "integration", "fuzz"}) {
		t.Fatalf("second synced Choices = %v, want [unit integration fuzz]", q2.Request.Choices)
	}
	if !q2.Request.MultiSelect {
		t.Fatalf("second synced MultiSelect = false, want true")
	}
	q2.Reply <- ui.Decision{Allow: true, Chosen: []string{"unit", "fuzz"}}

	select {
	case out := <-outcomeCh:
		if out.err != nil {
			t.Fatalf("AskQuestions ask-both failed: %v", out.err)
		}
		if len(out.answers) != 2 {
			t.Fatalf("len(answers) = %d, want 2", len(out.answers))
		}
		if !slices.Equal(out.answers[0].Selected, []string{"stable"}) {
			t.Fatalf("answer[0].Selected = %v, want [stable]", out.answers[0].Selected)
		}
		if !slices.Equal(out.answers[1].Selected, []string{"unit", "fuzz"}) {
			t.Fatalf("answer[1].Selected = %v, want [unit fuzz]", out.answers[1].Selected)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ask-both outcome")
	}

	// 2. Denied parked question stays fail-closed and returns ErrQuestionDeclined.
	if _, err := client.CreateSchedule(ctx, serve.SessionScheduleCreateParams{
		SessionID: sessID,
		Prompt:    "ask-deny",
		RunAt:     time.Now().UTC().Add(15 * time.Millisecond).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("CreateSchedule ask-deny: %v", err)
	}

	qDeny := waitForCard(t)
	if !qDeny.Request.IsQuestion() || !slices.Equal(qDeny.Request.Choices, []string{"yes", "no"}) {
		t.Fatalf("deny synced request = %+v, want question with [yes no]", qDeny.Request)
	}
	qDeny.Reply <- ui.Decision{Allow: false, Reason: "declined in TUI"}

	select {
	case out := <-outcomeCh:
		if !errors.Is(out.err, devcouncil.ErrQuestionDeclined) {
			t.Fatalf("AskQuestions ask-deny err = %v, want ErrQuestionDeclined", out.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ask-deny outcome")
	}

	cancel()
	<-errCh
}
