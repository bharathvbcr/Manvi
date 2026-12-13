package openaicompat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const bufferedOpenAISSE = `data: {"choices":[{"delta":{"role":"assistant","content":"hello"}}]}

data: {"choices":[{"delta":{"content":" world"}}]}

data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}

data: [DONE]

`

func TestCancelledContextStopsBufferedNextAndResponse(t *testing.T) {
	opts := Options{Name: "test", Validate: func(context.Context, llm.Request) error { return nil }}

	t.Run("cancelled before Next drains buffered frames", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newStream(io.NopCloser(strings.NewReader(bufferedOpenAISSE)), "m", nil, opts, 100).bindContext(ctx)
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

	t.Run("cancelled before Next drains pending chunks", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newStream(io.NopCloser(strings.NewReader(bufferedOpenAISSE)), "m", nil, opts, 100).bindContext(ctx)
		defer func() { _ = s.Close() }()

		s.pending = append(s.pending, llm.Chunk{Kind: llm.ChunkText, Text: "queued"})
		cancel()

		if _, err := s.Next(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Next with pending chunks after cancel = %v, want context.Canceled", err)
		}
	})

	t.Run("cancelled after EOF before Response", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newStream(io.NopCloser(strings.NewReader(bufferedOpenAISSE)), "m", nil, opts, 100).bindContext(ctx)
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

func TestStreamPassesContextToValidate(t *testing.T) {
	type ctxKey struct{}
	wantVal := "turn-42"
	var gotVal any
	var gotCtxErr error

	a := New(Options{
		Name:    "test",
		BaseURL: "http://127.0.0.1:1",
		Validate: func(ctx context.Context, _ llm.Request) error {
			gotVal = ctx.Value(ctxKey{})
			gotCtxErr = ctx.Err()
			return ctx.Err()
		},
		Header: func() (http.Header, error) { return http.Header{}, nil },
	})

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, wantVal))
	cancel()

	_, err := a.Stream(ctx, llm.Request{Model: "m"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream with cancelled ctx = %v, want context.Canceled", err)
	}
	if gotVal != wantVal {
		t.Fatalf("Validate received ctx value %v, want %v", gotVal, wantVal)
	}
	if !errors.Is(gotCtxErr, context.Canceled) {
		t.Fatalf("Validate saw ctx.Err() = %v, want context.Canceled", gotCtxErr)
	}
}
