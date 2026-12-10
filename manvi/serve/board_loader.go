package serve

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

const (
	// boardPageSize and boardMaxPages bound one status column's read.
	boardPageSize = 200
	boardMaxPages = 10
	// boardHydrateWorkers bounds concurrent items.get calls when hydrating
	// links omitted by items.list.
	boardHydrateWorkers = 8
)

// boardReadOptions controls how loadOpenBoard handles truncated columns.
type boardReadOptions struct {
	// requireTotalOnCut makes a truncated column without a valid items.list
	// total return an unreadable_remainder error (used by work.tasks.organize).
	requireTotalOnCut bool
}

// boardReadResult is the open-board snapshot returned by loadOpenBoard.
type boardReadResult struct {
	items    []*suggestItem
	unread   int
	complete bool
}

// loadOpenBoard reads every open status column from board, deduplicating by ID
// and skipping archived or completed cards. Both work.tasks.organize and
// work.tasks.suggest share this loader.
func loadOpenBoard(ctx context.Context, board SuggestStore, opts boardReadOptions) (boardReadResult, error) {
	var all []*suggestItem
	seen := map[string]bool{}
	unread := 0
	complete := true
	for _, status := range suggestOpenStatuses {
		col, colUnread, colComplete, err := loadOpenBoardColumn(ctx, board, status, seen, opts.requireTotalOnCut)
		if err != nil {
			return boardReadResult{}, err
		}
		all = append(all, col...)
		unread += colUnread
		if !colComplete {
			complete = false
		}
	}
	return boardReadResult{items: all, unread: unread, complete: complete}, nil
}

func loadOpenBoardColumn(ctx context.Context, board SuggestStore, status string, seen map[string]bool, requireTotal bool) ([]*suggestItem, int, bool, error) {
	var kept []*suggestItem
	cursor := ""
	fetched := 0
	var total *int
	cut := false
	for page := 0; ; page++ {
		if page == boardMaxPages {
			cut = true
			break
		}
		input := map[string]any{"status": status, "archived": false, "limit": boardPageSize}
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
			if requireTotal && total != nil {
				if *total < fetched {
					return nil, 0, false, boardTotalError(*total, fetched)
				}
				if *total > fetched {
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

// boardHydrateOptions controls bounded parallel link hydration via items.get.
type boardHydrateOptions struct {
	// limit caps how many items.get calls are issued. Negative means no cap.
	limit int
	// workers bounds concurrent items.get calls; <= 0 uses boardHydrateWorkers.
	workers int
	// eligible selects which unhydrated items (Links == nil) to queue. Nil means all.
	eligible func(*suggestItem) bool
	// prioritize puts matching items ahead of non-matching items before priority/due sort.
	prioritize func(*suggestItem) bool
	// apply copies additional fields from the fetched card onto dst (Links is always copied).
	apply func(dst *suggestItem, fetched suggestItem)
}

// hydrateBoardItems fetches links for unhydrated cards best-first using a
// bounded worker pool instead of sequential items.get loops. Cards outside the
// limit or whose fetch fails keep Links == nil.
func hydrateBoardItems(ctx context.Context, board SuggestStore, items []*suggestItem, opts boardHydrateOptions) error {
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
		if opts.eligible != nil && !opts.eligible(item) {
			continue
		}
		want := opts.prioritize != nil && opts.prioritize(item)
		queue = append(queue, entry{item: item, index: i, want: want})
	}
	if len(queue) == 0 || opts.limit == 0 {
		return nil
	}
	slices.SortFunc(queue, func(a, b entry) int {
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
	})
	if opts.limit > 0 && len(queue) > opts.limit {
		queue = queue[:opts.limit]
	}

	workers := opts.workers
	if workers <= 0 {
		workers = boardHydrateWorkers
	}
	if workers > len(queue) {
		workers = len(queue)
	}

	jobs := make(chan *suggestItem, len(queue))
	for _, e := range queue {
		jobs <- e.item
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if err := ctx.Err(); err != nil {
					recordErr(err)
					return
				}
				in, err := json.Marshal(map[string]string{"id": item.ID})
				if err != nil {
					recordErr(err)
					return
				}
				out, err := board.Workbench(ctx, "items.get", in)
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
