package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

type parallelHydrateStore struct {
	inflight    atomic.Int32
	maxInflight atomic.Int32
	calls       atomic.Int32
	delay       time.Duration
}

func (s *parallelHydrateStore) Workbench(ctx context.Context, method string, input json.RawMessage) (json.RawMessage, error) {
	if method != "items.get" {
		return json.RawMessage(`{"items":[],"has_more":false,"total":0}`), nil
	}
	cur := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	for {
		prev := s.maxInflight.Load()
		if cur <= prev || s.maxInflight.CompareAndSwap(prev, cur) {
			break
		}
	}
	s.calls.Add(1)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var in struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(input, &in)
	return json.RawMessage(fmt.Sprintf(`{"item":{"id":%q,"revision":3,"links":[{"kind":"blocks","item_id":"other"}]}}`, in.ID)), nil
}

func (s *parallelHydrateStore) EvidenceList(context.Context, string) ([]store.EvidenceRow, bool, error) {
	return nil, false, nil
}

func TestHydrateBoardItemsRunsBoundedParallelWorkers(t *testing.T) {
	const total = 24
	items := make([]*suggestItem, total)
	for i := range total {
		p := i % 4
		items[i] = &suggestItem{ID: fmt.Sprintf("task-%02d", i), Status: "backlog", Priority: &p}
	}
	st := &parallelHydrateStore{delay: 15 * time.Millisecond}
	err := hydrateBoardItems(t.Context(), st, items, boardHydrateOptions{
		limit:   16,
		workers: 4,
		apply: func(dst *suggestItem, fetched suggestItem) {
			if fetched.Revision > 0 {
				dst.Revision = fetched.Revision
			}
		},
	})
	if err != nil {
		t.Fatalf("hydrateBoardItems: %v", err)
	}
	if got := st.calls.Load(); got != 16 {
		t.Fatalf("items.get calls = %d, want 16", got)
	}
	if peak := st.maxInflight.Load(); peak < 2 || peak > 4 {
		t.Fatalf("max concurrent items.get = %d, want in [2, 4]", peak)
	}
	hydrated := 0
	for _, it := range items {
		if it.Links != nil {
			hydrated++
			if it.Revision != 3 {
				t.Fatalf("item %s revision = %d, want 3", it.ID, it.Revision)
			}
		}
	}
	if hydrated != 16 {
		t.Fatalf("hydrated count = %d, want 16", hydrated)
	}
}
