package retryqueue

import "time"

// NextDelay computes exponential backoff for attempt (1-indexed), capped at capDur.
func NextDelay(base, capDur time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	if capDur > 0 && base >= capDur {
		return capDur
	}
	d := base
	for i := 1; i < attempt; i++ {
		if capDur > 0 && d >= capDur/2 {
			return capDur
		}
		if d > (1<<62) {
			if capDur > 0 {
				return capDur
			}
			return d
		}
		d *= 2
	}
	if capDur > 0 && d > capDur {
		return capDur
	}
	return d
}
