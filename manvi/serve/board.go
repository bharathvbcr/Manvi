package serve

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// boardHydrateConcurrency bounds how many items.get calls hydrateBoardLinks
// issues in parallel against the store's process pool.
const boardHydrateConcurrency = 8

type boardReadOptions struct {
	// requireTotal, when true, computes unread counts from items.list total and
	// refuses a cut column that omits total or reports total < fetched.
	requireTotal bool
}

type boardReadResult struct {
	items    []*suggestItem
	unread   int
	complete bool
}

// readOpenBoard pages every open status column up to suggestMaxPages pages of
// suggestPageSize cards, deduplicating across columns and skipping archived or
// completed cards.
func readOpenBoard(ctx context.Context, board SuggestStore, opts boardReadOptions) (boardReadResult, error) {
	result := boardReadResult{complete: true}
	seen := map[string]bool{}
	for _, status := range suggestOpenStatuses {
		kept, unread, ended, err := readOpenBoardColumn(ctx, board, status, seen, opts.requireTotal)
		if err != nil {
			return boardReadResult{}, err
		}
		result.items = append(result.items, kept...)
		result.unread += unread
		if !ended {
			result.complete = false
		}
	}
	return result, nil
}

// readOpenBoardColumn pages one status column. fetched counts every row the
// store returned, including archived or completed cards, so unread is total
// minus rows actually read rather than a guess about which rows were open.
func readOpenBoardColumn(ctx context.Context, board SuggestStore, status string, seen map[string]bool, requireTotal bool) ([]*suggestItem, int, bool, error) {
	var kept []*suggestItem
	cursor := ""
	fetched := 0
	var total *int
	var cut bool
	for page := 0; ; page++ {
		if page == suggestMaxPages {
			cut = true
			break
		}
		input := map[string]any{"status": status, "archived": false, "limit": suggestPageSize}
		if cursor != "" {
			input["cursor"] = cursor
		}
		in, err := json.Marshal(input)
		if err != nil {
			return nil, 0, false, err
		}
		out, err := board.Workbench(ctx, "items.list", in)
		if err != nil {
			return nil, 0, false, err
		}
		var res struct {
			Items      []*suggestItem `json:"items"`
			HasMore    bool           `json:"has_more"`
			NextCursor string         `json:"next_cursor"`
			Total      *int           `json:"total"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return nil, 0, false, fmt.Errorf("decode items.list: %w", err)
		}
		fetched += len(res.Items)
		if res.Total != nil {
			total = res.Total
		}
		for _, item := range res.Items {
			if item == nil || item.ID == "" || seen[item.ID] || item.Archived || item.CompletedAt != nil {
				continue
			}
			seen[item.ID] = true
			item.Status = status
			kept = append(kept, item)
		}
		if !res.HasMore {
			if requireTotal {
				if total != nil && *total < fetched {
					return nil, 0, false, boardTotalError(*total, fetched)
				}
				if total != nil && *total > fetched {
					return kept, *total - fetched, false, nil
				}
			}
			return kept, 0, true, nil
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			cut = true
			break
		}
		cursor = res.NextCursor
	}
	if !cut {
		return kept, 0, true, nil
	}
	if !requireTotal {
		return kept, 0, false, nil
	}
	if total == nil {
		return nil, 0, false, &store.WorkbenchError{
			Code:    "unreadable_remainder",
			Message: "items.list had more tasks and did not say how many, so the unread count would be a guess",
		}
	}
	if *total < fetched {
		return nil, 0, false, boardTotalError(*total, fetched)
	}
	return kept, *total - fetched, false, nil
}

func boardTotalError(total, fetched int) error {
	return &store.WorkbenchError{
		Code:    "unreadable_remainder",
		Message: fmt.Sprintf("items.list total %d is less than the %d tasks already read", total, fetched),
	}
}

type boardHydrateOptions struct {
	// limit bounds how many items.get calls are made.
	limit int
	// include filters which unhydrated cards are eligible; nil includes all.
	include func(*suggestItem) bool
	// prefer prioritizes matching cards ahead of non-matching cards; nil treats all equally.
	prefer func(*suggestItem) bool
	// apply copies caller-specific fields (e.g. Revision or Description) from
	// the fetched item onto dst. Links are always applied.
	apply func(dst *suggestItem, fetched suggestItem)
}

// hydrateBoardLinks reads links for cards that items.list returned without
// them, best-first up to opts.limit, using bounded parallel items.get calls.
// Cards that exceed the limit or fail individual reads keep Links == nil so
// callers treat them fail-closed.
func hydrateBoardLinks(ctx context.Context, board SuggestStore, items []*suggestItem, opts boardHydrateOptions) error {
	if opts.limit <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	type entry struct {
		item  *suggestItem
		index int
		want  bool
	}
	var queue []entry
	for i, item := range items {
		if item.Links != nil {
			continue
		}
		if opts.include != nil && !opts.include(item) {
			continue
		}
		want := opts.prefer != nil && opts.prefer(item)
		queue = append(queue, entry{item: item, index: i, want: want})
	}
	if len(queue) == 0 {
		return nil
	}
	order := func(a, b entry) int {
		if a.want != b.want {
			if a.want {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.item.priority(), b.item.priority()); c != 0 {
			return c
		}
		if c := compareDue(a.item.DueAt, b.item.DueAt); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	}
	sort.Slice(queue, func(i, j int) bool { return order(queue[i], queue[j]) < 0 })
	if len(queue) > opts.limit {
		queue = queue[:opts.limit]
	}

	workers := min(boardHydrateConcurrency, len(queue))
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		nextIdx  atomic.Int64
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}

	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if workCtx.Err() != nil {
					if ctx.Err() != nil {
						recordErr(ctx.Err())
					}
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(queue) {
					return
				}
				item := queue[idx].item
				in, err := json.Marshal(map[string]string{"id": item.ID})
				if err != nil {
					recordErr(err)
					return
				}
				out, err := board.Workbench(workCtx, "items.get", in)
				if err != nil {
					if ctx.Err() != nil {
						recordErr(ctx.Err())
						return
					}
					continue
				}
				var res struct {
					Item suggestItem `json:"item"`
				}
				if err := json.Unmarshal(out, &res); err != nil {
					continue
				}
				links := []suggestLink{}
				if res.Item.Links != nil {
					links = *res.Item.Links
				}
				item.Links = &links
				if opts.apply != nil {
					opts.apply(item, res.Item)
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}
