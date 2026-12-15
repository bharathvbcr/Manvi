package openaicompat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func TestInStreamErrorFrameWrappedAsTransportStreamFailure(t *testing.T) {
	// Deliver an opening content delta so preflight accepts the stream, followed
	// by an in-stream error chunk that must be decoded by stream.Next() and
	// wrapped as a *transport.Error with InStream() == true.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"prompt exceeds n_ctx (8192)\"}}\n\n")
	}))
	defer srv.Close()

	adapter := New(Options{
		Name:     "local",
		BaseURL:  srv.URL,
		Validate: func(llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	st, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatalf("Stream() unexpected error: %v", err)
	}
	defer func() { _ = st.Close() }()

	// First chunk is the accepted text delta.
	ch, err := st.Next()
	if err != nil || ch.Text != "hi" {
		t.Fatalf("first Next() = (%+v, %v), want text 'hi'", ch, err)
	}

	// Second chunk is the in-stream error frame.
	_, err = st.Next()
	if err == nil {
		t.Fatal("expected in-stream error on second Next()")
	}
	var te *transport.Error
	if !errors.As(err, &te) {
		t.Fatalf("expected *transport.Error, got %T (%v)", err, err)
	}
	if !te.InStream() {
		t.Fatal("expected te.InStream() == true")
	}
	if te.Retryable() {
		t.Fatal("expected context-length in-stream error to be non-retryable")
	}
	if !strings.Contains(te.Body, "context_length_exceeded") || !strings.Contains(te.Body, "8192") {
		t.Fatalf("unexpected error body: %q", te.Body)
	}

	// Subsequent Response() must return the same wrapped error.
	_, respErr := st.Response()
	if !errors.As(respErr, &te) || !te.InStream() {
		t.Fatalf("Response() error = %v, want *transport.Error with InStream()=true", respErr)
	}
}

func TestOpenAICompatProbeRuntimeContext(t *testing.T) {
	t.Run("disabled by default for hosted adapters", func(t *testing.T) {
		probed := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			probed = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":16384}}`))
		}))
		defer srv.Close()

		adapter := New(Options{
			Name:     "hosted",
			BaseURL:  srv.URL + "/v1",
			Validate: func(llm.Request) error { return nil },
			Header:   func() (http.Header, error) { return http.Header{}, nil },
		})
		if n, ok := adapter.ProbeRuntimeContext(context.Background(), "m"); ok || n != 0 {
			t.Fatalf("ProbeRuntimeContext = (%d, %v), want (0, false)", n, ok)
		}
		if probed {
			t.Fatal("expected no HTTP probe when EnableRuntimeContextProbe is false")
		}
	})

	t.Run("reads llama.cpp /props n_ctx when enabled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/props" {
				_, _ = io.WriteString(w, `{"default_generation_settings":{"n_ctx":16384}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		adapter := New(Options{
			Name:                      "local",
			BaseURL:                   srv.URL + "/v1",
			Validate:                  func(llm.Request) error { return nil },
			Header:                    func() (http.Header, error) { return http.Header{}, nil },
			EnableRuntimeContextProbe: true,
		})
		n, ok := adapter.ProbeRuntimeContext(context.Background(), "qwen")
		if !ok || n != 16384 {
			t.Fatalf("ProbeRuntimeContext = (%d, %v), want (16384, true)", n, ok)
		}
	})

	t.Run("degrades silently on 404 or timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		adapter := New(Options{
			Name:                      "local",
			BaseURL:                   srv.URL + "/v1",
			Validate:                  func(llm.Request) error { return nil },
			Header:                    func() (http.Header, error) { return http.Header{}, nil },
			EnableRuntimeContextProbe: true,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if n, ok := adapter.ProbeRuntimeContext(ctx, "qwen"); ok || n != 0 {
			t.Fatalf("ProbeRuntimeContext on timeout = (%d, %v), want (0, false)", n, ok)
		}
	})
}
