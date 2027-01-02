package serve

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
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

	sockPath := filepath.Join(socketTestDir(t), "serve.sock")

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
	conn1, err := (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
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

func installFailTerminalStatusTrigger(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "sessions.sqlite")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		CREATE TRIGGER fail_terminal_status_update
		BEFORE UPDATE ON schedules
		WHEN NEW.status IN ('completed', 'failed')
		BEGIN
			SELECT RAISE(ABORT, 'simulated disk full');
		END;
	`)
	if err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	return db
}

func TestScheduleRunnerFailedTerminalStatusLogsReconcilesAndAllowsIdleExit(t *testing.T) {
	t.Parallel()

	t.Run("reconciles_completed_and_preserves_pending_active_count", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st := sessstore.NewStore(dir)
		defer func() { _ = st.Close() }()

		var logBuf syncBuffer
		executed := make(chan string, 1)
		runner, err := NewScheduleRunner(ScheduleRunnerConfig{
			Store: st,
			Log:   &logBuf,
			Exec: func(_ context.Context, sched sessstore.Schedule, _ ui.Approver) error {
				executed <- sched.ID
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewScheduleRunner: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		created, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-reconcile",
			Prompt:    "finish turn",
			DelayMS:   10,
		})
		if werr != nil {
			t.Fatalf("Create: %v", werr)
		}
		db := installFailTerminalStatusTrigger(t, dir)

		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = runner.Close() }()

		select {
		case id := <-executed:
			if id != created.ID {
				t.Fatalf("executed %q, want %q", id, created.ID)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for schedule execution")
		}
		runner.runWG.Wait()

		logs := logBuf.String()
		if !strings.Contains(logs, created.ID) || !strings.Contains(logs, string(sessstore.ScheduleCompleted)) || !strings.Contains(logs, "simulated disk full") {
			t.Fatalf("expected failed status update log with schedule ID, target status, and error; got:\n%s", logs)
		}

		// SQLite still shows running while unwritable, yet ActiveCount must be 0.
		stored, err := st.GetSchedule(ctx, created.ID)
		if err != nil {
			t.Fatalf("GetSchedule: %v", err)
		}
		if stored.Status != sessstore.ScheduleRunning {
			t.Fatalf("expected stale running row while trigger active, got %q", stored.Status)
		}
		if got := runner.ActiveCount(ctx); got != 0 {
			t.Fatalf("ActiveCount while finished schedule queued for reconciliation = %d, want 0", got)
		}

		// A genuinely pending future schedule must still keep ActiveCount > 0.
		future, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-future",
			Prompt:    "later",
			DelayMS:   60_000,
		})
		if werr != nil {
			t.Fatalf("Create future: %v", werr)
		}
		if got := runner.ActiveCount(ctx); got != 1 {
			t.Fatalf("ActiveCount with 1 genuinely pending schedule = %d, want 1", got)
		}
		if _, werr := runner.Cancel(ctx, future.ID); werr != nil {
			t.Fatalf("Cancel future: %v", werr)
		}

		// Restore writability and wait for reconciliation on scheduler loop ticks.
		if _, err := db.Exec(`DROP TRIGGER fail_terminal_status_update`); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}

		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			stored, err = st.GetSchedule(ctx, created.ID)
			if err == nil && stored.Status == sessstore.ScheduleCompleted {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("schedule %s was not reconciled to completed; last status=%q (err=%v)", created.ID, stored.Status, err)
	})

	t.Run("reconciles_failed_status_when_writable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st := sessstore.NewStore(dir)
		defer func() { _ = st.Close() }()

		var logBuf syncBuffer
		executed := make(chan string, 1)
		runner, err := NewScheduleRunner(ScheduleRunnerConfig{
			Store: st,
			Log:   &logBuf,
			Exec: func(_ context.Context, sched sessstore.Schedule, _ ui.Approver) error {
				executed <- sched.ID
				return errors.New("turn boom")
			},
		})
		if err != nil {
			t.Fatalf("NewScheduleRunner: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		created, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-reconcile-fail",
			Prompt:    "fail turn",
			DelayMS:   10,
		})
		if werr != nil {
			t.Fatalf("Create: %v", werr)
		}
		db := installFailTerminalStatusTrigger(t, dir)

		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = runner.Close() }()

		select {
		case <-executed:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for schedule execution")
		}
		runner.runWG.Wait()

		logs := logBuf.String()
		if !strings.Contains(logs, created.ID) || !strings.Contains(logs, string(sessstore.ScheduleFailed)) || !strings.Contains(logs, "simulated disk full") {
			t.Fatalf("expected failed status update log with schedule ID, failed status, and error; got:\n%s", logs)
		}
		if got := runner.ActiveCount(ctx); got != 0 {
			t.Fatalf("ActiveCount = %d, want 0", got)
		}

		if _, err := db.Exec(`DROP TRIGGER fail_terminal_status_update`); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}

		deadline := time.Now().Add(4 * time.Second)
		var stored sessstore.Schedule
		for time.Now().Before(deadline) {
			stored, err = st.GetSchedule(ctx, created.ID)
			if err == nil && stored.Status == sessstore.ScheduleFailed {
				if stored.LastError != "turn boom" {
					t.Fatalf("reconciled LastError = %q, want %q", stored.LastError, "turn boom")
				}
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("schedule %s was not reconciled to failed; last status=%q (err=%v)", created.ID, stored.Status, err)
	})

	t.Run("idle_exit_not_blocked_when_terminal_update_fails", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st := sessstore.NewStore(dir)
		defer func() { _ = st.Close() }()

		var logBuf syncBuffer
		executed := make(chan string, 1)
		runner, err := NewScheduleRunner(ScheduleRunnerConfig{
			Store: st,
			Log:   &logBuf,
			Exec: func(_ context.Context, sched sessstore.Schedule, _ ui.Approver) error {
				executed <- sched.ID
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewScheduleRunner: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		created, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-idle-unwritable",
			Prompt:    "finish turn",
			DelayMS:   10,
		})
		if werr != nil {
			t.Fatalf("Create: %v", werr)
		}
		_ = installFailTerminalStatusTrigger(t, dir)

		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = runner.Close() }()

		sockPath := filepath.Join(socketTestDir(t), "serve.sock")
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

		select {
		case id := <-executed:
			if id != created.ID {
				t.Fatalf("executed %q, want %q", id, created.ID)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for schedule execution")
		}

		select {
		case err := <-serveDone:
			if err != nil {
				t.Fatalf("Serve returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("daemon did not idle-exit after scheduled turn finished with failed terminal status write")
		}

		logs := logBuf.String()
		if !strings.Contains(logs, created.ID) || !strings.Contains(logs, string(sessstore.ScheduleCompleted)) || !strings.Contains(logs, "simulated disk full") {
			t.Fatalf("expected failed status update log with schedule ID, target status, and error; got:\n%s", logs)
		}
		if !strings.Contains(logs, "attempt 4/4") {
			t.Fatalf("expected bounded immediate retries before reconciliation; got:\n%s", logs)
		}
	})

	t.Run("retries_transient_failure_before_queuing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st := sessstore.NewStore(dir)
		defer func() { _ = st.Close() }()

		var logBuf syncBuffer
		executed := make(chan string, 1)
		runner, err := NewScheduleRunner(ScheduleRunnerConfig{
			Store: st,
			Log:   &logBuf,
			Exec: func(_ context.Context, sched sessstore.Schedule, _ ui.Approver) error {
				executed <- sched.ID
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewScheduleRunner: %v", err)
		}

		attempts := 0
		runner.updateStatusFn = func(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr, approvalID string) (sessstore.Schedule, error) {
			if status == sessstore.ScheduleCompleted {
				attempts++
				if attempts <= 2 {
					return sessstore.Schedule{}, errors.New("SQLITE_BUSY")
				}
			}
			return st.UpdateScheduleStatus(ctx, id, status, lastErr, approvalID)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		created, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-transient",
			Prompt:    "finish turn",
			DelayMS:   10,
		})
		if werr != nil {
			t.Fatalf("Create: %v", werr)
		}
		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = runner.Close() }()

		select {
		case <-executed:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for schedule execution")
		}
		runner.runWG.Wait()

		stored, err := st.GetSchedule(ctx, created.ID)
		if err != nil {
			t.Fatalf("GetSchedule: %v", err)
		}
		if stored.Status != sessstore.ScheduleCompleted {
			t.Fatalf("status = %q, want completed after transient retry", stored.Status)
		}
		if attempts != 3 {
			t.Fatalf("completed update attempts = %d, want 3", attempts)
		}
		if runner.hasPendingStatusUpdates() {
			t.Fatalf("expected empty reconciliation queue after immediate retry succeeded")
		}
		logs := logBuf.String()
		if !strings.Contains(logs, created.ID) || !strings.Contains(logs, string(sessstore.ScheduleCompleted)) || !strings.Contains(logs, "SQLITE_BUSY") {
			t.Fatalf("expected transient failure to be logged; got:\n%s", logs)
		}
	})

	t.Run("logs_park_approval_status_update_errors", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st := sessstore.NewStore(dir)
		defer func() { _ = st.Close() }()

		var logBuf syncBuffer
		runner, err := NewScheduleRunner(ScheduleRunnerConfig{
			Store: st,
			Log:   &logBuf,
			Exec: func(ctx context.Context, _ sessstore.Schedule, approver ui.Approver) error {
				_, askErr := approver.Approve(ctx, ui.Request{
					ID:     "appr-log-err",
					Rule:   "command.shell",
					Reason: "test",
				})
				return askErr
			},
		})
		if err != nil {
			t.Fatalf("NewScheduleRunner: %v", err)
		}
		runner.updateStatusFn = func(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr, approvalID string) (sessstore.Schedule, error) {
			if status == sessstore.ScheduleApprovalWaiting || status == sessstore.ScheduleRunning {
				return sessstore.Schedule{}, errors.New("approval status write failed")
			}
			return st.UpdateScheduleStatus(ctx, id, status, lastErr, approvalID)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		created, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-appr-log",
			Prompt:    "run",
			DelayMS:   10,
		})
		if werr != nil {
			t.Fatalf("Create: %v", werr)
		}
		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = runner.Close() }()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if len(runner.ListApprovals("sess-appr-log")) == 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, derr := runner.DecideApproval(SessionApprovalsDecideParams{
			ApprovalID: "appr-log-err",
			Allow:      true,
		}); derr != nil {
			t.Fatalf("DecideApproval: %v", derr)
		}
		runner.runWG.Wait()

		logs := logBuf.String()
		if !strings.Contains(logs, created.ID) || !strings.Contains(logs, string(sessstore.ScheduleApprovalWaiting)) || !strings.Contains(logs, string(sessstore.ScheduleRunning)) || !strings.Contains(logs, "approval status write failed") {
			t.Fatalf("expected approval_waiting and running status write errors to be logged; got:\n%s", logs)
		}
	})
}

func TestScheduleRunnerParkedQuestionsPreserveChoicesAndMultiSelect(t *testing.T) {
	t.Parallel()

	type wireApproval struct {
		ApprovalID  string   `json:"approval_id"`
		Choices     []string `json:"choices"`
		MultiSelect bool     `json:"multi_select"`
	}

	waitForParked := func(t *testing.T, runner *ScheduleRunner, sessionID string) SessionApproval {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			approvals := runner.ListApprovals(sessionID)
			if len(approvals) == 1 {
				return approvals[0]
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for parked approval for session %q", sessionID)
		return SessionApproval{}
	}

	t.Run("single-select and multi-select preserve choices and multi_select", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st := sessstore.NewStore(dir)
		defer func() { _ = st.Close() }()

		type askResult struct {
			answers []devcouncil.QuestionAnswer
			err     error
		}
		results := make(chan askResult, 1)
		runner, err := NewScheduleRunner(ScheduleRunnerConfig{
			Store: st,
			Exec: func(ctx context.Context, _ sessstore.Schedule, approver ui.Approver) error {
				asker := devcouncil.ApproverAsker{Approver: approver}
				answers, askErr := asker.AskQuestions(ctx, []devcouncil.Question{
					{
						Question:      "Pick target environment",
						Options:       []string{"staging", "production"},
						IsMultiSelect: false,
					},
					{
						Question:      "Pick checks to run",
						Options:       []string{"lint", "test", "bench"},
						IsMultiSelect: true,
					},
				})
				results <- askResult{answers: answers, err: askErr}
				return askErr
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

		if _, werr := runner.Create(ctx, SessionScheduleCreateParams{
			SessionID: "sess-questions",
			Prompt:    "clarify deploy plan",
			DelayMS:   10,
		}); werr != nil {
			t.Fatalf("Create: %v", werr)
		}

		// Question 1: single-select.
		first := waitForParked(t, runner, "sess-questions")
		rawFirst, err := json.Marshal(first)
		if err != nil {
			t.Fatalf("marshal first approval: %v", err)
		}
		var wireFirst wireApproval
		if err := json.Unmarshal(rawFirst, &wireFirst); err != nil {
			t.Fatalf("unmarshal first approval: %v", err)
		}
		if !slices.Equal(wireFirst.Choices, []string{"staging", "production"}) {
			t.Fatalf("first parked question choices = %v, want [staging production]", wireFirst.Choices)
		}
		if wireFirst.MultiSelect {
			t.Fatalf("first parked question multi_select = true, want false")
		}
		// Mutating a returned Choices slice must not affect subsequent ListApprovals readers.
		first.Choices[0] = "mutated"
		relisted := runner.ListApprovals("sess-questions")
		if len(relisted) != 1 || !slices.Equal(relisted[0].Choices, []string{"staging", "production"}) {
			t.Fatalf("relisted Choices = %v, want [staging production]", relisted)
		}
		if _, derr := runner.DecideApproval(SessionApprovalsDecideParams{
			ApprovalID: first.ApprovalID,
			Allow:      true,
			Chosen:     []string{"staging"},
		}); derr != nil {
			t.Fatalf("DecideApproval first: %v", derr)
		}

		// Question 2: multi-select.
		var second SessionApproval
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			approvals := runner.ListApprovals("sess-questions")
			if len(approvals) == 1 && approvals[0].ApprovalID != first.ApprovalID {
				second = approvals[0]
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if second.ApprovalID == "" {
			t.Fatal("timed out waiting for second parked question")
		}
		rawSecond, err := json.Marshal(second)
		if err != nil {
			t.Fatalf("marshal second approval: %v", err)
		}
		var wireSecond wireApproval
		if err := json.Unmarshal(rawSecond, &wireSecond); err != nil {
			t.Fatalf("unmarshal second approval: %v", err)
		}
		if !slices.Equal(wireSecond.Choices, []string{"lint", "test", "bench"}) {
			t.Fatalf("second parked question choices = %v, want [lint test bench]", wireSecond.Choices)
		}
		if !wireSecond.MultiSelect {
			t.Fatalf("second parked question multi_select = false, want true")
		}
		if _, derr := runner.DecideApproval(SessionApprovalsDecideParams{
			ApprovalID: second.ApprovalID,
			Allow:      true,
			Chosen:     []string{"lint", "bench"},
		}); derr != nil {
			t.Fatalf("DecideApproval second: %v", derr)
		}

		select {
		case res := <-results:
			if res.err != nil {
				t.Fatalf("AskQuestions failed: %v", res.err)
			}
			if len(res.answers) != 2 {
				t.Fatalf("len(answers) = %d, want 2", len(res.answers))
			}
			if !slices.Equal(res.answers[0].Selected, []string{"staging"}) {
				t.Fatalf("answer[0].Selected = %v, want [staging]", res.answers[0].Selected)
			}
			if !slices.Equal(res.answers[1].Selected, []string{"lint", "bench"}) {
				t.Fatalf("answer[1].Selected = %v, want [lint bench]", res.answers[1].Selected)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for AskQuestions result")
		}
	})

	t.Run("fail-closed on denial and empty allow decision", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			decide SessionApprovalsDecideParams
		}{
			{
				name: "explicit denial",
				decide: SessionApprovalsDecideParams{
					Allow:  false,
					Reason: "operator declined",
				},
			},
			{
				name: "allow without chosen or write_in",
				decide: SessionApprovalsDecideParams{
					Allow:  true,
					Reason: "allow/deny fallback",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				st := sessstore.NewStore(dir)
				defer func() { _ = st.Close() }()

				errCh := make(chan error, 1)
				runner, err := NewScheduleRunner(ScheduleRunnerConfig{
					Store: st,
					Exec: func(ctx context.Context, _ sessstore.Schedule, approver ui.Approver) error {
						asker := devcouncil.ApproverAsker{Approver: approver}
						_, askErr := asker.AskQuestions(ctx, []devcouncil.Question{
							{
								Question: "Proceed with migration?",
								Options:  []string{"yes", "no"},
							},
						})
						errCh <- askErr
						return askErr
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

				if _, werr := runner.Create(ctx, SessionScheduleCreateParams{
					SessionID: "sess-decline",
					Prompt:    "ask migration question",
					DelayMS:   10,
				}); werr != nil {
					t.Fatalf("Create: %v", werr)
				}

				parked := waitForParked(t, runner, "sess-decline")
				dec := tc.decide
				dec.ApprovalID = parked.ApprovalID
				if _, derr := runner.DecideApproval(dec); derr != nil {
					t.Fatalf("DecideApproval: %v", derr)
				}

				select {
				case askErr := <-errCh:
					if !errors.Is(askErr, devcouncil.ErrQuestionDeclined) {
						t.Fatalf("AskQuestions err = %v, want ErrQuestionDeclined", askErr)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for AskQuestions error")
				}
			})
		}
	})
}
