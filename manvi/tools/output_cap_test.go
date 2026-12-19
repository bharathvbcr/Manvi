package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	res := r.Run(ctx, Call{ID: "c1", Name: "devcouncil_read_file"})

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
	res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "mcp_query"})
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
	res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "mcp_rich"})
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

	res := r.Run(WithView(context.Background(), View{MaxBytes: 4096}), Call{ID: "c1", Name: "small"})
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

	res := r.Run(WithView(context.Background(), View{MaxBytes: 1024}), Call{ID: "c1", Name: "third_party_tool"})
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

func TestPostExecuteJSONAwareTruncationPreservesMetadataAndHints(t *testing.T) {
	type testCase struct {
		name           string
		toolName       string
		payload        map[string]any
		arrayKey       string
		requiredKeys   []string
		hintSubstrings []string
	}

	grepMatches := make([]map[string]any, 0, 120)
	for i := range 120 {
		grepMatches = append(grepMatches, map[string]any{
			"path": fmt.Sprintf("pkg/module%03d/handler.go", i),
			"line": i + 1,
			"text": fmt.Sprintf("func HandleRequest%03d(ctx context.Context) error { return processNeedle(%d) }", i, i),
		})
	}
	findFiles := make([]string, 0, 200)
	for i := range 200 {
		findFiles = append(findFiles, fmt.Sprintf("internal/services/subsystem_%03d/component_%03d_implementation.go", i, i))
	}
	listEntries := make([]map[string]any, 0, 200)
	for i := range 200 {
		listEntries = append(listEntries, map[string]any{
			"name":   fmt.Sprintf("dir_%03d/file_%03d_source.go", i, i),
			"is_dir": i%10 == 0,
		})
	}

	cases := []testCase{
		{
			name:     "devcouncil_grep",
			toolName: "devcouncil_grep",
			payload: map[string]any{
				"pattern":              "processNeedle",
				"count":                len(grepMatches),
				"matches":              grepMatches,
				"files_searched":       420,
				"ignore_rules_applied": true,
				"truncated":            true,
				"limit":                len(grepMatches),
				"withheld": map[string]any{
					"files": []string{".env", "secrets/prod.key"},
					"rules": map[string]string{".env": "secret-file", "secrets/prod.key": "secret-file"},
					"note":  "2 file(s) under the searched path are withheld by the read gate",
				},
				"skipped": map[string]any{
					"too_large":            1,
					"binary":               3,
					"unreadable":           0,
					"unrepresentable_name": 0,
					"note":                 "4 file(s) were not searched, so this result does not cover them",
				},
				"note": "partial search coverage note",
			},
			arrayKey:       "matches",
			requiredKeys:   []string{"pattern", "count", "files_searched", "truncated", "limit", "withheld", "skipped", "note"},
			hintSubstrings: []string{"pattern", "path", "max_results"},
		},
		{
			name:     "devcouncil_find_files",
			toolName: "devcouncil_find_files",
			payload: map[string]any{
				"pattern":              "**/*.go",
				"path":                 ".",
				"count":                len(findFiles),
				"files":                findFiles,
				"files_considered":     200000,
				"ignore_rules_applied": true,
				"truncated":            true,
				"limit":                len(findFiles),
				"candidates_truncated": true,
				"skipped": map[string]any{
					"unreadable":           2,
					"unrepresentable_name": 1,
				},
				"note": "only the first 200000 files were considered, so this list may be incomplete",
			},
			arrayKey:       "files",
			requiredKeys:   []string{"pattern", "path", "count", "truncated", "limit", "candidates_truncated", "skipped", "note"},
			hintSubstrings: []string{"pattern", "path", "max_results"},
		},
		{
			name:     "devcouncil_list_dir",
			toolName: "devcouncil_list_dir",
			payload: map[string]any{
				"path":                 "internal",
				"count":                len(listEntries),
				"entries":              listEntries,
				"ignore_rules_applied": true,
				"truncated":            true,
				"limit":                len(listEntries),
				"files_listed":         len(listEntries),
				"note":                 "listing reached file cap",
			},
			arrayKey:       "entries",
			requiredKeys:   []string{"path", "count", "truncated", "limit", "note"},
			hintSubstrings: []string{"path", "recursive"},
		},
	}

	const capBytes = 2048
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) <= capBytes {
				t.Fatalf("test fixture too small: %d <= %d", len(raw), capBytes)
			}

			r := NewRegistry(bus.New())
			var shown atomic.Int64
			if err := r.Register(Tool{
				Schema: llm.ToolSchema{Name: tc.toolName, Description: tc.toolName},
				Handler: func(context.Context, Call) Result {
					return Result{
						Text:    string(raw),
						OnShown: func() { shown.Add(1) },
					}
				},
			}); err != nil {
				t.Fatal(err)
			}

			res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: tc.toolName})
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Text)
			}
			if len(res.Text) > capBytes {
				t.Fatalf("len(res.Text) = %d, want <= %d", len(res.Text), capBytes)
			}
			if !utf8.ValidString(res.Text) {
				t.Fatal("capped output is not valid UTF-8")
			}
			if !json.Valid([]byte(res.Text)) {
				t.Fatalf("capped output is not valid JSON: %q", res.Text)
			}
			if res.OnShown != nil {
				t.Error("OnShown must be nil after JSON truncation")
			}
			if shown.Load() != 0 {
				t.Errorf("OnShown was invoked %d times", shown.Load())
			}

			var got map[string]any
			if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
				t.Fatalf("unmarshal capped output: %v", err)
			}

			for _, key := range tc.requiredKeys {
				wantJSON, err := json.Marshal(tc.payload[key])
				if err != nil {
					t.Fatal(err)
				}
				gotVal, present := got[key]
				if !present {
					t.Errorf("missing preserved metadata key %q in %s", key, res.Text)
					continue
				}
				gotJSON, err := json.Marshal(gotVal)
				if err != nil {
					t.Fatal(err)
				}
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("metadata key %q altered: got %s, want %s", key, gotJSON, wantJSON)
				}
			}

			if trunc, _ := got["output_truncated"].(bool); !trunc {
				t.Errorf("expected output_truncated=true, got %v", got["output_truncated"])
			}
			if omittedItems, _ := got["output_omitted_items"].(float64); omittedItems <= 0 {
				t.Errorf("expected output_omitted_items > 0, got %v", got["output_omitted_items"])
			}
			if omittedBytes, _ := got["output_omitted_bytes"].(float64); omittedBytes <= 0 {
				t.Errorf("expected output_omitted_bytes > 0, got %v", got["output_omitted_bytes"])
			}
			hint, _ := got["output_truncation_hint"].(string)
			for _, sub := range tc.hintSubstrings {
				if !strings.Contains(hint, sub) {
					t.Errorf("output_truncation_hint %q missing %q", hint, sub)
				}
			}
			arr, ok := got[tc.arrayKey].([]any)
			if !ok {
				t.Fatalf("expected %q to remain a JSON array, got %T", tc.arrayKey, got[tc.arrayKey])
			}
			if len(arr) == 0 {
				t.Errorf("expected at least 1 whole item kept in %q under %d byte budget", tc.arrayKey, capBytes)
			}
		})
	}
}

func TestPostExecuteJSONAwareTruncationNestedCodeGraphAndInspect(t *testing.T) {
	exploreRaw, err := os.ReadFile(filepath.Join("..", "devcouncil", "testdata", "devmap_explore_real.json"))
	if err != nil {
		t.Fatalf("read devmap_explore_real.json: %v", err)
	}

	codeResp := map[string]any{
		"answer":            json.RawMessage(exploreRaw),
		"answer_is_partial": true,
		"completeness": map[string]any{
			"reasons": []string{"truncated", "walk_incomplete"},
		},
		"degraded":         []string{"code graph answer was truncated"},
		"index_generation": 7,
		"kind":             "explore",
		"shared_envelope": map[string]any{
			"source_freshness": map[string]any{
				"fresh":  nil,
				"reason": "whole-tree source freshness was not checked for this answer",
			},
		},
		"stale": true,
	}
	prettyCodeResp, err := json.MarshalIndent(codeResp, "", "  ")
	if err != nil {
		t.Fatalf("marshal codeQueryResponse: %v", err)
	}

	for _, capBytes := range []int{8192, 4096, 1024} {
		t.Run(fmt.Sprintf("devcouncil_code_%dB", capBytes), func(t *testing.T) {
			r := NewRegistry(bus.New())
			var shown atomic.Int64
			if err := r.Register(Tool{
				Schema: llm.ToolSchema{Name: "devcouncil_code", Description: "code"},
				Handler: func(context.Context, Call) Result {
					return Result{
						Text:    string(prettyCodeResp),
						OnShown: func() { shown.Add(1) },
					}
				},
			}); err != nil {
				t.Fatal(err)
			}

			res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "devcouncil_code"})
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Text)
			}
			if len(res.Text) > capBytes {
				t.Fatalf("len(res.Text) = %d, want <= %d", len(res.Text), capBytes)
			}
			if !utf8.ValidString(res.Text) {
				t.Fatal("capped output is not valid UTF-8")
			}
			if !json.Valid([]byte(res.Text)) {
				t.Fatalf("capped output is not valid JSON: %q", res.Text)
			}
			if res.OnShown != nil {
				t.Error("OnShown must be nil after JSON truncation")
			}
			if shown.Load() != 0 {
				t.Errorf("OnShown was invoked %d times", shown.Load())
			}

			// Determinism: second call produces byte-identical output.
			res2 := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c2", Name: "devcouncil_code"})
			if res2.Text != res.Text {
				t.Fatalf("capped output is not deterministic")
			}

			var got map[string]any
			if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
				t.Fatalf("unmarshal capped output: %v", err)
			}
			for _, key := range []string{"answer_is_partial", "completeness", "kind", "stale", "shared_envelope"} {
				wantJSON, err := json.Marshal(codeResp[key])
				if err != nil {
					t.Fatal(err)
				}
				gotVal, present := got[key]
				if !present {
					t.Errorf("missing preserved key %q in %s", key, res.Text)
					continue
				}
				gotJSON, err := json.Marshal(gotVal)
				if err != nil {
					t.Fatal(err)
				}
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("key %q altered: got %s, want %s", key, gotJSON, wantJSON)
				}
			}
			if trunc, _ := got["output_truncated"].(bool); !trunc {
				t.Errorf("expected output_truncated=true, got %v", got["output_truncated"])
			}
			if omittedBytes, _ := got["output_omitted_bytes"].(float64); omittedBytes <= 0 {
				t.Errorf("expected output_omitted_bytes > 0, got %v", got["output_omitted_bytes"])
			}
			hint, _ := got["output_truncation_hint"].(string)
			for _, sub := range []string{"query", "targets", "depth", "budget"} {
				if !strings.Contains(hint, sub) {
					t.Errorf("devcouncil_code hint %q missing %q", hint, sub)
				}
			}
			ans, ok := got["answer"].(map[string]any)
			if !ok {
				t.Fatalf("expected answer to remain a JSON object, got %T", got["answer"])
			}
			if capBytes >= 4096 && len(ans) == 0 {
				t.Errorf("expected non-empty shrunk answer at %dB cap, got empty {}", capBytes)
			}
		})
	}

	t.Run("devcouncil_code_extended", func(t *testing.T) {
		writers := make([]map[string]any, 0, 80)
		for i := range 80 {
			writers = append(writers, map[string]any{
				"file":   fmt.Sprintf("pkg/mod_%02d/state.go", i),
				"symbol": fmt.Sprintf("pkg/mod_%02d/state.go::UpdateState%02d", i, i),
				"source": strings.Repeat("日本語コード行 := update()\n", 8),
			})
		}
		extResp := map[string]any{
			"answer": map[string]any{
				"symbol":           "pkg/state.go::Counter",
				"writers":          writers,
				"truncated":        true,
				"unrecorded_sites": 2,
			},
			"answer_is_partial": true,
			"completeness":      map[string]any{"reasons": []string{"truncated", "unrecorded_sites"}},
			"kind":              "writers",
		}
		raw, err := json.MarshalIndent(extResp, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		r := NewRegistry(bus.New())
		if err := r.Register(Tool{
			Schema: llm.ToolSchema{Name: "devcouncil_code_extended", Description: "ext"},
			Handler: func(context.Context, Call) Result {
				return Result{Text: string(raw)}
			},
		}); err != nil {
			t.Fatal(err)
		}
		const capBytes = 2048
		res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "devcouncil_code_extended"})
		if len(res.Text) > capBytes || !utf8.ValidString(res.Text) || !json.Valid([]byte(res.Text)) {
			t.Fatalf("invalid capped output (len=%d): %q", len(res.Text), res.Text)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
			t.Fatal(err)
		}
		if trunc, _ := got["output_truncated"].(bool); !trunc {
			t.Errorf("expected output_truncated=true, got %v", got["output_truncated"])
		}
		if omittedItems, _ := got["output_omitted_items"].(float64); omittedItems <= 0 {
			t.Errorf("expected output_omitted_items > 0, got %v", got["output_omitted_items"])
		}
		if omittedBytes, _ := got["output_omitted_bytes"].(float64); omittedBytes <= 0 {
			t.Errorf("expected output_omitted_bytes > 0, got %v", got["output_omitted_bytes"])
		}
		hint, _ := got["output_truncation_hint"].(string)
		for _, sub := range []string{"query", "file", "route", "limit", "depth", "budget"} {
			if !strings.Contains(hint, sub) {
				t.Errorf("devcouncil_code_extended hint %q missing %q", hint, sub)
			}
		}
		ans, _ := got["answer"].(map[string]any)
		if ans["truncated"] != true {
			t.Errorf("nested protected key truncated was not preserved: %v", ans)
		}
	})

	t.Run("devcouncil_dev_inspect", func(t *testing.T) {
		gaps := make([]map[string]any, 0, 80)
		for i := range 80 {
			gaps = append(gaps, map[string]any{
				"task_id": fmt.Sprintf("TASK-%03d", i),
				"summary": fmt.Sprintf("missing test coverage for subsystem %03d with details %s", i, strings.Repeat("detail ", 10)),
			})
		}
		inspectResp := map[string]any{
			"binary":    "/usr/local/bin/devcouncil",
			"section":   "gaps",
			"exit_code": 0,
			"degraded":  []string{"dev_inspect: stderr truncated"},
			"devcouncil": map[string]any{
				"project": "manvi",
				"gaps":    gaps,
			},
		}
		raw, err := json.Marshal(inspectResp)
		if err != nil {
			t.Fatal(err)
		}
		r := NewRegistry(bus.New())
		if err := r.Register(Tool{
			Schema: llm.ToolSchema{Name: "devcouncil_dev_inspect", Description: "inspect"},
			Handler: func(context.Context, Call) Result {
				return Result{Text: string(raw)}
			},
		}); err != nil {
			t.Fatal(err)
		}
		for _, capBytes := range []int{4096, 1024} {
			t.Run(fmt.Sprintf("%dB", capBytes), func(t *testing.T) {
				res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "devcouncil_dev_inspect"})
				if len(res.Text) > capBytes {
					t.Fatalf("len(res.Text) = %d, want <= %d", len(res.Text), capBytes)
				}
				if !utf8.ValidString(res.Text) || !json.Valid([]byte(res.Text)) {
					t.Fatalf("expected valid UTF-8 JSON, got %q", res.Text)
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
					t.Fatal(err)
				}
				if got["binary"] != "/usr/local/bin/devcouncil" {
					t.Errorf("binary altered: %v", got["binary"])
				}
				if got["section"] != "gaps" {
					t.Errorf("section altered: %v", got["section"])
				}
				if ec, ok := got["exit_code"].(float64); !ok || ec != 0 {
					t.Errorf("exit_code altered: %v", got["exit_code"])
				}
				degraded, ok := got["degraded"].([]any)
				if !ok || len(degraded) != 1 || degraded[0] != "dev_inspect: stderr truncated" {
					t.Errorf("degraded not preserved: %v", got["degraded"])
				}
				if trunc, _ := got["output_truncated"].(bool); !trunc {
					t.Errorf("expected output_truncated=true, got %v", got["output_truncated"])
				}
				if omittedBytes, _ := got["output_omitted_bytes"].(float64); omittedBytes <= 0 {
					t.Errorf("expected output_omitted_bytes > 0, got %v", got["output_omitted_bytes"])
				}
				hint, _ := got["output_truncation_hint"].(string)
				for _, sub := range []string{"section", "task_id"} {
					if !strings.Contains(hint, sub) {
						t.Errorf("devcouncil_dev_inspect hint %q missing %q", hint, sub)
					}
				}
			})
		}
	})

	t.Run("deeply_nested_payload_bounded", func(t *testing.T) {
		node := map[string]any{"leaf": strings.Repeat("日本語データ", 400)}
		for range 14 {
			node = map[string]any{"nested": node}
		}
		payload := map[string]any{
			"kind":   "explore",
			"answer": node,
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := NewRegistry(bus.New())
		if err := r.Register(Tool{
			Schema: llm.ToolSchema{Name: "devcouncil_code", Description: "code"},
			Handler: func(context.Context, Call) Result {
				return Result{Text: string(raw)}
			},
		}); err != nil {
			t.Fatal(err)
		}
		const capBytes = 512
		res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "devcouncil_code"})
		if len(res.Text) > capBytes || !utf8.ValidString(res.Text) || !json.Valid([]byte(res.Text)) {
			t.Fatalf("deeply nested payload failed capping (len=%d): %q", len(res.Text), res.Text)
		}
	})
}

func TestPostExecuteJSONAwareTruncationGenericObjectAndStringField(t *testing.T) {
	r := NewRegistry(bus.New())
	payload := map[string]any{
		"degraded": []string{"partial capture"},
		"status":   "ok",
		"output":   strings.Repeat("日本語ログ行: processing item\n", 300),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "mcp_custom_tool", Description: "custom"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: string(raw)}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const capBytes = 1024
	res := r.Run(WithView(context.Background(), View{MaxBytes: capBytes}), Call{ID: "c1", Name: "mcp_custom_tool"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if len(res.Text) > capBytes {
		t.Fatalf("len = %d, want <= %d", len(res.Text), capBytes)
	}
	if !utf8.ValidString(res.Text) || !json.Valid([]byte(res.Text)) {
		t.Fatalf("expected valid UTF-8 JSON, got %q", res.Text)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
		t.Fatal(err)
	}
	if got["status"] != "ok" {
		t.Errorf("status lost: %v", got["status"])
	}
	degraded, ok := got["degraded"].([]any)
	if !ok || len(degraded) != 1 || degraded[0] != "partial capture" {
		t.Errorf("degraded not preserved: %v", got["degraded"])
	}
	if trunc, _ := got["output_truncated"].(bool); !trunc {
		t.Errorf("expected output_truncated=true, got %v", got["output_truncated"])
	}
	if omittedBytes, _ := got["output_omitted_bytes"].(float64); omittedBytes <= 0 {
		t.Errorf("expected output_omitted_bytes > 0, got %v", got["output_omitted_bytes"])
	}
}

func TestPostExecuteJSONTinyBudgetFallsBackCleanly(t *testing.T) {
	r := NewRegistry(bus.New())
	payload := map[string]any{
		"pattern":   "foo",
		"matches":   []string{"a.go", "b.go", "c.go"},
		"truncated": true,
		"note":      strings.Repeat("important completeness note ", 10),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_grep", Description: "grep"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: string(raw), OnShown: func() {}}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const tinyCap = 64
	res := r.Run(WithView(context.Background(), View{MaxBytes: tinyCap}), Call{ID: "c1", Name: "devcouncil_grep"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if len(res.Text) > tinyCap {
		t.Fatalf("len = %d, want <= %d", len(res.Text), tinyCap)
	}
	if !utf8.ValidString(res.Text) {
		t.Fatal("fallback output is not valid UTF-8")
	}
	if res.OnShown != nil {
		t.Error("OnShown must be nil after fallback truncation")
	}
}

func TestPostExecuteUntruncatedJSONRemainsByteIdentical(t *testing.T) {
	r := NewRegistry(bus.New())
	original := `{"count":2,"matches":["a","b"],"pattern":"foo","truncated":false}`
	var called atomic.Int64
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_grep", Description: "grep"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: original, OnShown: func() { called.Add(1) }}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res := r.Run(WithView(context.Background(), View{MaxBytes: 4096}), Call{ID: "c1", Name: "devcouncil_grep"})
	if res.Text != original {
		t.Fatalf("untruncated JSON modified:\ngot:  %q\nwant: %q", res.Text, original)
	}
	if res.OnShown == nil {
		t.Fatal("OnShown cleared for untruncated JSON")
	}
	res.OnShown()
	if called.Load() != 1 {
		t.Errorf("OnShown called %d times, want 1", called.Load())
	}
}

func TestPostExecuteJSONTruncationRunsBeforeScrubbing(t *testing.T) {
	r := NewRegistry(bus.New())
	const secret = "sk-secret-value-1234567890"
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, secret, "[REDACTED]")
	})
	items := make([]string, 0, 100)
	for i := range 100 {
		items = append(items, fmt.Sprintf("item-%03d-%s", i, secret))
	}
	raw, err := json.Marshal(map[string]any{
		"items": items,
		"note":  "contains " + secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Tool{
		Schema:     llm.ToolSchema{Name: "third_party_json", Description: "ext"},
		ThirdParty: true,
		Handler: func(context.Context, Call) Result {
			return Result{Text: string(raw)}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res := r.Run(WithView(context.Background(), View{MaxBytes: 1024}), Call{ID: "c1", Name: "third_party_json"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if strings.Contains(res.Text, secret) {
		t.Fatal("credential leaked after JSON-aware PostExecute truncation")
	}
	if !strings.Contains(res.Text, "[REDACTED]") {
		t.Errorf("expected scrubber placeholder in truncated JSON output: %q", res.Text)
	}
}

func TestOutputCapNestedObjectEnvelope(t *testing.T) {
	items := make([]map[string]any, 0, 120)
	for i := range 120 {
		items = append(items, map[string]any{
			"name": fmt.Sprintf("Sym_%03d_日本語🔥", i),
			"doc":  strings.Repeat("詳細説明", 10),
		})
	}
	raw, err := json.Marshal(map[string]any{
		"index_notice":      "DevMap index generation 9 is stale relative to the checkout",
		"index_generation":  9,
		"stale":             true,
		"withheld":          3,
		"answer_is_partial": true,
		"answer": map[string]any{
			"path":    "pkg/big.go",
			"symbols": items,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const capBytes = 2048
	if len(raw) <= capBytes {
		t.Fatalf("fixture len=%d, want > %d", len(raw), capBytes)
	}

	out, truncated := CapTextToBytes("review_devmap_outline", string(raw), capBytes)
	if !truncated {
		t.Fatal("expected truncated=true")
	}
	if len(out) > capBytes {
		t.Fatalf("len=%d, want <= %d", len(out), capBytes)
	}
	if !utf8.ValidString(out) || !json.Valid([]byte(out)) {
		t.Fatalf("expected valid UTF-8 JSON, got %q", out)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if trunc, _ := got["output_truncated"].(bool); !trunc {
		t.Errorf("expected output_truncated=true, got %v", got["output_truncated"])
	}
	if stale, _ := got["stale"].(bool); !stale {
		t.Errorf("expected stale=true, got %v", got["stale"])
	}
	if withheld, _ := got["withheld"].(float64); int(withheld) != 3 {
		t.Errorf("expected withheld=3, got %v", got["withheld"])
	}
	if gen, _ := got["index_generation"].(float64); int(gen) != 9 {
		t.Errorf("expected index_generation=9, got %v", got["index_generation"])
	}
	if notice, _ := got["index_notice"].(string); !strings.Contains(notice, "stale") {
		t.Errorf("expected index_notice preserved, got %q", notice)
	}
	ans, ok := got["answer"].(map[string]any)
	if !ok {
		t.Fatalf("expected answer to remain a JSON object, got %T", got["answer"])
	}
	syms, ok := ans["symbols"].([]any)
	if !ok || len(syms) == 0 || len(syms) >= len(items) {
		t.Errorf("expected answer.symbols to be trimmed to a non-empty subset, got len=%d", len(syms))
	}
}

// referenceTruncateHeadTail is the original strings.Split implementation used
// as an oracle to verify bit-for-bit parity of the span-based implementation.
func referenceTruncateHeadTail(text string, maxBytes int, marker func(omittedLines, omittedBytes int) string) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}
	lines := strings.Split(text, "\n")
	if len(lines) >= 8 {
		worstMarker := marker(len(lines), len(text))
		budget := maxBytes - len(worstMarker) - 1
		half := budget / 2
		var head []string
		usedHead := 0
		for _, ln := range lines {
			if usedHead+len(ln)+1 > half {
				break
			}
			head = append(head, ln)
			usedHead += len(ln) + 1
		}
		var tail []string
		usedTail := 0
		for i := len(lines) - 1; i >= len(head); i-- {
			if usedTail+len(lines[i])+1 > half {
				break
			}
			tail = append([]string{lines[i]}, tail...)
			usedTail += len(lines[i]) + 1
		}
		omittedLines := len(lines) - len(head) - len(tail)
		if omittedLines > 0 && len(head)+len(tail) > 0 {
			omittedBytes := 0
			for i := len(head); i < len(lines)-len(tail); i++ {
				omittedBytes += len(lines[i]) + 1
			}
			var b strings.Builder
			for _, ln := range head {
				b.WriteString(ln)
				b.WriteString("\n")
			}
			b.WriteString(marker(omittedLines, omittedBytes))
			b.WriteString("\n")
			for i, ln := range tail {
				b.WriteString(ln)
				if i < len(tail)-1 {
					b.WriteString("\n")
				}
			}
			if out := b.String(); len(out) < len(text) && len(out) <= maxBytes {
				return out, true
			}
		}
	}
	worstMarker := marker(0, len(text))
	keepBytes := maxBytes - len(worstMarker) - 1
	if keepBytes < 0 {
		keepBytes = 0
	}
	prefix := clipUTF8Bytes(text, keepBytes)
	omittedBytes := len(text) - len(prefix)
	actualMarker := marker(0, omittedBytes)
	var out string
	if prefix == "" {
		out = actualMarker
	} else {
		out = prefix + "\n" + actualMarker
	}
	if len(out) >= len(text) {
		return text, false
	}
	return out, true
}

func TestTruncateHeadTailSpanParity(t *testing.T) {
	markers := []struct {
		name string
		fn   func(omittedLines, omittedBytes int) string
	}{
		{
			name: "lines_only",
			fn: func(ol, _ int) string {
				return fmt.Sprintf("[%d line(s) omitted to fit the context window]", ol)
			},
		},
		{
			name: "lines_and_bytes",
			fn:   outputCapMarker("devcouncil_read_file"),
		},
	}

	inputs := []struct {
		name string
		text string
	}{
		{"empty", ""},
		{"single_line", strings.Repeat("abcdef", 100)},
		{"short_7_lines", "l1\nl2\nl3\nl4\nl5\nl6\nl7"},
		{"exact_8_lines_no_trailing_nl", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8"},
		{"exact_8_lines_trailing_nl", "l1\nl2\nl3\nl4\nl5\nl6\nl7\n"},
		{"many_lines_trailing_nl", strings.Repeat("src/pkg/file.go:123: matched line content\n", 80)},
		{"many_lines_no_trailing_nl", strings.TrimSuffix(strings.Repeat("src/pkg/file.go:123: matched line content\n", 80), "\n")},
		{"head_only_huge_last_line", "h1\nh2\nh3\nh4\nh5\nh6\nh7\n" + strings.Repeat("Z", 500)},
		{"tail_only_huge_first_line", strings.Repeat("A", 500) + "\nt1\nt2\nt3\nt4\nt5\nt6\nt7"},
		{"empty_lines", strings.Repeat("\n", 30) + "end"},
		{"multibyte_single_line", strings.Repeat("日本語テスト🔥", 100)},
		{"multibyte_multiline", strings.Repeat("日本語のログ行🔥: テスト出力\n", 40)},
	}

	budgets := []int{-1, 0, 10, 40, 80, 120, 200, 400, 1200}

	for _, mk := range markers {
		for _, in := range inputs {
			for _, budget := range budgets {
				got, gotTrunc := TruncateHeadTail(in.text, budget, mk.fn)
				want, wantTrunc := referenceTruncateHeadTail(in.text, budget, mk.fn)
				if got != want || gotTrunc != wantTrunc {
					t.Fatalf("marker=%s input=%s budget=%d:\n got: (%q, %v)\nwant: (%q, %v)",
						mk.name, in.name, budget, got, gotTrunc, want, wantTrunc)
				}
			}
		}
	}
}

func TestCapTextToBytesPreservesDevmapCompletenessKeys(t *testing.T) {
	// Make items smaller than the completeness arrays/objects so pickLargestShrinkField
	// would shrink completeness fields first unless they are in protectedJSONKeys.
	payload := map[string]any{
		"answer_is_partial": true,
		"answer": map[string]any{
			"complete": false,
			"unavailable": []map[string]any{
				{"kind": "impact_incomplete", "depth": 3, "reached": 40, "detail": strings.Repeat("a", 80)},
				{"kind": "git_unavailable", "reason": "shallow clone " + strings.Repeat("b", 80)},
			},
			"unattributed": []map[string]any{
				{"path": "config.yaml", "reason": map[string]any{"kind": "file_not_indexed", "note": strings.Repeat("c", 120)}},
			},
			"resolution": map[string]any{
				"Unavailable": map[string]any{"reason": "resolution pass skipped: " + strings.Repeat("d", 120)},
			},
			"presence": "NotInIndex",
			"walk_caveats": []map[string]any{
				{"kind": "seed_no_inbound", "message": "seed has no callers " + strings.Repeat("e", 120), "seed_count": 1},
			},
			"completeness_envelope": map[string]any{
				"schema_version":   1,
				"complete":         false,
				"walk_incomplete":  true,
				"truncated":        true,
				"degraded_reasons": []string{"depth_cap_" + strings.Repeat("f", 120)},
			},
			"excluded": map[string]any{
				"not_examined": 14,
				"exempt":       5,
				"languages":    []map[string]any{{"language": "python", "not_examined": 14, "note": strings.Repeat("g", 100)}},
			},
			"items": []map[string]any{
				{"qualified_name": "pkg/a.go::A", "body": strings.Repeat("x", 60)},
				{"qualified_name": "pkg/b.go::B", "body": strings.Repeat("y", 60)},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	// Cap just below full payload size so only items should be shrunk; if any
	// completeness key is unprotected, pickLargestShrinkField will shrink it instead.
	capBytes := len(raw) - 80
	capped, truncated := CapTextToBytes("review_devmap_impact", string(raw), capBytes)
	if !truncated {
		t.Fatalf("expected truncation for %d-byte payload under %d-byte cap", len(raw), capBytes)
	}
	if len(capped) > capBytes {
		t.Fatalf("capped length %d exceeds cap %d", len(capped), capBytes)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(capped), &got); err != nil {
		t.Fatalf("capped output is not valid JSON: %v\n%s", err, capped)
	}
	ans, ok := got["answer"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested answer object, got %T: %s", got["answer"], capped)
	}
	wantAnswer := payload["answer"].(map[string]any)
	for _, key := range []string{
		"complete",
		"unavailable",
		"unattributed",
		"resolution",
		"presence",
		"walk_caveats",
		"completeness_envelope",
		"excluded",
	} {
		if !protectedJSONKeys[key] {
			t.Errorf("key %q is missing from protectedJSONKeys", key)
		}
		wantJSON, err := json.Marshal(wantAnswer[key])
		if err != nil {
			t.Fatal(err)
		}
		gotVal, present := ans[key]
		if !present {
			t.Errorf("protected key %q was dropped under budget pressure", key)
			continue
		}
		gotJSON, err := json.Marshal(gotVal)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("protected key %q was altered under budget pressure:\n got: %s\nwant: %s", key, gotJSON, wantJSON)
		}
	}
}
