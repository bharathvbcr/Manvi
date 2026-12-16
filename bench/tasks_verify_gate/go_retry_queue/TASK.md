# Task: Fix multi-file Go retry queue (`go_retry_queue`)

Fix the bugs in `backoff.go` and `queue.go`:

1. **Exponential backoff with cap (`backoff.go`)**: `NextDelay(base, capDur time.Duration, attempt int) time.Duration` must compute `base * 2^(attempt-1)` for `attempt >= 1` (and `base` for `attempt <= 1`), capping at `capDur` without integer overflow even for large `attempt` values (e.g. `attempt = 100`).
2. **Retry scheduling & dead-lettering (`queue.go`)**:
   - `Fail(id string, now time.Time) (deadLettered bool, err error)` must increment `Attempts` on the item.
   - If `item.Attempts >= q.maxAttempts`, move the item to `DeadLetters()` and remove it from the pending queue, returning `deadLettered = true`.
   - Otherwise, schedule `NextRun = now.Add(NextDelay(q.baseDelay, q.maxDelay, item.Attempts))` and return `deadLettered = false`.
   - Returning an error if `id` is unknown.
3. **Ready selection (`queue.go`)**: `Due(now time.Time) []Job` must return all pending jobs with `!job.NextRun.After(now)` in FIFO enqueue order without removing them.

Run `go test ./...` to check visible tests. Do not modify `queue_test.go`. Do not leave stub panics, skipped tests, or assert-free tests.
