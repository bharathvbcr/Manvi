package openaicompat

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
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

func TestMidStreamReadErrorsWrappedAsRetryableInStream(t *testing.T) {
	opts := Options{Name: "test-provider", Validate: func(llm.Request) error { return nil }}
	const prefix = `data: {"choices":[{"delta":{"role":"assistant","content":"partial"}}]}` + "\n\n"

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "io.ErrUnexpectedEOF",
			err:  io.ErrUnexpectedEOF,
		},
		{
			name: "TCP connection reset",
			err:  &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(&failingReadCloser{
				prefix: strings.NewReader(prefix),
				err:    tc.err,
			}, "m", nil, opts, 100)
			defer func() { _ = s.Close() }()

			chunk, err := s.Next()
			if err != nil || chunk.Text != "partial" {
				t.Fatalf("first chunk = %+v, err = %v", chunk, err)
			}

			_, err = s.Next()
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
			if !errors.Is(err, tc.err) {
				t.Fatalf("errors.Is(err, %v) = false; err=%v", tc.err, err)
			}
		})
	}
}

func TestMidStreamNonRetryableSSEErrorsPassThroughUnchanged(t *testing.T) {
	opts := Options{Name: "test-provider", Validate: func(llm.Request) error { return nil }}

	t.Run("ErrOversizedFrame", func(t *testing.T) {
		oversizedLine := "data: " + strings.Repeat("a", transport.MaxFrameBytes+64) + "\n\n"
		s := newStream(io.NopCloser(strings.NewReader(oversizedLine)), "m", nil, opts, 100)
		defer func() { _ = s.Close() }()

		_, err := s.Next()
		var of *transport.ErrOversizedFrame
		if !errors.As(err, &of) {
			t.Fatalf("err = %T (%v), want *transport.ErrOversizedFrame", err, err)
		}
		var te *transport.Error
		if errors.As(err, &te) {
			t.Fatalf("ErrOversizedFrame must not be wrapped in *transport.Error, got %#v", te)
		}
	})

	t.Run("ErrOversizedEvent", func(t *testing.T) {
		// Multiple legal-length lines whose combined data exceeds MaxEventBytes.
		line := "data: " + strings.Repeat("x", 32*1024) + "\n"
		var b strings.Builder
		for b.Len() <= transport.MaxEventBytes+64*1024 {
			b.WriteString(line)
		}
		b.WriteString("\n")
		s := newStream(io.NopCloser(strings.NewReader(b.String())), "m", nil, opts, 100)
		defer func() { _ = s.Close() }()

		_, err := s.Next()
		var oe *transport.ErrOversizedEvent
		if !errors.As(err, &oe) {
			t.Fatalf("err = %T (%v), want *transport.ErrOversizedEvent", err, err)
		}
		var te *transport.Error
		if errors.As(err, &te) {
			t.Fatalf("ErrOversizedEvent must not be wrapped in *transport.Error, got %#v", te)
		}
	})

	t.Run("context.Canceled", func(t *testing.T) {
		const prefix = `data: {"choices":[{"delta":{"role":"assistant","content":"partial"}}]}` + "\n\n"
		s := newStream(&failingReadCloser{
			prefix: strings.NewReader(prefix),
			err:    context.Canceled,
		}, "m", nil, opts, 100)
		defer func() { _ = s.Close() }()

		if _, err := s.Next(); err != nil {
			t.Fatalf("first Next: %v", err)
		}
		_, err := s.Next()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		var te *transport.Error
		if errors.As(err, &te) {
			t.Fatalf("context.Canceled must not be wrapped in *transport.Error, got %#v", te)
		}
	})
}
