package gemini

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

const bufferedGeminiSSE = `event: interaction.created
data: {"event_type":"interaction.created"}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"hello"}}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":" world"}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5}}}

data: [DONE]

`

func TestCancelledContextStopsBufferedNextAndResponse(t *testing.T) {
	t.Run("cancelled before Next drains buffered frames", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newStream(io.NopCloser(strings.NewReader(bufferedGeminiSSE)), "gemini-3.7-flash", 100)
		s.ctx = ctx
		s.sse.WithContext(ctx)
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
		s := newStream(io.NopCloser(strings.NewReader(bufferedGeminiSSE)), "gemini-3.7-flash", 100)
		s.ctx = ctx
		s.sse.WithContext(ctx)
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
