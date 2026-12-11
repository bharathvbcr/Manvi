package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func readAll(t *testing.T, s *SSE) (events int, err error) {
	t.Helper()
	for {
		if _, err = s.Next(); err != nil {
			return events, err
		}
		events++
	}
}

// TestDoneSentinelWithoutATrailingBlankLine: `data: [DONE]` followed by EOF
// was returned as an ordinary event, and every decoder then failed to parse it.
func TestDoneSentinelWithoutATrailingBlankLine(t *testing.T) {
	for name, tail := range map[string]string{
		"newline":              "data: [DONE]\n",
		"no newline":           "data: [DONE]",
		"crlf":                 "data: [DONE]\r\n",
		"blank line (control)": "data: [DONE]\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSSE(io.NopCloser(strings.NewReader("data: {\"a\":1}\n\n"+tail)), "[DONE]")
			events, err := readAll(t, s)
			if !errors.Is(err, io.EOF) || events != 1 {
				t.Fatalf("events=%d err=%v, want the one real event then a clean EOF", events, err)
			}
			if !s.Terminated() {
				t.Fatal("the sentinel arrived but Terminated() is false")
			}
		})
	}
}

// TestABareEOFIsNotTerminated: the two endings are indistinguishable through
// Next alone; Terminated is what tells a finished stream from a cut one.
func TestABareEOFIsNotTerminated(t *testing.T) {
	for name, body := range map[string]string{
		"after a blank line":   "data: {\"a\":1}\n\n",
		"mid event":            "data: {\"a\":1}\n",
		"empty body":           "",
		"sentinel not matched": "data: [DONE] extra\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSSE(io.NopCloser(strings.NewReader(body)), "[DONE]")
			_, _ = readAll(t, s)
			if s.Terminated() {
				t.Fatal("a stream that was cut off reports Terminated()")
			}
		})
	}
	if NewSSE(io.NopCloser(strings.NewReader("data: x\n\n")), "").Terminated() {
		t.Fatal("a stream with no sentinel cannot be Terminated")
	}
}

// TestTruncatedStreamIsRetryableAndInStream pins the one shared failure type.
func TestTruncatedStreamIsRetryableAndInStream(t *testing.T) {
	e := TruncatedStream("p", "message_stop")
	if !e.Retryable() || !e.InStream() || !strings.Contains(e.Error(), "message_stop") {
		t.Fatalf("%#v / %v", e, e)
	}
	if strings.Count(e.Error(), "the stream ended before") != 1 {
		t.Fatalf("message repeated: %q", e.Error())
	}
}

func muteServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); s.Close() })
	return s, &hits
}

// TestAMuteServerIsBoundedByTheResponseHeaderTimeout: nothing but the caller's
// context used to bound the wait for headers, and the TUI's has no deadline.
func TestAMuteServerIsBoundedByTheResponseHeaderTimeout(t *testing.T) {
	s, hits := muteServer(t)
	c := New("p", s.URL, nil)
	c.ResponseHeaderTimeout = 40 * time.Millisecond
	c.Retry = RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond}

	start := time.Now()
	resp, err := c.Post(context.Background(), "/x", map[string]string{"a": "b"})
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a mute server answered")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	var timeout *ErrHeaderTimeout
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("err = %v, want a typed header timeout", err)
	}
	var te *Error
	if !errors.As(err, &te) || !te.Retryable() || te.Attempts != 3 {
		t.Fatalf("err = %#v, want a retryable failure after 3 attempts", err)
	}
	// The client's own count is the contract. The server's can be lower: an
	// attempt that times out at 40ms before a loaded server has accepted and
	// parsed it never reaches the handler. It can never be higher.
	if n := hits.Load(); n > 3 {
		t.Fatalf("server saw %d attempts, want at most the policy's 3", n)
	}
}

// TestTheHeaderTimeoutDoesNotCutOffAHealthyStream: it is a time-to-first-byte
// bound, so a body that keeps flowing for many times the limit is read whole.
func TestTheHeaderTimeoutDoesNotCutOffAHealthyStream(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "the test server cannot flush", http.StatusInternalServerError)
			return
		}
		for i := 0; i < 8; i++ {
			_, _ = io.WriteString(w, "data: x\n\n")
			f.Flush()
			time.Sleep(25 * time.Millisecond)
		}
	}))
	defer s.Close()
	c := New("p", s.URL, nil)
	c.ResponseHeaderTimeout = 60 * time.Millisecond
	resp, err := c.Post(context.Background(), "/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil || strings.Count(string(body), "data: x") != 8 {
		t.Fatalf("body=%q err=%v; a stream five times the header timeout long was cut off", body, err)
	}
}

// TestAHeaderTimeoutIsRetriedAndTheNextAttemptSucceeds: retry is per attempt.
func TestAHeaderTimeoutIsRetriedAndTheNextAttemptSucceeds(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server only notices a dropped connection once the body is read
		if hits.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer s.Close()
	c := New("p", s.URL, nil)
	c.ResponseHeaderTimeout = 40 * time.Millisecond
	c.Retry = RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond}
	resp, err := c.Post(context.Background(), "/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); string(b) != "ok" || hits.Load() != 2 {
		t.Fatalf("body=%q hits=%d", b, hits.Load())
	}
}

// TestTheCallersCancellationIsNotAHeaderTimeout keeps the two apart: a
// cancelled turn is a decision, not a fault to retry.
func TestTheCallersCancellationIsNotAHeaderTimeout(t *testing.T) {
	s, hits := muteServer(t)
	c := New("p", s.URL, nil)
	c.ResponseHeaderTimeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	resp, err := c.Post(ctx, "/x", nil)
	if err == nil {
		_ = resp.Body.Close()
	}
	var te *Error
	if !errors.As(err, &te) || te.Retryable() || hits.Load() != 1 {
		t.Fatalf("err=%#v hits=%d, want one attempt and a non-retryable cancellation", err, hits.Load())
	}
}

// TestDefaultsBoundEveryEndpoint: a hosted and a loopback client both ship with
// a bound, and the loopback one honours slow prefill.
func TestDefaultsBoundEveryEndpoint(t *testing.T) {
	if got := New("p", "https://api.example.com/v1", nil).ResponseHeaderTimeout; got != DefaultHostedHeaderTimeout || got <= 0 {
		t.Fatalf("hosted = %s", got)
	}
	if got := New("p", "http://127.0.0.1:8080/v1", nil).ResponseHeaderTimeout; got != DefaultFirstTokenTimeout {
		t.Fatalf("loopback = %s, want the first-token budget", got)
	}
}

// TestPreflightStreamReplaysWhatItInspected and rejects before content.
func TestPreflightStreamJudgesOnlyThePreamble(t *testing.T) {
	judge := func(frame string) (bool, *Error) {
		name, _ := FrameFields(frame)
		switch name {
		case "ping":
			return true, nil
		case "error":
			return false, StreamFailure("p", "boom", 0, true)
		}
		return false, nil
	}
	resp := func(body string) *http.Response {
		return &http.Response{Body: io.NopCloser(strings.NewReader(body))}
	}

	healthy := resp("event: ping\ndata: {}\n\nevent: text\ndata: a\n\nevent: error\ndata: b\n\n")
	defer func() { _ = healthy.Body.Close() }()
	accepted, failure := PreflightStream(healthy, "p", time.Second, judge)
	if failure != nil {
		t.Fatalf("an error after content was judged: %v", failure)
	}
	defer func() { _ = accepted.Body.Close() }()
	got, _ := io.ReadAll(io.LimitReader(accepted.Body, 1<<20))
	if !strings.Contains(string(got), "event: ping") || !strings.HasSuffix(string(got), "data: b\n\n") {
		t.Fatalf("replay lost bytes: %q", got)
	}

	failing := resp("event: ping\ndata: {}\n\nevent: error\ndata: b\n\n")
	defer func() { _ = failing.Body.Close() }()
	rejected, failure := PreflightStream(failing, "p", time.Second, judge)
	if rejected.Body != nil {
		_ = rejected.Body.Close()
	}
	if failure == nil || !failure.Retryable() {
		t.Fatalf("an error in the preamble was not rejected: %v", failure)
	}
}

// TestPreflightStreamIsBoundedWhenTheServerGoesMute: headers sent, then silence.
func TestPreflightStreamIsBoundedWhenTheServerGoesMute(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	start := time.Now()
	_, failure := PreflightStream(&http.Response{Body: pr}, "p", 40*time.Millisecond,
		func(string) (bool, *Error) { return true, nil })
	if failure == nil || !failure.Retryable() {
		t.Fatalf("failure = %v", failure)
	}
	var stalled *ErrStalled
	if !errors.As(failure, &stalled) || time.Since(start) > 5*time.Second {
		t.Fatalf("failure = %v after %s", failure, time.Since(start))
	}
}

type closeTrackingBody struct {
	r      io.Reader
	closed atomic.Int32
}

func (b *closeTrackingBody) Read(p []byte) (int, error) {
	if b.closed.Load() > 0 {
		return 0, io.ErrClosedPipe
	}
	return b.r.Read(p)
}

func (b *closeTrackingBody) Close() error {
	b.closed.Add(1)
	return nil
}

// TestPreflightStreamLateTimerDoesNotCloseAcceptedBody verifies that once
// PreflightStream settles on acceptance, a timer callback that was already
// committed to running cannot close the accepted body.
func TestPreflightStreamLateTimerDoesNotCloseAcceptedBody(t *testing.T) {
	for _, stopWins := range []bool{false, true} {
		name := "callback already started"
		if stopWins {
			name = "callback still queued"
		}
		t.Run(name, func(t *testing.T) {
			clock := &heldClock{stopWins: stopWins}
			body := &closeTrackingBody{r: strings.NewReader("event: text\ndata: hello\n\nevent: text\ndata: world\n\n")}
			resp := &http.Response{Body: body}
			accepted, failure := preflightStreamWithClock(resp, "p", time.Minute, func(string) (bool, *Error) {
				return false, nil
			}, clock)
			if failure != nil {
				t.Fatalf("unexpected preflight failure: %v", failure)
			}
			if clock.armed() != 1 {
				t.Fatalf("armed %d timers, want 1", clock.armed())
			}

			// Late timer callback runs after acceptance.
			clock.fire()

			if body.closed.Load() != 0 {
				t.Fatalf("late preflight timer closed accepted body %d time(s)", body.closed.Load())
			}
			got, err := io.ReadAll(io.LimitReader(accepted.Body, 4096))
			if err != nil {
				t.Fatalf("reading accepted body after late timer: %v", err)
			}
			if !strings.Contains(string(got), "data: hello") || !strings.Contains(string(got), "data: world") {
				t.Fatalf("accepted body lost data: %q", got)
			}
			_ = accepted.Body.Close()
		})
	}
}

// TestPreflightStreamTimerRaceDoesNotCloseAcceptedBody stresses real
// time.AfterFunc firing concurrently with preflight acceptance under -race.
func TestPreflightStreamTimerRaceDoesNotCloseAcceptedBody(t *testing.T) {
	for range 64 {
		pr, pw := io.Pipe()
		var closes atomic.Int32
		body := &closeCountingReadCloser{ReadCloser: pr, closes: &closes}
		go func() {
			time.Sleep(time.Millisecond)
			_, _ = io.WriteString(pw, "event: text\ndata: ok\n\n")
			_ = pw.Close()
		}()
		accepted, failure := PreflightStream(&http.Response{Body: body}, "p", time.Millisecond, func(string) (bool, *Error) {
			return false, nil
		})
		if failure != nil {
			var stalled *ErrStalled
			if !errors.As(failure, &stalled) {
				t.Fatalf("unexpected failure: %v", failure)
			}
			continue
		}
		// Give any racing timer callback a chance to run.
		time.Sleep(2 * time.Millisecond)
		if n := closes.Load(); n != 0 {
			t.Fatalf("racing timer closed accepted body %d time(s)", n)
		}
		got, err := io.ReadAll(io.LimitReader(accepted.Body, 4096))
		if err != nil {
			t.Fatalf("reading accepted body failed: %v", err)
		}
		if !strings.Contains(string(got), "data: ok") {
			t.Fatalf("unexpected body: %q", got)
		}
		_ = accepted.Body.Close()
	}
}

type closeCountingReadCloser struct {
	io.ReadCloser
	closes *atomic.Int32
}

func (c *closeCountingReadCloser) Close() error {
	c.closes.Add(1)
	return c.ReadCloser.Close()
}

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

func TestPreflightStreamReturnsCancelledError(t *testing.T) {
	t.Run("request context cancelled on read error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.invalid", nil)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		resp := &http.Response{
			Request: req,
			Body:    errReadCloser{err: io.ErrUnexpectedEOF},
		}
		accepted, failure := PreflightStream(resp, "p", time.Second, func(string) (bool, *Error) { return true, nil })
		if accepted.Body != nil {
			t.Fatal("expected nil accepted body on cancelled preflight")
		}
		if failure == nil || !errors.Is(failure, context.Canceled) || failure.Status != 0 || failure.Retryable() {
			t.Fatalf("failure = %#v, want non-retryable cancelled Error with Status 0", failure)
		}
	})

	t.Run("read error is context.DeadlineExceeded without request", func(t *testing.T) {
		resp := &http.Response{
			Body: errReadCloser{err: context.DeadlineExceeded},
		}
		accepted, failure := PreflightStream(resp, "p", time.Second, func(string) (bool, *Error) { return true, nil })
		if accepted.Body != nil {
			t.Fatal("expected nil accepted body on deadline exceeded preflight")
		}
		if failure == nil || !errors.Is(failure, context.DeadlineExceeded) || failure.Status != 0 || failure.Retryable() {
			t.Fatalf("failure = %#v, want non-retryable deadline Error with Status 0", failure)
		}
	})
}
