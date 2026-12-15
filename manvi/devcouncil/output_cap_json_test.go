package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestOutputCapJSONPreservesMetadataForSearchAndListingTools verifies that
// oversized JSON responses from devcouncil_grep, devcouncil_find_files, and
// devcouncil_list_dir stay valid JSON within View.MaxBytes, preserve withheld
// and skipped completeness signals, include tool-specific narrowing hints, and
// leave Result.OnShown nil.
func TestOutputCapJSONPreservesMetadataForSearchAndListingTools(t *testing.T) {
	f := newFixture(t)

	// Seed a withheld credential file and a binary file so devcouncil_grep
	// emits both withheld and skipped notices.
	writeRepoFile(t, f.root, ".env", "API_SECRET=super_secret_token_value\n")
	blobPath := filepath.Join(f.root, "src", "blob.bin")
	if err := os.MkdirAll(filepath.Dir(blobPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, append([]byte("jsonCapNeedle\n"), 0x00, 0x01, 0x02), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed enough matching source files to push grep, find_files, and list_dir
	// payloads well past the View.MaxBytes cap.
	for i := range 80 {
		rel := fmt.Sprintf("src/subsystem_%03d/component_%03d_handler.go", i, i)
		body := fmt.Sprintf("package subsystem_%03d\n\nfunc HandleComponent%03d() string { return %q }\n",
			i, i, fmt.Sprintf("jsonCapNeedle_value_%03d_%s", i, strings.Repeat("x", 40)))
		writeRepoFile(t, f.root, rel, body)
	}

	const capBytes = 2048
	viewCtx := tools.WithView(context.Background(), tools.View{MaxBytes: capBytes})

	runTool := func(t *testing.T, name string, args map[string]any) map[string]any {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res := f.pipe.Run(viewCtx, tools.Call{ID: llm.CallID("cap-" + name), Name: name, Arguments: rawArgs})
		if res.IsError {
			t.Fatalf("%s returned error: %s", name, res.Text)
		}
		if len(res.Text) > capBytes {
			t.Fatalf("%s len = %d, want <= %d", name, len(res.Text), capBytes)
		}
		if !utf8.ValidString(res.Text) {
			t.Fatalf("%s output is not valid UTF-8", name)
		}
		if !json.Valid([]byte(res.Text)) {
			t.Fatalf("%s output is not valid JSON: %q", name, res.Text)
		}
		if res.OnShown != nil {
			t.Fatalf("%s left OnShown non-nil after output cap", name)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
			t.Fatalf("%s unmarshal failed: %v", name, err)
		}
		if trunc, _ := payload["output_truncated"].(bool); !trunc {
			t.Errorf("%s missing output_truncated=true: %v", name, payload)
		}
		if omittedItems, _ := payload["output_omitted_items"].(float64); omittedItems <= 0 {
			t.Errorf("%s expected output_omitted_items > 0, got %v", name, payload["output_omitted_items"])
		}
		if omittedBytes, _ := payload["output_omitted_bytes"].(float64); omittedBytes <= 0 {
			t.Errorf("%s expected output_omitted_bytes > 0, got %v", name, payload["output_omitted_bytes"])
		}
		return payload
	}

	t.Run("devcouncil_grep", func(t *testing.T) {
		payload := runTool(t, "devcouncil_grep", map[string]any{
			"pattern":         "jsonCapNeedle",
			"max_results":     80,
			"include_ignored": true,
		})
		if got, _ := payload["pattern"].(string); got != "jsonCapNeedle" {
			t.Errorf("pattern = %q, want %q", got, "jsonCapNeedle")
		}
		withheld, ok := payload["withheld"].(map[string]any)
		if !ok {
			t.Fatalf("withheld metadata was dropped: %v", payload)
		}
		if note, _ := withheld["note"].(string); !strings.Contains(note, "withheld") {
			t.Errorf("withheld.note corrupted: %v", withheld)
		}
		skipped, ok := payload["skipped"].(map[string]any)
		if !ok {
			t.Fatalf("skipped metadata was dropped: %v", payload)
		}
		if bin, _ := skipped["binary"].(float64); bin < 1 {
			t.Errorf("skipped.binary = %v, want >= 1", skipped["binary"])
		}
		hint, _ := payload["output_truncation_hint"].(string)
		if !strings.Contains(hint, "pattern") || !strings.Contains(hint, "path") || !strings.Contains(hint, "max_results") {
			t.Errorf("unexpected grep narrowing hint: %q", hint)
		}
		matches, ok := payload["matches"].([]any)
		if !ok || len(matches) == 0 {
			t.Errorf("expected non-empty whole matches array, got %T (%v)", payload["matches"], payload["matches"])
		}
	})

	t.Run("devcouncil_find_files", func(t *testing.T) {
		payload := runTool(t, "devcouncil_find_files", map[string]any{
			"pattern":     "**/*.go",
			"max_results": 80,
		})
		if got, _ := payload["pattern"].(string); got != "**/*.go" {
			t.Errorf("pattern = %q, want %q", got, "**/*.go")
		}
		if got, _ := payload["path"].(string); got != "." {
			t.Errorf("path = %q, want %q", got, ".")
		}
		hint, _ := payload["output_truncation_hint"].(string)
		if !strings.Contains(hint, "pattern") || !strings.Contains(hint, "path") || !strings.Contains(hint, "max_results") {
			t.Errorf("unexpected find_files narrowing hint: %q", hint)
		}
		files, ok := payload["files"].([]any)
		if !ok || len(files) == 0 {
			t.Errorf("expected non-empty whole files array, got %T (%v)", payload["files"], payload["files"])
		}
	})

	t.Run("devcouncil_list_dir", func(t *testing.T) {
		payload := runTool(t, "devcouncil_list_dir", map[string]any{
			"path":      "src",
			"recursive": true,
		})
		if got, _ := payload["path"].(string); got != "src" {
			t.Errorf("path = %q, want %q", got, "src")
		}
		hint, _ := payload["output_truncation_hint"].(string)
		if !strings.Contains(hint, "path") || !strings.Contains(hint, "recursive") {
			t.Errorf("unexpected list_dir narrowing hint: %q", hint)
		}
		entries, ok := payload["entries"].([]any)
		if !ok || len(entries) == 0 {
			t.Errorf("expected non-empty whole entries array, got %T (%v)", payload["entries"], payload["entries"])
		}
	})
}
