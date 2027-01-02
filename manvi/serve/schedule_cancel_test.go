package serve

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	sessstore "github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestCancelWhileAnApprovalIsParkedStaysCancelled(t *testing.T) {
	st := sessstore.NewStore(t.TempDir())
	defer func() { _ = st.Close() }()
	r, err := NewScheduleRunner(ScheduleRunnerConfig{Store: st, Exec: func(ctx context.Context, _ sessstore.Schedule, a ui.Approver) error {
		if _, err := a.Approve(ctx, ui.Request{Rule: "command.shell"}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	sc, e := r.Create(t.Context(), SessionScheduleCreateParams{SessionID: "s", DelayMS: 1})
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; len(r.ListApprovals("")) == 0; i++ {
		if i > 300 {
			t.Fatal("never parked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	res, e := r.Cancel(t.Context(), sc.ID)
	if e != nil || !res.Cancelled {
		t.Fatalf("cancel: %+v %v", res, e)
	}
	r.runWG.Wait()
	got, err := st.GetSchedule(t.Context(), sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != sessstore.ScheduleCancelled {
		t.Errorf("cancel answered cancelled=true, stored status = %q (%s)", got.Status, got.LastError)
	}
	_ = r.Close()
}

type approveOutcome struct {
	dec    ui.Decision
	err    error
	ctxErr error
}

func TestCancelWhileApprovalParkedCancelsContextAndReturnsError(t *testing.T) {
	t.Parallel()
	st := sessstore.NewStore(t.TempDir())
	defer func() { _ = st.Close() }()

	outcomeCh := make(chan approveOutcome, 1)
	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: st,
		Exec: func(ctx context.Context, _ sessstore.Schedule, a ui.Approver) error {
			dec, approveErr := a.Approve(ctx, ui.Request{Rule: "command.shell"})
			outcomeCh <- approveOutcome{
				dec:    dec,
				err:    approveErr,
				ctxErr: ctx.Err(),
			}
			return approveErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var statusMu sync.Mutex
	var statusWrites []sessstore.ScheduleStatus
	r.updateStatusFn = func(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr, approvalID string) (sessstore.Schedule, error) {
		statusMu.Lock()
		statusWrites = append(statusWrites, status)
		statusMu.Unlock()
		return st.UpdateScheduleStatus(ctx, id, status, lastErr, approvalID)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	sc, e := r.Create(t.Context(), SessionScheduleCreateParams{SessionID: "s-cancel-ctx", DelayMS: 1})
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; len(r.ListApprovals("s-cancel-ctx")) == 0; i++ {
		if i > 300 {
			t.Fatal("never parked")
		}
		time.Sleep(10 * time.Millisecond)
	}

	res, e := r.Cancel(t.Context(), sc.ID)
	if e != nil || !res.Cancelled {
		t.Fatalf("cancel: %+v %v", res, e)
	}

	select {
	case out := <-outcomeCh:
		if out.dec.Allow {
			t.Errorf("expected fail-closed denial, got Allow=true")
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Errorf("Approve error = %v, want context.Canceled", out.err)
		}
		if !errors.Is(out.ctxErr, context.Canceled) {
			t.Errorf("ctx.Err() when Approve returned = %v, want context.Canceled", out.ctxErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Approve to return")
	}

	r.runWG.Wait()
	got, err := st.GetSchedule(t.Context(), sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != sessstore.ScheduleCancelled {
		t.Errorf("stored status = %q, want cancelled", got.Status)
	}
	statusMu.Lock()
	defer statusMu.Unlock()
	for _, stWrite := range statusWrites {
		if stWrite == sessstore.ScheduleRunning {
			t.Errorf("unexpected redundant UpdateScheduleStatus(%q) after Cancel while parked; writes=%v", stWrite, statusWrites)
		}
	}
}

func TestStopAllAndCloseCancelContextBeforeWakingApproval(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"stop_all", "close"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			st := sessstore.NewStore(t.TempDir())
			defer func() { _ = st.Close() }()

			outcomeCh := make(chan approveOutcome, 1)
			r, err := NewScheduleRunner(ScheduleRunnerConfig{
				Store: st,
				Exec: func(ctx context.Context, _ sessstore.Schedule, a ui.Approver) error {
					dec, approveErr := a.Approve(ctx, ui.Request{Rule: "command.shell"})
					outcomeCh <- approveOutcome{
						dec:    dec,
						err:    approveErr,
						ctxErr: ctx.Err(),
					}
					return approveErr
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			var statusMu sync.Mutex
			var statusWrites []sessstore.ScheduleStatus
			r.updateStatusFn = func(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr, approvalID string) (sessstore.Schedule, error) {
				statusMu.Lock()
				statusWrites = append(statusWrites, status)
				statusMu.Unlock()
				return st.UpdateScheduleStatus(ctx, id, status, lastErr, approvalID)
			}
			if err := r.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()

			if _, e := r.Create(t.Context(), SessionScheduleCreateParams{SessionID: "s-" + mode, DelayMS: 1}); e != nil {
				t.Fatal(e)
			}
			for i := 0; len(r.ListApprovals("s-"+mode)) == 0; i++ {
				if i > 300 {
					t.Fatal("never parked")
				}
				time.Sleep(10 * time.Millisecond)
			}

			if mode == "stop_all" {
				stopped, pending := r.StopAll(t.Context(), 2*time.Second)
				if len(stopped) != 1 || len(pending) != 0 {
					t.Fatalf("StopAll = (%v, %v), want 1 stopped, 0 pending", stopped, pending)
				}
			} else {
				if err := r.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}

			select {
			case out := <-outcomeCh:
				if out.dec.Allow {
					t.Errorf("expected fail-closed denial, got Allow=true")
				}
				if !errors.Is(out.err, context.Canceled) {
					t.Errorf("Approve error = %v, want context.Canceled", out.err)
				}
				if !errors.Is(out.ctxErr, context.Canceled) {
					t.Errorf("ctx.Err() when Approve returned = %v, want context.Canceled", out.ctxErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Approve to return")
			}
			r.runWG.Wait()
			statusMu.Lock()
			defer statusMu.Unlock()
			for _, stWrite := range statusWrites {
				if stWrite == sessstore.ScheduleRunning {
					t.Errorf("unexpected redundant UpdateScheduleStatus(%q) after %s while parked; writes=%v", stWrite, mode, statusWrites)
				}
			}
		})
	}
}
