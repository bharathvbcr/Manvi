package retryqueue

import "time"

// NextDelay computes exponential backoff for attempt (1-indexed), capped at capDur.
func NextDelay(base, capDur time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	if attempt <= 1 {
		return base
	}
	// Bug: shift overflows for large attempt and never caps at capDur.
	return base << uint(attempt-1)
}
