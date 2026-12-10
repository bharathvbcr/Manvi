package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

type trackingBody struct {
	mu     sync.Mutex
	r      io.Reader
	closed bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return b.r.Read(p)
}

func (b *trackingBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

func (b *trackingBody) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// TestPreflightStreamLateTimerDoesNotCloseAcceptedBody verifies that a timer
// callback committed just before PreflightStream accepts a stream exits as a
// no-op and never closes accepted.Body.
func TestPreflightStreamLateTimerDoesNotCloseAcceptedBody(t *testing.T) {
	for _, stopWins := range []bool{false, true} {
		name := "callback already started"
		if stopWins {
			name = "callback still queued"
		}
		t.Run(name, func(t *testing.T) {
			clock := &heldClock{stopWins: stopWins}
			tb := &trackingBody{r: strings.NewReader("event: text\ndata: hello\n\n")}
			resp := &http.Response{Body: tb}
			accepted, failure := preflightStreamWithClock(context.Background(), resp, "p", time.Minute, clock,
				func(string) (bool, *Error) { return false, nil })
			if failure != nil {
				t.Fatalf("unexpected failure: %v", failure)
			}
			// Fire the late timer callback after acceptance.
			clock.fire()
			if tb.isClosed() {
				t.Fatal("late preflight timer closed accepted response body")
			}
			got, err := io.ReadAll(io.LimitReader(accepted.Body, 1<<20))
			if err != nil || string(got) != "event: text\ndata: hello\n\n" {
				t.Fatalf("body=%q err=%v", got, err)
			}
			if err := accepted.Body.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if !tb.isClosed() {
				t.Fatal("closing accepted.Body did not close underlying body")
			}
		})
	}
}

// TestPreflightStreamTimerRaceNeverClosesAcceptedBody runs the preflight timer
// callback concurrently with stream acceptance under -race and asserts that
// every iteration returns either a clean unclosed accepted body or ErrStalled.
func TestPreflightStreamTimerRaceNeverClosesAcceptedBody(t *testing.T) {
	const iterations = 200
	for i := 0; i < iterations; i++ {
		clock := &heldClock{stopWins: false}
		tb := &trackingBody{r: strings.NewReader("event: text\ndata: ok\n\n")}
		resp := &http.Response{Body: tb}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			clock.fire()
		}()

		accepted, failure := preflightStreamWithClock(context.Background(), resp, "p", time.Millisecond, clock,
			func(string) (bool, *Error) {
				close(start)
				return false, nil
			})
		wg.Wait()

		if failure == nil {
			if tb.isClosed() {
				t.Fatalf("iteration %d: timer closed an accepted body", i)
			}
			got, err := io.ReadAll(io.LimitReader(accepted.Body, 1<<20))
			if err != nil || string(got) != "event: text\ndata: ok\n\n" {
				t.Fatalf("iteration %d: body=%q err=%v", i, got, err)
			}
			_ = accepted.Body.Close()
		} else {
			var stalled *ErrStalled
			if !errors.As(failure, &stalled) {
				t.Fatalf("iteration %d: failure = %v, want ErrStalled", i, failure)
			}
			if accepted.Body != nil {
				t.Fatalf("iteration %d: returned non-nil body alongside ErrStalled", i)
			}
		}
	}
}

type blockingCtxBody struct {
	ctx     context.Context
	entered chan struct{}
	once    sync.Once
	mu      sync.Mutex
	closed  bool
}

func (b *blockingCtxBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *blockingCtxBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

func (b *blockingCtxBody) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// TestPostStreamCancelledDuringPreflightReportsAttemptUnknown verifies that
// cancelling ctx while PreflightStream blocks on reader.Read causes PostStream
// to return context.Canceled, close resp.Body, and report AttemptUnknown.
func TestPostStreamCancelledDuringPreflightReportsAttemptUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	entered := make(chan struct{})
	var body *blockingCtxBody
	client := &Client{
		Provider: "p",
		BaseURL:  "http://example.invalid",
		HTTP: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body = &blockingCtxBody{ctx: r.Context(), entered: entered}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       body,
					Request:    r,
				}, nil
			}),
		},
		Retry: RetryPolicy{MaxAttempts: 3},
	}

	var outcomes []AttemptResult
	ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		return func(r AttemptResult) error {
			outcomes = append(outcomes, r)
			return nil
		}, nil
	})

	go func() {
		<-entered
		cancel()
	}()

	gotBody, err := client.PostStream(ctx, "/stream", map[string]string{"k": "v"}, func(resp *http.Response) (StreamAccepted, *Error) {
		return PreflightStream(resp, "p", time.Minute, func(string) (bool, *Error) { return true, nil })
	})
	if gotBody != nil {
		_ = gotBody.Close()
		t.Fatal("PostStream returned a live body after cancellation during preflight")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var te *Error
	if !errors.As(err, &te) || te.Retryable() || te.Status != 0 {
		t.Fatalf("transport error = %+v, want non-retryable Status 0 cancelled error", te)
	}
	if body == nil || !body.isClosed() {
		t.Fatal("resp.Body was not closed after cancellation during preflight")
	}
	if len(outcomes) != 1 || outcomes[0].State != AttemptUnknown {
		t.Fatalf("outcomes = %+v, want single AttemptUnknown", outcomes)
	}
}

// TestPostStreamRechecksContextAfterAccept verifies that if ctx is cancelled
// by the time accept(resp) returns rejected == nil, PostStream closes
// accepted.Body, records AttemptUnknown, and returns context.Canceled.
func TestPostStreamRechecksContextAfterAccept(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tb := &trackingBody{r: strings.NewReader("data: hi\n\n")}
	client := &Client{
		Provider: "p",
		BaseURL:  "http://example.invalid",
		HTTP: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       tb,
					Request:    r,
				}, nil
			}),
		},
		Retry: RetryPolicy{MaxAttempts: 2},
	}

	var outcomes []AttemptResult
	ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		return func(r AttemptResult) error {
			outcomes = append(outcomes, r)
			return nil
		}, nil
	})

	gotBody, err := client.PostStream(ctx, "/stream", nil, func(resp *http.Response) (StreamAccepted, *Error) {
		cancel()
		return StreamAccepted{Body: resp.Body}, nil
	})
	if gotBody != nil {
		_ = gotBody.Close()
		t.Fatal("PostStream returned a live body when ctx was cancelled after accept")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !tb.isClosed() {
		t.Fatal("accepted.Body was not closed")
	}
	if len(outcomes) != 1 || outcomes[0].State != AttemptUnknown {
		t.Fatalf("outcomes = %+v, want single AttemptUnknown", outcomes)
	}
}

// TestSSENextHonorsCancellationBeforeDrainingBuffer verifies that SSE.Next
// checks ctx.Err() before draining buffered lines and releases its pooled buffer.
func TestSSENextHonorsCancellationBeforeDrainingBuffer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	payload := "data: first\n\ndata: second\n\ndata: [DONE]\n\n"
	s := NewSSE(io.NopCloser(strings.NewReader(payload)), "[DONE]").WithContext(ctx)
	defer func() { _ = s.Close() }()

	ev, err := s.Next()
	if err != nil || string(ev.Data) != "first" {
		t.Fatalf("first event = %q, err = %v", ev.Data, err)
	}
	cancel()

	if _, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("second Next() err = %v, want context.Canceled", err)
	}
	if s.reader != nil {
		t.Fatal("SSE reader buffer was not released after cancellation")
	}
}
