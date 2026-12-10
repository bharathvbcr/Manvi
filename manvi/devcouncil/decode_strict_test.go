package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func callRaw(f *fixture, name, raw string) tools.Result {
	res, err := f.pipe.Run(context.Background(), tools.Call{
		ID:        "c1",
		Name:      name,
		Arguments: json.RawMessage(raw),
	})
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	return res
}

func TestDecodeStrictValidation(t *testing.T) {
	type sample struct {
		Path   string `json:"path"`
		Nested struct {
			Summary string `json:"summary"`
		} `json:"nested"`
		Items []struct {
			Role string `json:"role"`
		} `json:"items"`
	}

	t.Run("empty and whitespace arguments allowed for optional-arg tools", func(t *testing.T) {
		for _, raw := range []string{"", "   \n\t "} {
			var out sample
			if err := decode(tools.Call{Arguments: json.RawMessage(raw)}, &out); err != nil {
				t.Errorf("decode(%q) unexpected error: %v", raw, err)
			}
		}
	})

	rejectCases := []struct {
		name string
		raw  string
	}{
		{"json null", `null`},
		{"json array", `[]`},
		{"json string", `"hello"`},
		{"json number", `42`},
		{"json bool", `true`},
		{"unknown top-level key", `{"path":"a.go","extra":1}`},
		{"unknown nested key", `{"nested":{"summary":"ok","extra":true}}`},
		{"unknown array item key", `{"items":[{"role":"r","extra":"x"}]}`},
		{"duplicate top-level key", `{"path":"a.go","path":"b.go"}`},
		{"duplicate nested key", `{"nested":{"summary":"a","summary":"b"}}`},
		{"duplicate array item key", `{"items":[{"role":"a","role":"b"}]}`},
		{"trailing object", `{"path":"a.go"}{"path":"b.go"}`},
		{"trailing number", `{"path":"a.go"} 123`},
		{"trailing garbage", `{"path":"a.go"} trailing`},
		{"malformed json", `{"path":`},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			var out sample
			if err := decode(tools.Call{Arguments: json.RawMessage(tc.raw)}, &out); err == nil {
				t.Errorf("decode(%s) succeeded, want error (decoded=%+v)", tc.raw, out)
			}
		})
	}
}

func TestWriteFileStrictDecodeAndRequiredContent(t *testing.T) {
	f := newFixture(t)
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["task_id"] != "TASK-001" {
		t.Fatalf("checkout = %v", out)
	}

	target := filepath.Join(f.root, "src", "calc.go")
	original := "package calc\n\nfunc Add(a, b int) int { return a + b }\n"
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	// Read the file first so overwrite guard is satisfied if a bad write ever got past validation.
	if res := f.call("devcouncil_read_file", map[string]any{"path": "src/calc.go"}); res.IsError {
		t.Fatalf("read failed: %s", res.Text)
	}

	badCalls := []struct {
		name string
		raw  string
	}{
		{"missing content", `{"path":"src/calc.go"}`},
		{"null content", `{"path":"src/calc.go","content":null}`},
		{"missing path", `{"content":"hello"}`},
		{"unknown key text", `{"path":"src/calc.go","text":"hello"}`},
		{"null payload", `null`},
		{"duplicate key", `{"path":"src/calc.go","content":"a","content":"b"}`},
	}

	for _, tc := range badCalls {
		t.Run(tc.name, func(t *testing.T) {
			res := callRaw(f, "devcouncil_write_file", tc.raw)
			if !res.IsError {
				t.Fatalf("expected error for %s, got success: %s", tc.name, res.Text)
			}
			if res.Blocked {
				t.Errorf("expected Blocked=false on decode/validation error for %s", tc.name)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != original {
				t.Fatalf("file was modified on rejected call %s: got %q", tc.name, string(got))
			}
		})
	}

	t.Run("explicit empty string content succeeds", func(t *testing.T) {
		res := callRaw(f, "devcouncil_write_file", `{"path":"src/calc.go","content":""}`)
		if res.IsError {
			t.Fatalf("explicit empty content should succeed, got error: %s", res.Text)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0-byte file, got %d bytes", len(got))
		}
	})
}

func TestPatchFileStrictDecodeAndRequiredReplacement(t *testing.T) {
	f := newFixture(t)
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["task_id"] != "TASK-001" {
		t.Fatalf("checkout = %v", out)
	}

	target := filepath.Join(f.root, "src", "calc.go")
	original := "package calc\n\nfunc Keep() {}\nfunc Drop() {}\n"
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	badCalls := []struct {
		name string
		raw  string
	}{
		{"missing replacement_content", `{"path":"src/calc.go","target_content":"func Drop() {}\n"}`},
		{"null replacement_content", `{"path":"src/calc.go","target_content":"func Drop() {}\n","replacement_content":null}`},
		{"unknown key new_content", `{"path":"src/calc.go","target_content":"func Drop() {}\n","new_content":"func New() {}\n"}`},
		{"null payload", `null`},
	}

	for _, tc := range badCalls {
		t.Run(tc.name, func(t *testing.T) {
			res := callRaw(f, "devcouncil_patch_file", tc.raw)
			if !res.IsError {
				t.Fatalf("expected error for %s, got success: %s", tc.name, res.Text)
			}
			if res.Blocked {
				t.Errorf("expected Blocked=false on decode/validation error for %s", tc.name)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != original {
				t.Fatalf("file was modified on rejected call %s: got %q", tc.name, string(got))
			}
		})
	}

	t.Run("explicit empty string replacement_content deletes target", func(t *testing.T) {
		res := callRaw(f, "devcouncil_patch_file", `{"path":"src/calc.go","target_content":"func Drop() {}\n","replacement_content":""}`)
		if res.IsError {
			t.Fatalf("explicit empty replacement_content should succeed, got error: %s", res.Text)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		want := "package calc\n\nfunc Keep() {}\n"
		if string(got) != want {
			t.Fatalf("file = %q, want %q", string(got), want)
		}
	})
}

func TestHandlersRejectAliasedKeysAndMissingRequiredFields(t *testing.T) {
	f := newFixture(t)

	// Ensure a file exists for readFile tests.
	if err := os.MkdirAll(filepath.Join(f.root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "src", "calc.go"), []byte("package calc\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		tool string
		raw  string
	}{
		{"readFile aliased start_line", "devcouncil_read_file", `{"path":"src/calc.go","start_line":1}`},
		{"readFile aliased file_path", "devcouncil_read_file", `{"file_path":"src/calc.go"}`},
		{"readFile missing path", "devcouncil_read_file", `{}`},
		{"listDir aliased dir", "devcouncil_list_dir", `{"dir":"src"}`},
		{"listDir null payload", "devcouncil_list_dir", `null`},
		{"gitLog aliased limit", "devcouncil_git_log", `{"limit":5}`},
		{"gitLog aliased count", "devcouncil_git_log", `{"count":5}`},
		{"gitShow aliased commit", "devcouncil_git_show", `{"commit":"HEAD"}`},
		{"gitShow aliased sha", "devcouncil_git_show", `{"sha":"HEAD"}`},
		{"createArtifact missing content", "devcouncil_create_artifact", `{"name":"plan.md","metadata":{"summary":"s"}}`},
		{"createArtifact null content", "devcouncil_create_artifact", `{"name":"plan.md","content":null,"metadata":{"summary":"s"}}`},
		{"createArtifact missing metadata", "devcouncil_create_artifact", `{"name":"plan.md","content":"hi"}`},
		{"createArtifact null metadata", "devcouncil_create_artifact", `{"name":"plan.md","content":"hi","metadata":null}`},
		{"createArtifact missing metadata.summary", "devcouncil_create_artifact", `{"name":"plan.md","content":"hi","metadata":{"user_facing":true}}`},
		{"createArtifact null metadata.summary", "devcouncil_create_artifact", `{"name":"plan.md","content":"hi","metadata":{"summary":null}}`},
		{"createArtifact unknown key", "devcouncil_create_artifact", `{"name":"plan.md","content":"hi","metadata":{"summary":"s"},"body":"x"}`},
		{"updateArtifact missing content", "devcouncil_update_artifact", `{"name":"plan.md"}`},
		{"updateArtifact null content", "devcouncil_update_artifact", `{"name":"plan.md","content":null}`},
		{"invokeSubagents aliased type key", "devcouncil_invoke_subagent", `{"subagents":[{"type":"critic","role":"reviewer","prompt":"check"}]}`},
		{"invokeSubagents missing role", "devcouncil_invoke_subagent", `{"subagents":[{"type_name":"critic","prompt":"check"}]}`},
		{"invokeSubagents missing prompt", "devcouncil_invoke_subagent", `{"subagents":[{"type_name":"critic","role":"reviewer"}]}`},
		{"invokeSubagents unknown key", "devcouncil_invoke_subagent", `{"subagents":[{"type_name":"critic","role":"reviewer","prompt":"check","task":"x"}]}`},
		{"getTask missing task_id", "devcouncil_get_task", `{}`},
		{"checkout missing task_id", "devcouncil_checkout_task", `{}`},
		{"policyCheck missing path", "devcouncil_policy_check_write", `{}`},
		{"codeQuery missing kind", "devcouncil_code_query", `{}`},
		{"mcpCallTool missing arguments", "mcp_call_tool", `{"server_name":"s","tool_name":"t"}`},
		{"mcpCallTool null arguments", "mcp_call_tool", `{"server_name":"s","tool_name":"t","arguments":null}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := callRaw(f, tc.tool, tc.raw)
			if !res.IsError {
				t.Fatalf("%s (%s): expected IsError=true, got success: %s", tc.name, tc.tool, res.Text)
			}
			if res.Blocked {
				t.Errorf("%s (%s): expected Blocked=false on decode/validation error", tc.name, tc.tool)
			}
		})
	}

	t.Run("listDir still accepts empty arguments", func(t *testing.T) {
		res := callRaw(f, "devcouncil_list_dir", "")
		if res.IsError {
			t.Fatalf("listDir with empty args failed: %s", res.Text)
		}
	})
}
