package relayworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// scriptedQueue hands out one job that fails validation, so a completion is
// ready without running a review, and answers each submission from submit.
type scriptedQueue struct {
	onClaim func()
	submit  func(ctx context.Context, attempt int) error

	claimed  bool
	attempts int
	got      ReviewCompletion
}

func (q *scriptedQueue) ClaimJob(context.Context) (*ReviewJob, bool, error) {
	if q.claimed {
		return nil, false, nil
	}
	q.claimed = true
	if q.onClaim != nil {
		q.onClaim()
	}
	return &ReviewJob{JobID: "job-1"}, true, nil
}

func (q *scriptedQueue) SubmitCompletion(ctx context.Context, comp ReviewCompletion) error {
	q.attempts++
	q.got = comp
	return q.submit(ctx, q.attempts)
}

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func submitTestWorker(t *testing.T, queue RelayQueue) (*Worker, *logLines) {
	t.Helper()
	logged := &logLines{}
	w, err := NewWorker(WorkerConfig{
		Queue:  queue,
		Module: &serve.PRReviewModule{Deps: serve.PRReviewDeps{RedactBinary: "/usr/local/bin/dcredact"}},
		Logf:   logged.logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	return w, logged
}

// SIGTERM cancels the worker's context. A completion in hand used to be
// submitted on that same context, and so was never sent.
func TestCompletionIsSubmittedAfterTheWorkerIsToldToStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		queue := &scriptedQueue{
			onClaim: stop,
			submit: func(ctx context.Context, attempt int) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > submitAttemptTimeout {
					return errors.New("the attempt has no deadline of its own")
				}
				if attempt == 1 {
					return &RelayStatusError{StatusCode: http.StatusBadGateway}
				}
				return nil
			},
		}
		w, _ := submitTestWorker(t, queue)
		if err := w.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want the cancellation", err)
		}
		if queue.attempts != 2 || queue.got.JobID != "job-1" {
			t.Fatalf("attempts = %d, completion = %+v; want job-1 delivered on the second", queue.attempts, queue.got)
		}
	})
}

func TestCompletionRetriesOnlyWhatMayRecover(t *testing.T) {
	status := func(code int) error { return &RelayStatusError{Op: "submit", StatusCode: code} }
	for name, tc := range map[string]struct {
		err   error
		retry bool
	}{
		"500":                    {status(500), true},
		"503":                    {status(503), true},
		"429":                    {status(429), true},
		"wrapped 502":            {fmt.Errorf("relay: %w", status(502)), true},
		"attempt timed out":      {fmt.Errorf("submit: %w", context.DeadlineExceeded), true},
		"400":                    {status(400), false},
		"401":                    {status(401), false},
		"404":                    {status(404), false},
		"409":                    {status(409), false},
		"redirect":               {status(302), false},
		"relay URL is not valid": {errors.New("relay URL must use https://"), false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				queue := &scriptedQueue{submit: func(_ context.Context, attempt int) error {
					if attempt == 1 {
						return tc.err
					}
					return nil
				}}
				w, logged := submitTestWorker(t, queue)
				processed, err := w.ProcessOne(t.Context())
				if !processed {
					t.Fatal("the job was not processed")
				}
				if tc.retry && (err != nil || queue.attempts != 2) {
					t.Fatalf("err = %v after %d attempts, want it delivered on the second", err, queue.attempts)
				}
				if !tc.retry && (!errors.Is(err, tc.err) || queue.attempts != 1) {
					t.Fatalf("err = %v after %d attempts, want the refusal after 1", err, queue.attempts)
				}
				if !strings.Contains(logged.text(), `review job "job-1"`) {
					t.Fatalf("the failure was not logged: %q", logged.text())
				}
			})
		})
	}
}

func TestCompletionRetriesAreBounded(t *testing.T) {
	t.Run("a failing relay", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var at []time.Duration
			started := time.Now()
			queue := &scriptedQueue{submit: func(context.Context, int) error {
				at = append(at, time.Since(started))
				return &RelayStatusError{StatusCode: 503}
			}}
			w, logged := submitTestWorker(t, queue)
			if _, err := w.ProcessOne(t.Context()); err == nil {
				t.Fatal("a completion that was never accepted reported success")
			}
			var want []time.Duration
			for _, seconds := range []int{0, 1, 3, 7, 15, 31, 61, 91} {
				want = append(want, time.Duration(seconds)*time.Second)
			}
			if !slices.Equal(at, want) {
				t.Fatalf("attempts at %v, want %v", at, want)
			}
			if !strings.Contains(logged.text(), "completion lost after 8 attempts") {
				t.Fatalf("the loss was not logged: %q", logged.text())
			}
		})
	})

	t.Run("a relay that never answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			queue := &scriptedQueue{submit: func(ctx context.Context, _ int) error {
				<-ctx.Done()
				return ctx.Err()
			}}
			w, _ := submitTestWorker(t, queue)
			if _, err := w.ProcessOne(t.Context()); err == nil {
				t.Fatal("a completion that was never accepted reported success")
			}
			if took := time.Since(started); took != submitDeadline {
				t.Fatalf("gave up after %v, want %v", took, submitDeadline)
			}
		})
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Through the real client: a dropped connection, a 429 with Retry-After and a
// 503 are each retried, and each attempt carries the whole completion under a
// signature of its own time.
func TestHTTPRelayClientCompletionSurvivesTransientFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const secret = "worker_hmac_secret_test" //nolint:gosec // G101: a test's own signing key
		started := time.Now()
		var at []time.Duration
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				return nil, err
			}
			if !VerifyRelaySignature(secret, r.Method, r.URL.Path, r.Header.Get(HeaderAppTimestamp), raw, r.Header.Get(HeaderAppSignature)) {
				t.Errorf("attempt %d is not signed", len(at)+1)
			}
			if want := fmt.Sprint(time.Now().Unix()); r.Header.Get(HeaderAppTimestamp) != want {
				t.Errorf("attempt %d is signed for %s, want %s", len(at)+1, r.Header.Get(HeaderAppTimestamp), want)
			}
			var comp ReviewCompletion
			if err := json.Unmarshal(raw, &comp); err != nil || comp.JobID != "job-1" {
				t.Errorf("attempt %d carried %q (err=%v)", len(at)+1, raw, err)
			}
			at = append(at, time.Since(started))
			answer := func(code int, retryAfter string) (*http.Response, error) {
				return &http.Response{
					StatusCode: code,
					Header:     http.Header{"Retry-After": {retryAfter}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}
			switch len(at) {
			case 1:
				return nil, io.ErrUnexpectedEOF
			case 2:
				return answer(http.StatusTooManyRequests, "9")
			case 3:
				return answer(http.StatusServiceUnavailable, "86400")
			default:
				return answer(http.StatusOK, "")
			}
		})}
		w, _ := submitTestWorker(t, &scriptedQueue{})
		w.cfg.Queue = &HTTPRelayClient{BaseURL: "https://relay.example", WorkerSecret: secret, HTTPClient: client}
		if err := w.submitCompletion(t.Context(), ReviewCompletion{JobID: "job-1"}); err != nil {
			t.Fatalf("submitCompletion: %v", err)
		}
		// 1s of backoff, the 9s asked for, then a day held to 30s.
		if want := []time.Duration{0, time.Second, 10 * time.Second, 40 * time.Second}; !slices.Equal(at, want) {
			t.Fatalf("attempts at %v, want %v", at, want)
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                    0,
		"soon":                0,
		"-5":                  0,
		" 7 ":                 7 * time.Second,
		"9223372036854775807": submitBackoffMax,
		now.Add(20 * time.Second).Format(http.TimeFormat): 20 * time.Second,
		now.Add(-time.Hour).Format(http.TimeFormat):       0,
	} {
		if got := parseRetryAfter(value, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", value, got, want)
		}
	}
}

// downQueue is a relay whose claims fail with the errors given, in turn.
type downQueue struct {
	errs []error
	stop func()
}

func (q *downQueue) ClaimJob(context.Context) (*ReviewJob, bool, error) {
	if len(q.errs) == 0 {
		q.stop()
		return nil, false, nil
	}
	err := q.errs[0]
	q.errs = q.errs[1:]
	return nil, false, err
}

func (q *downQueue) SubmitCompletion(context.Context, ReviewCompletion) error { return nil }

func TestRunLogsAFailedClaimOncePerCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		down, denied := errors.New("connection refused"), errors.New("HTTP 401")
		w, logged := submitTestWorker(t, &downQueue{errs: []error{down, down, denied, denied, nil, down}, stop: stop})
		if err := w.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v", err)
		}
		if got := strings.Count(logged.text(), "claim from the relay failed"); got != 3 {
			t.Fatalf("logged %d claim failures, want 3 (one per change):\n%s", got, logged.text())
		}
	})
}
