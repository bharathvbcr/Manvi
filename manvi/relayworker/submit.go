package relayworker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// submitDeadline bounds delivering one completion, retries included. It is
	// the submission's own: neither the review's timeout nor the worker being
	// told to stop shortens it.
	submitDeadline = 3 * time.Minute
	// submitAttemptTimeout bounds one attempt, so a relay that accepts the
	// connection and never answers cannot use up the whole deadline.
	submitAttemptTimeout = 30 * time.Second
	// maxSubmitAttempts bounds the attempts. Waiting 1s, 2s, 4s and so on
	// between them rides out a relay restart of about a minute and a half.
	maxSubmitAttempts = 8
	submitBackoffBase = time.Second
	// submitBackoffMax also caps a relay's Retry-After: with a finished review
	// in hand, asking again early beats giving up.
	submitBackoffMax = 30 * time.Second
)

// RelayStatusError is a refusal the relay answered with. A RelayQueue returns
// it so that the worker can tell a relay that may recover from one that will
// refuse the same completion every time.
type RelayStatusError struct {
	// Op is what was asked, such as "submit review completion".
	Op         string
	StatusCode int
	// RetryAfter is the wait the relay asked for, or zero.
	RetryAfter time.Duration
}

func (e *RelayStatusError) Error() string {
	return fmt.Sprintf("%s failed (HTTP %d)", e.Op, e.StatusCode)
}

// submitCompletion delivers a finished review, and logs every failure to. The
// review is already paid for and cannot be fetched again, so it is delivered
// even when ctx has been cancelled (a worker told to stop finishes this first)
// and is retried while the relay may recover.
//
// A retry can follow an attempt the relay did accept, when only its answer was
// lost, so the relay can see one job_id completed twice with the same body.
func (w *Worker) submitCompletion(ctx context.Context, comp ReviewCompletion) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), submitDeadline)
	defer cancel()
	job := logJobID(comp.JobID)
	backoff := submitBackoffBase
	for attempt := 1; ; attempt++ {
		attemptCtx, attemptCancel := context.WithTimeout(ctx, submitAttemptTimeout)
		err := w.cfg.Queue.SubmitCompletion(attemptCtx, comp)
		attemptCancel()
		if err == nil {
			if attempt > 1 {
				w.cfg.Logf("review job %s: completion delivered on attempt %d", job, attempt)
			}
			return nil
		}
		switch {
		case !retryableSubmitError(err):
			w.cfg.Logf("review job %s: completion lost, the relay will not accept it: %v", job, err)
			return err
		case attempt == maxSubmitAttempts || ctx.Err() != nil:
			w.cfg.Logf("review job %s: completion lost after %d attempts: %v", job, attempt, err)
			return err
		}
		wait := backoff
		var status *RelayStatusError
		if errors.As(err, &status) {
			wait = min(max(wait, status.RetryAfter), submitBackoffMax)
		}
		backoff = min(2*backoff, submitBackoffMax)
		w.cfg.Logf("review job %s: completion attempt %d of %d failed, trying again in %v: %v", job, attempt, maxSubmitAttempts, wait, err)
		select {
		case <-ctx.Done():
			w.cfg.Logf("review job %s: completion lost after %d attempts: %v", job, attempt, err)
			return err
		case <-time.After(wait):
		}
	}
}

// retryableSubmitError reports whether the same completion could be accepted
// later: the relay was not reached, did not answer in time, is failing (5xx) or
// asked for fewer requests (429). Any other status is an answer about this
// completion, and an error that is neither is this worker's own (a bad relay
// URL, a completion that does not encode).
func retryableSubmitError(err error) bool {
	var status *RelayStatusError
	if errors.As(err, &status) {
		return status.StatusCode == http.StatusTooManyRequests || status.StatusCode >= 500
	}
	// *url.Error, which every http.Client failure is, is a net.Error; so is
	// context.DeadlineExceeded.
	var netErr net.Error
	return errors.As(err, &netErr)
}

// parseRetryAfter reads a Retry-After header, in seconds or as a date. A
// missing, malformed or past value is zero.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.Atoi(value); err == nil {
		// Capped before multiplying, so a huge value cannot wrap round.
		return time.Duration(min(max(seconds, 0), int(submitBackoffMax/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

// logJobID quotes and bounds a job id, which is relay input, for one log line.
func logJobID(id string) string {
	const maxLen = 128
	if len(id) > maxLen {
		id = id[:maxLen]
	}
	return strconv.Quote(id)
}
