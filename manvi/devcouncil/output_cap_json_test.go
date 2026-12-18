package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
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

// TestOutputCapJSONPreservesMetadataForCodeGraphAndInspectTools verifies that
// oversized JSON responses from devcouncil_code, devcouncil_code_extended, and
// devcouncil_dev_inspect stay valid JSON within View.MaxBytes through
// f.pipe.Run, preserve completeness and identity metadata, emit narrowing
// hints, and clear Result.OnShown.
func TestOutputCapJSONPreservesMetadataForCodeGraphAndInspectTools(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stubs for devmap and devcouncil CLI")
	}

	f := newFixture(t)

	// Install a fake devmap CLI stub for devcouncil_code and devcouncil_code_extended.
	devmapDir := t.TempDir()
	devmapBin := filepath.Join(devmapDir, "devmap")
	devmapScript := "#!/bin/sh\n" +
		"if [ \"$2\" = \"--help\" ]; then\n" +
		"  printf 'Usage: devmap %s [OPTIONS]\\n  --depth <N>\\n  --budget <N>\\n  --limit <N>\\n' \"$1\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"cmd=\"$1\"\n" +
		"if [ \"$cmd\" = \"--json\" ]; then\n" +
		"  cmd=\"$2\"\n" +
		"fi\n" +
		"if [ -f \"" + devmapDir + "/$cmd.json\" ]; then\n" +
		"  cat \"" + devmapDir + "/$cmd.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(devmapBin, []byte(devmapScript), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	writeStub := func(cmd, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(devmapDir, cmd+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	statusDoc := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":7,"node_count":10,"edge_count":20,"is_fresh":true,`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true,"ask_evidence":true}}`,
		devmap.HostContractVersion)
	writeStub("status", statusDoc)
	writeStub("explore", realExplore(t))

	// Build an oversized impact response whose protected metadata fits in 1024 B.
	impactItems := make([]map[string]any, 0, 60)
	for i := range 60 {
		impactItems = append(impactItems, map[string]any{
			"caller": fmt.Sprintf("pkg/mod_%03d/handler.go::Handle%03d", i, i),
			"file":   fmt.Sprintf("pkg/mod_%03d/handler.go", i),
			"line":   i + 1,
		})
	}
	impactRaw, err := json.Marshal(map[string]any{
		"symbol":      "pkg/core.go::Run",
		"items":       impactItems,
		"resolution":  "Available",
		"shown":       len(impactItems),
		"total":       len(impactItems) + 10,
		"hidden":      10,
		"tokens_used": 120,
		"truncated":   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeStub("impact", string(impactRaw))

	// Build an oversized writers response for devcouncil_code_extended.
	writersItems := make([]map[string]any, 0, 80)
	for i := range 80 {
		writersItems = append(writersItems, map[string]any{
			"file":   fmt.Sprintf("pkg/sub_%03d/state.go", i),
			"symbol": fmt.Sprintf("pkg/sub_%03d/state.go::MutateCounter%03d", i, i),
			"line":   i + 10,
			"source": fmt.Sprintf("func MutateCounter%03d() { counter += %d // %s }", i, i, strings.Repeat("x", 60)),
		})
	}
	writersRaw, err := json.Marshal(map[string]any{
		"symbol":           "pkg/state.go::Counter",
		"writers":          writersItems,
		"shown":            len(writersItems),
		"total":            len(writersItems) + 5,
		"hidden":           5,
		"truncated":        true,
		"unrecorded_sites": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeStub("writers", string(writersRaw))

	// Attach devmap navigator to fixture and reopen session so devcouncil_code is core.
	f.reg.deps.Map = devmap.New(devmapBin, f.root)
	f.reopenSession()

	runCapped := func(t *testing.T, capBytes int, name string, args map[string]any) map[string]any {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		viewCtx := tools.WithView(context.Background(), tools.View{MaxBytes: capBytes})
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
		if omittedBytes, _ := payload["output_omitted_bytes"].(float64); omittedBytes <= 0 {
			t.Errorf("%s expected output_omitted_bytes > 0, got %v", name, payload["output_omitted_bytes"])
		}
		return payload
	}

	// realExplore's protected metadata (6 degraded notes + shared_envelope) is
	// ~1.2 KiB, so 8192 B, 4096 B, and 1536 B exercise partial shrinking down
	// to an empty {} answer while preserving every protected field intact.
	for _, capBytes := range []int{8192, 4096, 1536} {
		t.Run(fmt.Sprintf("devcouncil_code_explore_%dB", capBytes), func(t *testing.T) {
			payload := runCapped(t, capBytes, "devcouncil_code", map[string]any{
				"kind":  "explore",
				"query": "codeQuery",
			})
			if partial, _ := payload["answer_is_partial"].(bool); !partial {
				t.Errorf("answer_is_partial not preserved: %v", payload["answer_is_partial"])
			}
			if _, ok := payload["completeness"].(map[string]any); !ok {
				t.Errorf("completeness not preserved: %v", payload["completeness"])
			}
			if gotKind, _ := payload["kind"].(string); gotKind != "explore" {
				t.Errorf("kind = %q, want %q", gotKind, "explore")
			}
			if _, ok := payload["shared_envelope"].(map[string]any); !ok {
				t.Errorf("shared_envelope not preserved: %v", payload["shared_envelope"])
			}
			hint, _ := payload["output_truncation_hint"].(string)
			for _, sub := range []string{"query", "targets", "depth", "budget"} {
				if !strings.Contains(hint, sub) {
					t.Errorf("devcouncil_code hint %q missing %q", hint, sub)
				}
			}
		})
	}

	t.Run("devcouncil_code_impact_1024B", func(t *testing.T) {
		payload := runCapped(t, 1024, "devcouncil_code", map[string]any{
			"kind":  "impact",
			"query": "pkg/core.go::Run",
		})
		if partial, _ := payload["answer_is_partial"].(bool); !partial {
			t.Errorf("answer_is_partial not preserved: %v", payload["answer_is_partial"])
		}
		if _, ok := payload["completeness"].(map[string]any); !ok {
			t.Errorf("completeness not preserved: %v", payload["completeness"])
		}
		if gotKind, _ := payload["kind"].(string); gotKind != "impact" {
			t.Errorf("kind = %q, want %q", gotKind, "impact")
		}
		hint, _ := payload["output_truncation_hint"].(string)
		for _, sub := range []string{"query", "targets", "depth", "budget"} {
			if !strings.Contains(hint, sub) {
				t.Errorf("devcouncil_code hint %q missing %q", hint, sub)
			}
		}
	})

	for _, capBytes := range []int{2048, 1024} {
		t.Run(fmt.Sprintf("devcouncil_code_extended_%dB", capBytes), func(t *testing.T) {
			payload := runCapped(t, capBytes, "devcouncil_code_extended", map[string]any{
				"kind":  "writers",
				"query": "pkg/state.go::Counter",
			})
			if partial, _ := payload["answer_is_partial"].(bool); !partial {
				t.Errorf("answer_is_partial not preserved: %v", payload["answer_is_partial"])
			}
			if _, ok := payload["completeness"].(map[string]any); !ok {
				t.Errorf("completeness not preserved: %v", payload["completeness"])
			}
			if gotKind, _ := payload["kind"].(string); gotKind != "writers" {
				t.Errorf("kind = %q, want %q", gotKind, "writers")
			}
			hint, _ := payload["output_truncation_hint"].(string)
			for _, sub := range []string{"query", "file", "route", "limit", "depth", "budget"} {
				if !strings.Contains(hint, sub) {
					t.Errorf("devcouncil_code_extended hint %q missing %q", hint, sub)
				}
			}
		})
	}

	t.Run("devcouncil_dev_inspect", func(t *testing.T) {
		gaps := make([]map[string]any, 0, 80)
		for i := range 80 {
			gaps = append(gaps, map[string]any{
				"task_id": fmt.Sprintf("TASK-%03d", i),
				"summary": fmt.Sprintf("gap description for component %03d: %s", i, strings.Repeat("evidence ", 8)),
			})
		}
		cliJSON, err := json.Marshal(map[string]any{
			"phase": "VERIFY",
			"gaps":  gaps,
		})
		if err != nil {
			t.Fatal(err)
		}
		fake := writeFakeCLI(t, t.TempDir(), string(cliJSON), 0)
		t.Setenv(devInspectEnvBinary, fake)

		payload := runCapped(t, 1024, "devcouncil_dev_inspect", map[string]any{
			"section": "gaps",
		})
		if gotBin, _ := payload["binary"].(string); gotBin != fake {
			t.Errorf("binary = %q, want %q", gotBin, fake)
		}
		if gotSec, _ := payload["section"].(string); gotSec != "gaps" {
			t.Errorf("section = %q, want %q", gotSec, "gaps")
		}
		if ec, ok := payload["exit_code"].(float64); !ok || ec != 0 {
			t.Errorf("exit_code = %v, want 0", payload["exit_code"])
		}
		hint, _ := payload["output_truncation_hint"].(string)
		for _, sub := range []string{"section", "task_id"} {
			if !strings.Contains(hint, sub) {
				t.Errorf("devcouncil_dev_inspect hint %q missing %q", hint, sub)
			}
		}
	})
}
