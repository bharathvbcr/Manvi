package gemini

import (
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

type failingReadCloser struct {
	prefix *strings.Reader
	err    error
}

func (r *failingReadCloser) Read(p []byte) (int, error) {
	if r.prefix.Len() > 0 {
		n, _ := r.prefix.Read(p)
		if n > 0 {
			return n, nil
		}
	}
	return 0, r.err
}

func (r *failingReadCloser) Close() error { return nil }

func TestMidStreamErrorFrameClassification(t *testing.T) {
	cases := []struct {
		name          string
		wireError     string
		wantRetryable bool
		wantMarker    bool
	}{
		{
			name:          "transient overload error frame is retryable in-stream",
			wireError:     `{"event_type":"error","error":{"message":"gemini-3.7-flash is currently experiencing high demand","code":"invalid_request"}}`,
			wantRetryable: true,
		},
		{
			name:          "context-length error frame is non-retryable in-stream",
			wireError:     `{"event_type":"error","error":{"message":"The input token count exceeds the maximum context window","code":"invalid_request"}}`,
			wantRetryable: false,
			wantMarker:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := createdFrame + textFrame + "event: error\ndata: " + tc.wireError + "\n\n"
			server, calls := flakyServer(t, 0, body)
			adapter := New(server.URL, adaptertest.Secret("k"))
			adapter.client.Retry.BaseDelay = 0
			stream, err := adapter.Stream(adaptertest.Ctx(), request())
			if err != nil {
				t.Fatalf("Stream failed during preflight: %v", err)
			}
			defer func() { _ = stream.Close() }()

			_, _, err = adaptertest.Drain(stream)
			if err == nil {
				t.Fatal("expected mid-stream error, got nil")
			}
			if got := atomic.LoadInt32(calls); got != 1 {
				t.Fatalf("preflight calls = %d, want 1", got)
			}
			var te *transport.Error
			if !errors.As(err, &te) {
				t.Fatalf("err = %T (%v), want *transport.Error", err, err)
			}
			if te.Retryable() != tc.wantRetryable {
				t.Errorf("Retryable() = %v, want %v (err=%v)", te.Retryable(), tc.wantRetryable, err)
			}
			if !te.InStream() {
				t.Errorf("InStream() = false, want true (err=%v)", err)
			}
			if tc.wantMarker && !transport.HasContextLengthMarker(te.Body) {
				t.Errorf("Body = %q, want context-length marker", te.Body)
			}
		})
	}
}

func TestPreflightContextLengthErrorIsNotRetried(t *testing.T) {
	const overflowFrame = createdFrame + `event: error
data: {"event_type":"error","error":{"message":"prompt is too long and exceeds the context window","code":"invalid_request"}}

`
	server, calls := flakyServer(t, 0, overflowFrame)
	adapter := New(server.URL, adaptertest.Secret("k"))
	adapter.client.Retry.BaseDelay = 0
	_, err := adapter.Stream(adaptertest.Ctx(), request())
	if err == nil {
		t.Fatal("expected context-length error, got nil")
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("calls = %d, want 1 (context-length error must not be retried during preflight)", got)
	}
	var te *transport.Error
	if !errors.As(err, &te) || te.Retryable() || !te.InStream() {
		t.Fatalf("err = %#v, want non-retryable in-stream *transport.Error", err)
	}
}

func TestMidStreamUnexpectedEOFIsRetryableInStreamError(t *testing.T) {
	body := &failingReadCloser{
		prefix: strings.NewReader(createdFrame + textFrame),
		err:    io.ErrUnexpectedEOF,
	}
	s := newStream(body, "gemini-3.7-flash", 100)
	defer func() { _ = s.Close() }()

	_, _, err := adaptertest.Drain(s)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var te *transport.Error
	if !errors.As(err, &te) {
		t.Fatalf("err = %T (%v), want *transport.Error", err, err)
	}
	if !te.Retryable() || !te.InStream() {
		t.Fatalf("Retryable()=%v, InStream()=%v; want true, true (err=%v)", te.Retryable(), te.InStream(), err)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("errors.Is(err, io.ErrUnexpectedEOF) = false; err=%v", err)
	}
}
