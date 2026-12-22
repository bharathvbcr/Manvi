package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	sessstore "github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestScheduleRunnerUnattendedExecutionAndIdleExitDeferral(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := sessstore.NewStore(dir)
	defer func() { _ = st.Close() }()

	executed := make(chan sessstore.Schedule, 1)
	runner, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: st,
		Exec: func(_ context.Context, sched sessstore.Schedule, _ ui.Approver) error {
			executed <- sched
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewScheduleRunner: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = runner.Close() }()

	sockDir, err := os.MkdirTemp("/tmp", "mvsched-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	if err := os.Chmod(sockDir, 0o700); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	sockPath := filepath.Join(sockDir, "serve.sock")

	srv, err := ListenSocket(ctx, SocketConfig{
		Path:      sockPath,
		IdleExit:  150 * time.Millisecond,
		Scheduler: runner,
		Options: Options{
			HardRules: true,
			Modules:   []Module{ScheduleModule{Runner: runner}},
		},
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx) }()

	// Connect client 1, create a schedule 250ms in the future (> IdleExit 150ms), then disconnect!
	conn1, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	sendReq := func(c net.Conn, id, op string, params any) Response {
		t.Helper()
		rawParams, _ := json.Marshal(params)
		req := Request{ID: id, Op: op, Params: rawParams}
		line, _ := json.Marshal(req)
		if _, err := c.Write(append(line, '\n')); err != nil {
			t.Fatalf("write %s: %v", op, err)
		}
		sc := bufio.NewScanner(c)
		if !sc.Scan() {
			t.Fatalf("read response %s: %v", op, sc.Err())
		}
		var resp Response
		if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal %s: %v", op, err)
		}
		return resp
	}

	resp := sendReq(conn1, "1", OpSessionScheduleCreate, SessionScheduleCreateParams{
		SessionID: "sess-unattended",
		Prompt:    "summarize tests",
		DelayMS:   250,
	})
	if !resp.OK {
		t.Fatalf("create schedule failed: %+v", resp.Error)
	}
	_ = conn1.Close()

	// Even with no client connected and IdleExit=150ms, the daemon must stay
	// alive and execute the schedule at 250ms.
	select {
	case sched := <-executed:
		if sched.SessionID != "sess-unattended" || sched.Prompt != "summarize tests" {
			t.Fatalf("unexpected executed schedule: %+v", sched)
		}
	case err := <-serveDone:
		t.Fatalf("daemon exited prematurely before schedule fired: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for unattended schedule execution")
	}

	// Wait briefly for store status update to completed, then daemon should idle-exit cleanly.
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not idle-exit after scheduled turn completed")
	}

	list, err := st.ListSchedules(context.Background(), sessstore.ScheduleFilter{SessionID: "sess-unattended"})
	if err != nil || len(list) != 1 || list[0].Status != sessstore.ScheduleCompleted {
		t.Fatalf("expected completed schedule in sqlite, got %+v (err=%v)", list, err)
	}
}

func TestScheduleRunnerFailClosedApprovalParkingAndResolution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := sessstore.NewStore(dir)
	defer func() { _ = st.Close() }()

	gotDecision := make(chan ui.Decision, 1)
	runner, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: st,
		Exec: func(ctx context.Context, _ sessstore.Schedule, approver ui.Approver) error {
			dec, askErr := approver.Approve(ctx, ui.Request{
				ID:        "appr-gate-1",
				Rule:      "policy.scope.outside_task",
				Severity:  "soft",
				Reason:    "write outside planned scope",
				Path:      "main.go",
				Grantable: true,
			})
			if askErr != nil {
				return askErr
			}
			gotDecision <- dec
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewScheduleRunner: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = runner.Close() }()

	created, werr := runner.Create(ctx, SessionScheduleCreateParams{
		SessionID: "sess-approval",
		Prompt:    "apply fix",
		DelayMS:   10,
	})
	if werr != nil {
		t.Fatalf("Create: %v", werr)
	}

	// Wait for the approval to be parked.
	deadline := time.Now().Add(3 * time.Second)
	var approvals []SessionApproval
	for time.Now().Before(deadline) {
		approvals = runner.ListApprovals("sess-approval")
		if len(approvals) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(approvals) != 1 {
		t.Fatalf("expected 1 parked approval, got %d", len(approvals))
	}
	if approvals[0].ApprovalID != "appr-gate-1" || approvals[0].ScheduleID != created.ID {
		t.Fatalf("unexpected parked approval: %+v", approvals[0])
	}

	// Verify it did NOT auto-approve while parked.
	select {
	case dec := <-gotDecision:
		t.Fatalf("approval must stay parked fail-closed, got premature decision %+v", dec)
	default:
	}

	// Verify SQLite reflects approval_waiting status.
	stored, err := st.GetSchedule(ctx, created.ID)
	if err != nil || stored.Status != sessstore.ScheduleApprovalWaiting {
		t.Fatalf("expected approval_waiting in sqlite, got %+v (err=%v)", stored, err)
	}

	// Operator attaches and denies the approval.
	res, derr := runner.DecideApproval(SessionApprovalsDecideParams{
		ApprovalID: "appr-gate-1",
		Allow:      false,
		Reason:     "not now",
	})
	if derr != nil || !res.Decided || res.Allow {
		t.Fatalf("DecideApproval: res=%+v err=%v", res, derr)
	}

	select {
	case dec := <-gotDecision:
		if dec.Allow || dec.Reason != "not now" {
			t.Fatalf("unexpected decision delivered to turn: %+v", dec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for decision delivery")
	}
}
