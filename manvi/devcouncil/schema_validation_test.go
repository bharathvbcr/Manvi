package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestAllRegisteredDevcouncilToolsCompileInputSchema(t *testing.T) {
	f := newFixture(t)
	deps := f.reg.deps
	deps.Work = WorkBindingFor("schema-test")
	reg, err := New(deps)
	if err != nil {
		t.Fatalf("devcouncil.New failed: %v", err)
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatalf("devcouncil.Registry.Register failed to compile InputSchema: %v", err)
	}
	if got := len(pipe.Schemas()); got == 0 {
		t.Fatal("expected registered tools, got 0")
	}
}

func TestWriteFileSchemaValidationPreventsSilentTruncation(t *testing.T) {
	f := newFixture(t)
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout failed: %v", out)
	}
	const rel = "src/important.txt"
	const original = "precious content that must not be truncated\n"
	if err := os.MkdirAll(filepath.Join(f.root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, rel), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	// Mark the file as read so only schema validation stands in the way.
	if res := f.call("devcouncil_read_file", map[string]any{"path": rel}); res.IsError {
		t.Fatalf("setup read failed: %s", res.Text)
	}

	cases := []struct {
		name     string
		raw      string
		wantSubs []string
	}{
		{"missing content", `{"path":"src/important.txt"}`, []string{"devcouncil_write_file", "content"}},
		{"null content", `{"path":"src/important.txt","content":null}`, []string{"devcouncil_write_file", "content", "string", "null"}},
		{"aliased text key", `{"path":"src/important.txt","text":"abc"}`, []string{"devcouncil_write_file", "text", "content", "path"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.pipe.Run(context.Background(), tools.Call{
				ID:        "w1",
				Name:      "devcouncil_write_file",
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("expected error for %s, got success: %s", tc.raw, res.Text)
			}
			if res.Blocked || res.Rule != "" {
				t.Errorf("validation error must have Blocked=false and Rule=\"\", got Blocked=%v Rule=%q", res.Blocked, res.Rule)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.Text, sub) {
					t.Errorf("error %q missing expected substring %q", res.Text, sub)
				}
			}
			got, err := os.ReadFile(filepath.Join(f.root, rel))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != original {
				t.Fatalf("file was modified on invalid write_file call: got %q, want %q", string(got), original)
			}
		})
	}

	// Intentionally writing an empty file with explicit "content": "" must pass validation.
	res := f.pipe.Run(context.Background(), tools.Call{
		ID:        "w2",
		Name:      "devcouncil_write_file",
		Arguments: json.RawMessage(`{"path":"src/important.txt","content":""}`),
	})
	if res.IsError {
		t.Fatalf("explicit empty content should pass validation and write empty file, got: %s", res.Text)
	}
	got, err := os.ReadFile(filepath.Join(f.root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0-byte file after explicit empty content write, got %q", string(got))
	}
}

func TestPatchFileSchemaValidationPreventsSilentDeletion(t *testing.T) {
	f := newFixture(t)
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout failed: %v", out)
	}
	const rel = "src/code.go"
	const original = "package main\n\nfunc keep() {}\nfunc drop() {}\n"
	if err := os.MkdirAll(filepath.Join(f.root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, rel), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := f.call("devcouncil_read_file", map[string]any{"path": rel}); res.IsError {
		t.Fatalf("setup read failed: %s", res.Text)
	}

	cases := []struct {
		name     string
		raw      string
		wantSubs []string
	}{
		{"missing replacement_content", `{"path":"src/code.go","target_content":"func drop() {}\n"}`, []string{"devcouncil_patch_file", "replacement_content"}},
		{"null replacement_content", `{"path":"src/code.go","target_content":"func drop() {}\n","replacement_content":null}`, []string{"devcouncil_patch_file", "replacement_content", "string"}},
		{"aliased new_content", `{"path":"src/code.go","target_content":"func drop() {}\n","new_content":"abc"}`, []string{"devcouncil_patch_file", "new_content", "replacement_content"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.pipe.Run(context.Background(), tools.Call{
				ID:        "p1",
				Name:      "devcouncil_patch_file",
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("expected error for %s, got success: %s", tc.raw, res.Text)
			}
			if res.Blocked || res.Rule != "" {
				t.Errorf("validation error must have Blocked=false and Rule=\"\", got Blocked=%v Rule=%q", res.Blocked, res.Rule)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.Text, sub) {
					t.Errorf("error %q missing expected substring %q", res.Text, sub)
				}
			}
			got, err := os.ReadFile(filepath.Join(f.root, rel))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != original {
				t.Fatalf("file was modified on invalid patch_file call: got %q, want %q", string(got), original)
			}
		})
	}

	// Explicit "replacement_content": "" must pass validation and delete the matched block.
	res := f.pipe.Run(context.Background(), tools.Call{
		ID:        "p2",
		Name:      "devcouncil_patch_file",
		Arguments: json.RawMessage(`{"path":"src/code.go","target_content":"func drop() {}\n","replacement_content":""}`),
	})
	if res.IsError {
		t.Fatalf("explicit empty replacement_content should pass validation, got: %s", res.Text)
	}
	got, err := os.ReadFile(filepath.Join(f.root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "func drop()") {
		t.Fatalf("expected matched block to be deleted, got %q", string(got))
	}
}

func TestReadListGitSubagentArtifactSchemaValidation(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name     string
		tool     string
		raw      string
		wantSubs []string
	}{
		{"read_file start_line alias", "devcouncil_read_file", `{"path":"README.md","start_line":1,"end_line":5}`, []string{"devcouncil_read_file", "start_line", "offset"}},
		{"list_dir dir alias", "devcouncil_list_dir", `{"dir":"."}`, []string{"devcouncil_list_dir", "dir", "path"}},
		{"git_show commit alias", "devcouncil_git_show", `{"commit":"HEAD"}`, []string{"devcouncil_git_show", "commit", "object"}},
		{"git_log limit alias", "devcouncil_git_log", `{"limit":5}`, []string{"devcouncil_git_log", "limit", "max"}},
		{"invoke_subagent misspelled fields", "devcouncil_invoke_subagent", `{"subagents":[{"type_name":"scout","role":"search","task":"find bugs"}]}`, []string{"devcouncil_invoke_subagent", "subagents[0].task", "subagents[0].prompt"}},
		{"create_artifact missing metadata.summary", "devcouncil_create_artifact", `{"type":"plan","title":"Plan","content":"body","metadata":{}}`, []string{"devcouncil_create_artifact", "metadata.summary"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.pipe.Run(context.Background(), tools.Call{
				ID:        "c1",
				Name:      tc.tool,
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("%s(%s) unexpectedly succeeded: %s", tc.tool, tc.raw, res.Text)
			}
			if res.Blocked || res.Rule != "" {
				t.Errorf("%s validation error must have Blocked=false Rule=\"\", got Blocked=%v Rule=%q", tc.tool, res.Blocked, res.Rule)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.Text, sub) {
					t.Errorf("%s error %q missing substring %q", tc.tool, res.Text, sub)
				}
			}
		})
	}
}

func TestMCPCallToolAllowsArbitraryArgumentsObject(t *testing.T) {
	f := newFixture(t)
	res := f.pipe.ValidateCall("mcp_call_tool", json.RawMessage(`{"server_name":"docs","tool_name":"search","arguments":{"query":"hello","nested":{"limit":5}}}`))
	if res != nil {
		t.Fatalf("mcp_call_tool should allow free-form arguments object, got: %+v", res)
	}
	bad := f.pipe.ValidateCall("mcp_call_tool", json.RawMessage(`{"server_name":"docs","tool_name":"search","arguments":"not-an-object"}`))
	if bad == nil || !bad.IsError || bad.Blocked || bad.Rule != "" {
		t.Fatalf("mcp_call_tool with non-object arguments = %+v, want error", bad)
	}
}

func TestDecodeHelperDefenseInDepth(t *testing.T) {
	type sample struct {
		Path string `json:"path"`
	}
	for _, valid := range []string{"", "   \n\t ", "{}", `{"path":"a.go"}`} {
		var s sample
		if err := decode(tools.Call{Arguments: json.RawMessage(valid)}, &s); err != nil {
			t.Errorf("decode(%q) failed: %v", valid, err)
		}
	}
	for _, invalid := range []string{`null`, `[]`, `"hello"`, `123`, `true`, `{"path":"a"} {"path":"b"}`, `{"path":"a"} trailing`} {
		var s sample
		if err := decode(tools.Call{Arguments: json.RawMessage(invalid)}, &s); err == nil {
			t.Errorf("decode(%q) succeeded, want error", invalid)
		}
	}
}
