package anthropic

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

const bufferedAnthropicSSE = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`

func TestCancelledContextStopsBufferedNextAndResponse(t *testing.T) {
	t.Run("cancelled before Next drains buffered frames", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newStream(io.NopCloser(strings.NewReader(bufferedAnthropicSSE)), "claude-opus-5-5", 100).bindContext(ctx)
		defer func() { _ = s.Close() }()

		chunk, err := s.Next()
		if err != nil || chunk.Text != "hello" {
			t.Fatalf("first chunk = %+v, err = %v", chunk, err)
		}
		cancel()

		if _, err := s.Next(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Next after cancel = %v, want context.Canceled", err)
		}
		if _, err := s.Response(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Response after cancel = %v, want context.Canceled", err)
		}
	})

	t.Run("cancelled after EOF before Response", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newStream(io.NopCloser(strings.NewReader(bufferedAnthropicSSE)), "claude-opus-5-5", 100).bindContext(ctx)
		defer func() { _ = s.Close() }()

		for {
			_, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("unexpected error draining stream: %v", err)
			}
		}
		cancel()

		if _, err := s.Response(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Response after cancel = %v, want context.Canceled", err)
		}
	})
}
