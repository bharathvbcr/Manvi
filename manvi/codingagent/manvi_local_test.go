package codingagent

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type fakeLocalProvider struct {
	name    string
	replies []string
	calls   int
}

func (f *fakeLocalProvider) Name() string { return f.name }

func (f *fakeLocalProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		ContextWindow:   32768,
		MaxOutputTokens: 4096,
	}, true
}

func (f *fakeLocalProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	idx := f.calls
	f.calls++
	text := "hello from local model"
	if idx < len(f.replies) {
		text = f.replies[idx]
	}
	parts := strings.Split(text, " ")
	chunks := make([]llm.Chunk, 0, len(parts))
	for i, part := range parts {
		chunk := part
		if i > 0 {
			chunk = " " + part
		}
		chunks = append(chunks, llm.Chunk{Kind: llm.ChunkText, Text: chunk})
	}
	return &fakeLocalStream{
		chunks: chunks,
		text:   text,
	}, nil
}

type fakeLocalStream struct {
	chunks []llm.Chunk
	pos    int
	text   string
}

func (s *fakeLocalStream) Next() (llm.Chunk, error) {
	if s.pos >= len(s.chunks) {
		return llm.Chunk{}, io.EOF
	}
	ch := s.chunks[s.pos]
	s.pos++
	return ch, nil
}

func (s *fakeLocalStream) Response() (llm.Response, error) {
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: s.text}},
		},
		StopReason: llm.StopEndTurn,
	}, nil
}

func (s *fakeLocalStream) Close() error { return nil }

func TestManviProviderIsAdvertisedAndContinuable(t *testing.T) {
	if !IsManagedProvider("manvi") {
		t.Fatalf("expected manvi to be in ManagedProviders (%v)", ManagedProviders)
	}
	if !slices.Contains(ContinuableProviders, "manvi") {
		t.Fatalf("expected manvi to be in ContinuableProviders (%v)", ContinuableProviders)
	}
}

func TestManviSessionStreamsTextDeltasAndSupportsContinuation(t *testing.T) {
	dir := t.TempDir()
	prov := &fakeLocalProvider{
		name:    "local-ollama",
		replies: []string{"first turn answer", "second turn followup"},
	}

	sess, err := StartManviWithProvider(context.Background(), Options{
		Provider: "manvi",
		Cwd:      dir,
		Mode:     "inspect",
		Model:    "qwen2.5-coder:7b",
	}, prov, "qwen2.5-coder:7b")
	if err != nil {
		t.Fatalf("StartManviWithProvider: %v", err)
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	eff := sess.Effective()
	if eff.Model != "qwen2.5-coder:7b" || eff.ModelProvider != "local-ollama" {
		t.Fatalf("unexpected effective metadata: %+v", eff)
	}
	if eff.Thread.ID == "" {
		t.Fatalf("expected non-empty thread ID")
	}

	if err := sess.StartTurn(context.Background(), "explain main.go"); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var buf strings.Builder
	var status string
	for {
		ev, err := sess.Next(context.Background())
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		buf.WriteString(ev.Text)
		if ev.Status != "" {
			status = ev.Status
			break
		}
	}
	if status != "completed" {
		t.Fatalf("turn 1 status = %q, want completed", status)
	}
	if got := buf.String(); got != "first turn answer" {
		t.Fatalf("turn 1 text = %q, want %q", got, "first turn answer")
	}

	if err := sess.ContinueTurn(context.Background(), "now summarize"); err != nil {
		t.Fatalf("ContinueTurn: %v", err)
	}

	buf.Reset()
	status = ""
	for {
		ev, err := sess.Next(context.Background())
		if err != nil {
			t.Fatalf("Next (turn 2): %v", err)
		}
		buf.WriteString(ev.Text)
		if ev.Status != "" {
			status = ev.Status
			break
		}
	}
	if status != "completed" {
		t.Fatalf("turn 2 status = %q, want completed", status)
	}
	if got := buf.String(); got != "second turn followup" {
		t.Fatalf("turn 2 text = %q, want %q", got, "second turn followup")
	}
}

func TestManviSessionRejectsInvalidMode(t *testing.T) {
	_, err := StartManviWithProvider(context.Background(), Options{
		Provider: "manvi",
		Cwd:      t.TempDir(),
		Mode:     "bogus-mode",
	}, &fakeLocalProvider{name: "local"}, "llama3")
	if err == nil {
		t.Fatal("expected error for invalid mode")
	}
}

func TestManviSessionCloseReturnsEOF(t *testing.T) {
	sess, err := StartManviWithProvider(context.Background(), Options{
		Provider: "manvi",
		Cwd:      t.TempDir(),
		Mode:     "inspect",
	}, &fakeLocalProvider{name: "local"}, "llama3")
	if err != nil {
		t.Fatalf("StartManviWithProvider: %v", err)
	}
	exit, err := sess.Close()
	if err != nil || !exit.Reaped {
		t.Fatalf("Close = (%+v, %v), want reaped nil", exit, err)
	}
	_, err = sess.Next(context.Background())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Next after Close = %v, want io.EOF", err)
	}
}
