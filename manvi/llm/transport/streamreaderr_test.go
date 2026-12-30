package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestStreamReadErrorPassThrough(t *testing.T) {
	if got := StreamReadError("anthropic", nil); got != nil {
		t.Fatalf("StreamReadError(nil) = %v, want nil", got)
	}

	cases := []struct {
		name string
		err  error
	}{
		{name: "io.EOF", err: io.EOF},
		{name: "context.Canceled", err: context.Canceled},
		{name: "wrapped context.Canceled", err: fmt.Errorf("read aborted: %w", context.Canceled)},
		{name: "context.DeadlineExceeded", err: context.DeadlineExceeded},
		{name: "ErrStalled", err: &ErrStalled{Idle: 2 * time.Minute}},
		{name: "ErrOversizedFrame", err: &ErrOversizedFrame{Limit: MaxFrameBytes}},
		{name: "ErrOversizedEvent", err: &ErrOversizedEvent{Limit: MaxEventBytes}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StreamReadError("anthropic", tc.err)
			if !errors.Is(got, tc.err) || got.Error() != tc.err.Error() {
				t.Fatalf("StreamReadError(%v) = %T (%v), want unchanged %T", tc.err, got, got, tc.err)
			}
			var te *Error
			if errors.As(got, &te) {
				t.Fatalf("pass-through error %v must not be wrapped in *Error", tc.err)
			}
		})
	}
}

func TestStreamReadErrorWrapsTransientIOErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "io.ErrUnexpectedEOF", err: io.ErrUnexpectedEOF},
		{name: "TCP reset", err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}},
		{name: "HTTP/2 stream reset", err: errors.New("stream error: stream ID 1; INTERNAL_ERROR")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StreamReadError("gemini", tc.err)
			var te *Error
			if !errors.As(got, &te) {
				t.Fatalf("StreamReadError(%v) = %T (%v), want *Error", tc.err, got, got)
			}
			if te.Provider != "gemini" {
				t.Errorf("Provider = %q, want %q", te.Provider, "gemini")
			}
			if !te.Retryable() {
				t.Errorf("Retryable() = false, want true")
			}
			if !te.InStream() {
				t.Errorf("InStream() = false, want true")
			}
			if !errors.Is(got, tc.err) {
				t.Errorf("errors.Is(got, %v) = false; Unwrap() = %v", tc.err, te.Unwrap())
			}
		})
	}
}
