package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSSENextStopsOnCancelledContextWithBufferedEvents: a bound context ends the
// stream even though the next event is already sitting in the buffer.
func TestSSENextStopsOnCancelledContextWithBufferedEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSSE(io.NopCloser(strings.NewReader("data: one\n\ndata: two\n\ndata: three\n\n")), "").WithContext(ctx)
	defer func() { _ = s.Close() }()

	if ev, err := s.Next(); err != nil || string(ev.Data) != "one" {
		t.Fatalf("first event = %q, err = %v", ev.Data, err)
	}
	cancel()
	if _, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after cancel = %v, want context.Canceled", err)
	}
	if _, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("a settled stream changed its answer: %v", err)
	}
}

// TestPostStreamCancelledDuringAcceptIsNotAccepted: the context ends while the
// accept callback reads the response. The stream must not be handed back, and
// the attempt must not be recorded as accepted.
func TestPostStreamCancelledDuringAcceptIsNotAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: hi\n\n")
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var outcomes []AttemptResult
	ctx = WithAttemptGate(ctx, func(context.Context, AttemptInfo) (func(AttemptResult) error, error) {
		return func(r AttemptResult) error { outcomes = append(outcomes, r); return nil }, nil
	})
	body, err := fastClient(t, srv.URL).PostStream(ctx, "/x", nil, func(resp *http.Response) (StreamAccepted, *Error) {
		cancel()
		return StreamAccepted{Body: resp.Body}, nil
	})
	if err == nil {
		_ = body.Close()
		t.Fatal("PostStream handed back a stream for a cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(outcomes) != 1 || outcomes[0].State == AttemptAccepted {
		t.Fatalf("outcomes = %+v, want one attempt that is not accepted", outcomes)
	}
}
