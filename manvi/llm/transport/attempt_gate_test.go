package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestAttemptAdmissionBoundsRetriesAndAccountsEachSend(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "post", true: "stream"}[streaming], func(t *testing.T) {
			var sends atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			var outcomes []AttemptResult
			admissions := 0
			ctx := WithAttemptGate(context.Background(), func(ctx context.Context, a AttemptInfo) (func(AttemptResult) error, error) {
				admissions++
				if a.Number != admissions || a.Path != "/model" {
					t.Fatalf("bad attempt info %+v", a)
				}
				if admissions > 2 {
					return nil, errors.New("budget exhausted")
				}
				return func(r AttemptResult) error { outcomes = append(outcomes, r); return nil }, nil
			})
			c := fastClient(t, srv.URL)
			var err error
			if streaming {
				_, err = c.PostStream(ctx, "/model?private=not-forwarded", nil, nil)
			} else {
				_, err = c.Post(ctx, "/model?private=not-forwarded", nil)
			}
			if err == nil || sends.Load() != 2 || len(outcomes) != 2 {
				t.Fatalf("sends=%d outcomes=%v err=%v", sends.Load(), outcomes, err)
			}
			for _, out := range outcomes {
				if out.State != AttemptRejected {
					t.Fatalf("outcome=%+v", out)
				}
			}
		})
	}
}

func TestAttemptCanceledWhileAdmissionWaitsIsNotSent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var outcome AttemptResult
	ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		cancel()
		return func(r AttemptResult) error { outcome = r; return nil }, nil
	})
	c := fastClient(t, "http://127.0.0.1:1")
	if _, err := c.Post(ctx, "/model", nil); err == nil {
		t.Fatal("canceled request succeeded")
	}
	if outcome.State != AttemptNotSent {
		t.Fatalf("outcome=%+v", outcome)
	}
}

func TestPreflightRetriesCannotBypassAttemptGate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "event: error\ndata: {}\n\n") }))
	defer srv.Close()
	var states []AttemptState
	calls := 0
	ctx := WithAttemptGate(context.Background(), func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		calls++
		if calls > 1 {
			return nil, errors.New("no second reservation")
		}
		return func(r AttemptResult) error { states = append(states, r.State); return nil }, nil
	})
	_, err := fastClient(t, srv.URL).PostStream(ctx, "/model", nil, func(*http.Response) (StreamAccepted, *Error) {
		return StreamAccepted{}, StreamFailure("test", "overloaded", 503, true)
	})
	if err == nil || calls != 2 || len(states) != 1 || states[0] != AttemptUnknown {
		t.Fatalf("calls=%d states=%v err=%v", calls, states, err)
	}
}

func TestAccountingFailureStopsRetries(t *testing.T) {
	var sends atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	accountingErr := errors.New("ledger write failed")
	ctx := WithAttemptGate(context.Background(), func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		return func(AttemptResult) error { return accountingErr }, nil
	})
	_, err := fastClient(t, srv.URL).Post(ctx, "/model", nil)
	if !errors.Is(err, accountingErr) || sends.Load() != 1 {
		t.Fatalf("sends=%d err=%v", sends.Load(), err)
	}
}

func TestCredentialFailureReleasesOnlyUnsentAttempt(t *testing.T) {
	var outcomes []AttemptResult
	ctx := WithAttemptGate(context.Background(), func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		return func(r AttemptResult) error { outcomes = append(outcomes, r); return nil }, nil
	})
	c := fastClient(t, "http://127.0.0.1:1")
	c.Header = func() (http.Header, error) { return nil, errors.New("credentials unavailable") }
	if _, err := c.Post(ctx, "/model", nil); err == nil {
		t.Fatal("missing credentials succeeded")
	}
	if len(outcomes) != 1 || outcomes[0].State != AttemptNotSent {
		t.Fatalf("outcomes=%v", outcomes)
	}
}

func TestCancellationAfterServerReceivesRequestRetainsUnknownCharge(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-release }))
	defer srv.Close()
	var outcome AttemptResult
	ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		return func(r AttemptResult) error { outcome = r; return nil }, nil
	})
	_, err := fastClient(t, srv.URL).Post(ctx, "/model", nil)
	close(release)
	if !errors.Is(err, context.Canceled) || outcome.State != AttemptUnknown {
		t.Fatalf("outcome=%+v err=%v", outcome, err)
	}
}

func TestPostStreamCancelDuringPreflightRecordsAttemptUnknown(t *testing.T) {
	t.Run("cancelled while PreflightStream waits for first content frame", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		var outcome AttemptResult
		var bodyClosed atomic.Bool
		var preflightEntered atomic.Bool
		ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
			return func(r AttemptResult) error { outcome = r; return nil }, nil
		})

		body, err := fastClient(t, srv.URL).PostStream(ctx, "/model", nil, func(resp *http.Response) (StreamAccepted, *Error) {
			preflightEntered.Store(true)
			orig := resp.Body
			resp.Body = closeHookReadCloser{ReadCloser: orig, onClose: func() { bodyClosed.Store(true) }}
			return PreflightStream(resp, "test", 0, func(frame string) (bool, *Error) {
				name, _ := FrameFields(frame)
				if name == "ping" {
					cancel()
					return true, nil
				}
				return false, nil
			})
		})
		if !preflightEntered.Load() {
			t.Fatal("accept callback was never entered")
		}
		if body != nil {
			_ = body.Close()
			t.Fatal("PostStream returned a live body after preflight cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !bodyClosed.Load() {
			t.Fatal("resp.Body was not closed on preflight cancellation")
		}
		if outcome.State != AttemptUnknown {
			t.Fatalf("outcome = %+v, want AttemptUnknown", outcome)
		}
	})

	t.Run("cancelled right as accept returns nil rejection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: ok\n\n")
		}))
		defer srv.Close()

		var outcome AttemptResult
		var bodyClosed atomic.Bool
		ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
			return func(r AttemptResult) error { outcome = r; return nil }, nil
		})

		body, err := fastClient(t, srv.URL).PostStream(ctx, "/model", nil, func(resp *http.Response) (StreamAccepted, *Error) {
			cancel()
			wrapped := closeHookReadCloser{ReadCloser: resp.Body, onClose: func() { bodyClosed.Store(true) }}
			return StreamAccepted{Body: wrapped}, nil
		})
		if body != nil {
			_ = body.Close()
			t.Fatal("PostStream returned a live body when ctx was cancelled at accept")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !bodyClosed.Load() {
			t.Fatal("accepted.Body was not closed when ctx was cancelled after accept")
		}
		if outcome.State != AttemptUnknown {
			t.Fatalf("outcome = %+v, want AttemptUnknown", outcome)
		}
	})
}

type closeHookReadCloser struct {
	io.ReadCloser
	onClose func()
}

func (c closeHookReadCloser) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return c.ReadCloser.Close()
}

