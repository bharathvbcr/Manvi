package anthropic

import (
	"errors"
	"io"
	"strings"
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

func TestMidStreamEventErrorClassification(t *testing.T) {
	const prefix = startFrame + `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

`

	cases := []struct {
		name          string
		errType       string
		errMsg        string
		wantRetryable bool
		wantMarker    bool
	}{
		{
			name:          "overloaded_error is retryable in-stream",
			errType:       "overloaded_error",
			errMsg:        "Overloaded",
			wantRetryable: true,
		},
		{
			name:          "api_error is retryable in-stream",
			errType:       "api_error",
			errMsg:        "Internal server error",
			wantRetryable: true,
		},
		{
			name:          "invalid_request_error with context-length text is non-retryable in-stream",
			errType:       "invalid_request_error",
			errMsg:        "prompt is too long: 210000 tokens > 200000 maximum",
			wantRetryable: false,
			wantMarker:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := prefix + `event: error
data: {"type":"error","error":{"type":"` + tc.errType + `","message":"` + tc.errMsg + `"}}

`
			adapter, attempts := scripted(t, body)
			stream, err := adapter.Stream(adaptertest.Ctx(), request())
			if err != nil {
				t.Fatalf("Stream failed during preflight: %v", err)
			}
			defer func() { _ = stream.Close() }()

			err = drainNext(t, stream)
			if err == nil {
				t.Fatal("expected mid-stream error, got nil")
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("preflight attempts = %d, want 1", got)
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

func TestMidStreamUnexpectedEOFIsRetryableInStreamError(t *testing.T) {
	const prefix = startFrame + `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

`
	body := &failingReadCloser{
		prefix: strings.NewReader(prefix),
		err:    io.ErrUnexpectedEOF,
	}
	s := newStream(body, "claude-sonnet-4-5", 100)
	defer func() { _ = s.Close() }()

	err := drainNext(t, s)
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
	if _, rerr := s.Response(); !errors.As(rerr, &te) {
		t.Fatalf("Response() err = %T (%v), want *transport.Error", rerr, rerr)
	}
}
