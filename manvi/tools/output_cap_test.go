package tools

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestPostExecuteTruncatesTextWithHeadTailAndClearsOnShown(t *testing.T) {
	r := NewRegistry(bus.New())
	var lines []string
	for i := range 400 {
		lines = append(lines, strings.Repeat("a", 80)+" line-"+string(rune('A'+(i%26))))
	}
	lines[0] = "HEAD_SENTINEL_LINE_000"
	lines[len(lines)-1] = "TAIL_SENTINEL_LINE_399"
	big := strings.Join(lines, "\n")

	var shown atomic.Int64
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_read_file", Description: "read"},
		Handler: func(context.Context, Call) Result {
			return Result{
				Text:    big,
				OnShown: func() { shown.Add(1) },
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const capBytes = 2048
	ctx := WithView(context.Background(), View{MaxBytes: capBytes})
	res, err := r.Run(ctx, Call{ID: "c1", Name: "devcouncil_read_file"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if len(res.Text) > capBytes {
		t.Errorf("truncated output len = %d, want <= %d", len(res.Text), capBytes)
	}
	if !utf8.ValidString(res.Text) {
		t.Error("truncated output is not valid UTF-8")
	}
	if !strings.Contains(res.Text, "HEAD_SENTINEL_LINE_000") {
		t.Error("head line was not preserved")
	}
	if !strings.Contains(res.Text, "TAIL_SENTINEL_LINE_399") {
		t.Error("tail line was not preserved")
	}
	if !strings.Contains(res.Text, "output truncated") {
		t.Errorf("missing truncation marker in %q", res.Text)
	}
	if !strings.Contains(res.Text, "offset and limit") || !strings.Contains(res.Text, "devcouncil_grep") {
		t.Errorf("missing read_file guidance in %q", res.Text)
	}
	if res.OnShown != nil {
		t.Error("OnShown must be nil after truncation")
	}
	if shown.Load() != 0 {
		t.Errorf("OnShown was invoked %d times", shown.Load())
	}
}

func TestPostExecuteTruncatesMultiByteTextOnRuneBoundary(t *testing.T) {
	r := NewRegistry(bus.New())
	// Single-line multi-byte text forces the rune-boundary fallback path.
	big := strings.Repeat("日本語テスト🔥", 500)
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "mcp_query", Description: "query"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: big}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const capBytes = 512
	res, err := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "mcp_query"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if len(res.Text) > capBytes {
		t.Errorf("len = %d, want <= %d", len(res.Text), capBytes)
	}
	if !utf8.ValidString(res.Text) {
		t.Fatal("truncated multi-byte output is not valid UTF-8")
	}
	for i, ch := range res.Text {
		if ch == utf8.RuneError {
			t.Fatalf("invalid rune at byte offset %d", i)
		}
	}
	if !strings.Contains(res.Text, "output truncated") {
		t.Errorf("missing truncation marker: %q", res.Text)
	}
}

func TestPostExecuteTruncatesContentBlocksPreservingImagesAndExclusion(t *testing.T) {
	r := NewRegistry(bus.New())
	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x01, 0x02}
	smallHeader := "summary header\n"
	largeBody := strings.Repeat("日本語のデータ行が続くテスト出力\n", 400)

	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "mcp_rich", Description: "rich"},
		Handler: func(context.Context, Call) Result {
			return Result{
				Content: llm.Content{
					llm.TextBlock{Text: smallHeader},
					llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
					llm.TextBlock{Text: largeBody},
				},
				OnShown: func() {},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const capBytes = 1024
	res, err := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "mcp_rich"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if res.Text != "" {
		t.Fatalf("mutual exclusion violated: Result.Text = %q while Result.Content is non-empty", res.Text)
	}
	if res.OnShown != nil {
		t.Error("OnShown must be nil after truncating Content")
	}
	if len(res.Content) != 3 {
		t.Fatalf("len(Content) = %d, want 3", len(res.Content))
	}

	tb0, ok := res.Content[0].(llm.TextBlock)
	if !ok || tb0.Text != smallHeader {
		t.Errorf("small header block was altered: %+v", res.Content[0])
	}
	img, ok := res.Content[1].(llm.ImageBlock)
	if !ok || img.MediaType != "image/png" || string(img.Data) != string(imgBytes) {
		t.Errorf("image block was not preserved intact: %+v", res.Content[1])
	}
	tb2, ok := res.Content[2].(llm.TextBlock)
	if !ok {
		t.Fatalf("third block is not TextBlock: %T", res.Content[2])
	}
	if !utf8.ValidString(tb2.Text) {
		t.Error("truncated TextBlock is not valid UTF-8")
	}
	if !strings.Contains(tb2.Text, "output truncated") {
		t.Errorf("truncated TextBlock missing omission marker: %q", tb2.Text)
	}
	totalText := len(tb0.Text) + len(tb2.Text)
	if totalText > capBytes {
		t.Errorf("total TextBlock bytes = %d, want <= %d", totalText, capBytes)
	}
}

func TestPostExecuteKeepsUntruncatedResultAndOnShownIntact(t *testing.T) {
	r := NewRegistry(bus.New())
	var called atomic.Int64
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "small", Description: "small"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: "hello world", OnShown: func() { called.Add(1) }}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := r.Run(WithView(context.Background(), View{MaxBytes: 4096}), Call{ID: "c1", Name: "small"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.IsError || res.Text != "hello world" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.OnShown == nil {
		t.Fatal("OnShown was cleared for an untruncated result")
	}
	res.OnShown()
	if called.Load() != 1 {
		t.Errorf("OnShown called %d times, want 1", called.Load())
	}
}

func TestPostExecuteScrubsAndEscapesAfterTruncation(t *testing.T) {
	r := NewRegistry(bus.New())
	const secret = "sk-secret-value-1234567890"
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, secret, "[REDACTED]")
	})
	if err := r.Register(Tool{
		Schema:     llm.ToolSchema{Name: "third_party_tool", Description: "ext"},
		ThirdParty: true,
		Handler: func(context.Context, Call) Result {
			return Result{Text: "first line " + secret + "\n" + strings.Repeat("filler line of text\n", 300) + "last line " + secret}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := r.Run(WithView(context.Background(), View{MaxBytes: 1024}), Call{ID: "c1", Name: "third_party_tool"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if strings.Contains(res.Text, secret) {
		t.Fatal("credential leaked after PostExecute truncation")
	}
	if !strings.Contains(res.Text, "[REDACTED]") {
		t.Errorf("expected scrubber placeholder in truncated output: %q", res.Text)
	}
	if !strings.Contains(res.Text, "output truncated") {
		t.Errorf("expected truncation marker in output: %q", res.Text)
	}
}
