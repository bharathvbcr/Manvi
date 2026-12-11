package openaicompat

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const bufferedOpenAICompatSSE = `data: {"choices":[{"delta":{"content":"hello"}}]}

data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}

data: [DONE]

`

func TestStreamNextReturnsCanceledBeforeDrainingBufferedFrames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStream(ctx, io.NopCloser(strings.NewReader(bufferedOpenAICompatSSE)), "m", nil, Options{Name: "test"}, 100)
	defer func() { _ = s.Close() }()

	cancel()

	if chunk, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() = (%+v, %v), want context.Canceled", chunk, err)
	}
	if resp, err := s.Response(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Response() = (%+v, %v), want context.Canceled", resp, err)
	}
}

func TestStreamNextReturnsCanceledBeforeDrainingPendingChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStream(ctx, io.NopCloser(strings.NewReader(bufferedOpenAICompatSSE)), "m", nil, Options{Name: "test"}, 100)
	defer func() { _ = s.Close() }()
	s.pending = append(s.pending, llm.Chunk{Kind: llm.ChunkText, Text: "queued"})

	cancel()

	if chunk, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() with pending chunk = (%+v, %v), want context.Canceled", chunk, err)
	}
}

func TestStreamResponseReturnsCanceledAfterDrainingBufferedFrames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStream(ctx, io.NopCloser(strings.NewReader(bufferedOpenAICompatSSE)), "m", nil, Options{Name: "test"}, 100)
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
	s := newStream(nilCtx, io.NopCloser(strings.NewReader(bufferedOpenAICompatSSE)), "m", nil, Options{Name: "test"}, 100)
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
