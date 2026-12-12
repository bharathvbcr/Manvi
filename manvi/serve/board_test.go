package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

type concurrentBoardStore struct {
	delay       time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	calls       atomic.Int32
	cancelAfter int32
	cancel      context.CancelFunc
}

func (s *concurrentBoardStore) Workbench(ctx context.Context, method string, input json.RawMessage) (json.RawMessage, error) {
	if method != "items.get" {
		return nil, errors.New("unexpected method " + method)
	}
	cur := s.inFlight.Add(1)
	for {
		prev := s.maxInFlight.Load()
		if cur <= prev || s.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer s.inFlight.Add(-1)

	n := s.calls.Add(1)
	if s.cancelAfter > 0 && n >= s.cancelAfter && s.cancel != nil {
		s.cancel()
	}

	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	out, err := json.Marshal(map[string]any{
		"item": map[string]any{
			"id":          in.ID,
			"links":       []map[string]string{{"kind": "blocks", "item_id": "target"}},
			"revision":    5,
			"description": "hydrated " + in.ID,
		},
	})
	return out, err
}

func (s *concurrentBoardStore) EvidenceList(context.Context, string) ([]store.EvidenceRow, bool, error) {
	return nil, false, nil
}

func TestHydrateBoardLinksRunsWithBoundedConcurrency(t *testing.T) {
	const total = 32
	items := make([]*suggestItem, total)
	for i := range items {
		p := 2
		items[i] = &suggestItem{ID: fmt.Sprintf("t%02d", i), Status: "backlog", Priority: &p}
	}
	fs := &concurrentBoardStore{delay: 15 * time.Millisecond}
	if err := hydrateBoardLinks(context.Background(), fs, items, boardHydrateOptions{
		limit: 24,
		apply: func(dst *suggestItem, fetched suggestItem) {
			dst.Revision = fetched.Revision
			dst.Description = fetched.Description
		},
	}); err != nil {
		t.Fatalf("hydrateBoardLinks: %v", err)
	}
	if got := fs.calls.Load(); got != 24 {
		t.Fatalf("items.get calls = %d, want 24", got)
	}
	if peak := fs.maxInFlight.Load(); peak < 2 || peak > boardHydrateConcurrency {
		t.Fatalf("max concurrent items.get = %d, want between 2 and %d", peak, boardHydrateConcurrency)
	}
	hydrated := 0
	for _, it := range items {
		if it.Links != nil {
			hydrated++
			if it.Revision != 5 || it.Description != "hydrated "+it.ID {
				t.Fatalf("item %s missing applied fields: rev=%d desc=%q", it.ID, it.Revision, it.Description)
			}
		}
	}
	if hydrated != 24 {
		t.Fatalf("hydrated = %d, want 24", hydrated)
	}
}

func TestHydrateBoardLinksRespectsContextCancellation(t *testing.T) {
	items := make([]*suggestItem, 40)
	for i := range items {
		p := 2
		items[i] = &suggestItem{ID: fmt.Sprintf("t%02d", i), Status: "backlog", Priority: &p}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs := &concurrentBoardStore{delay: 20 * time.Millisecond, cancelAfter: 2, cancel: cancel}
	err := hydrateBoardLinks(ctx, fs, items, boardHydrateOptions{limit: 40})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := fs.calls.Load(); got >= 40 {
		t.Fatalf("hydration did not stop on cancel: %d calls", got)
	}
}
