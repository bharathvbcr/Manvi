package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"slices"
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
