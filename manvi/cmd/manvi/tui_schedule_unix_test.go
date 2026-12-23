//go:build unix

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestScheduleSlashCommandsAndDaemonApprovalRoundTrip(t *testing.T) {
	dir, err := os.MkdirTemp("", "mvs")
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

	sockDir := filepath.Join(dir, "s")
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
