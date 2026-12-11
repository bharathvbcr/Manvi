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

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`

func TestStreamNextReturnsCanceledBeforeDrainingBufferedFrames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStream(ctx, io.NopCloser(strings.NewReader(bufferedAnthropicSSE)), "claude-opus-5-5", 100)
	defer func() { _ = s.Close() }()

	cancel()

	if chunk, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() = (%+v, %v), want context.Canceled", chunk, err)
	}
	if resp, err := s.Response(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Response() = (%+v, %v), want context.Canceled", resp, err)
	}
}

func TestStreamResponseReturnsCanceledAfterDrainingBufferedFrames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStream(ctx, io.NopCloser(strings.NewReader(bufferedAnthropicSSE)), "claude-opus-5-5", 100)
	defer func() { _ = s.Close() }()

	for {
		_, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected Next() error before cancel: %v", err)
		}
	}

	cancel()

	if resp, err := s.Response(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Response() after cancel = (%+v, %v), want context.Canceled", resp, err)
	}
}

func TestNewStreamNilContextDefaultsToBackground(t *testing.T) {
	var nilCtx context.Context
	s := newStream(nilCtx, io.NopCloser(strings.NewReader(bufferedAnthropicSSE)), "claude-opus-5-5", 100)
	defer func() { _ = s.Close() }()

	for {
		_, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next() with nil ctx failed: %v", err)
		}
	}
	if _, err := s.Response(); err != nil {
		t.Fatalf("Response() with nil ctx failed: %v", err)
	}
}
