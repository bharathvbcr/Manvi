package serve

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// contextCheckingStore refuses an append whose context has ended, as the real
// store does.
type contextCheckingStore struct{ actions []string }

func (*contextCheckingStore) EvidenceList(context.Context, string) ([]store.EvidenceRow, bool, error) {
	return nil, false, nil
}

func (s *contextCheckingStore) EvidenceAppend(ctx context.Context, _, _, _, _ string, raw json.RawMessage) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var rec budgetPoolRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return 0, err
	}
	s.actions = append(s.actions, rec.Action)
	return 1, nil
}

// Money already spent is recorded even when the run that spent it is being
// cancelled, which is exactly when the last of it arrives.
func TestBudgetPoolRecordsSpendOfACancelledRun(t *testing.T) {
	recorder := &contextCheckingStore{}
	pool, err := NewBudgetPoolWithStore(t.Context(), recorder)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if _, perr := pool.Register(ctx, "g1", 1); perr != nil {
		t.Fatal(perr)
	}
	cancel()
	st, tripped, perr := pool.RecordSpend(ctx, "g1", "run-1", 1.5)
	if perr != nil {
		t.Fatalf("spend of a cancelled run was not recorded: %v", perr)
	}
	if !tripped || st.SpentUSD != 1.5 {
		t.Errorf("tripped=%v spent=%v, want the cap tripped at 1.5", tripped, st.SpentUSD)
	}
	if len(recorder.actions) != 2 || recorder.actions[1] != "spend" {
		t.Errorf("recorded %v, want register then spend", recorder.actions)
	}
}
