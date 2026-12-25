package serve

import (
	"context"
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
