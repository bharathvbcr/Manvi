package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/fetch"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type dummyWorkspaces struct{}

func (dummyWorkspaces) ProvisionWorktree(context.Context, string) (*WorkspaceLease, error) {
	return nil, fmt.Errorf("not implemented")
}

func (dummyWorkspaces) ReleaseWorktree(context.Context, *WorkspaceLease, bool) (bool, error) {
	return false, nil
}

// TestNativeToolSchemasRequireAdditionalPropertiesFalse audits every registered
// native tool (including optional surfaces: fetch, work, workspaces, batch,
// script) to ensure:
//  1. Every schema compiles in tools.Registry.Register.
//  2. Every object schema declaring "properties" explicitly sets
//     "additionalProperties": false (recursively across nested objects/items).
//  3. Free-form objects (mcp_call_tool.arguments and devcouncil_batch.calls[].args)
//     remain open.
func TestNativeToolSchemasRequireAdditionalPropertiesFalse(t *testing.T) {
	fetchClient := fetch.New([]string{"example.com"}, fetch.Limits{})

	variants := []struct {
		name string
		deps Deps
	}{
		{
			name: "default",
			deps: Deps{Root: t.TempDir()},
		},
		{
			name: "all_optional_surfaces",
			deps: Deps{
				Root:       t.TempDir(),
				Store:      &store.Client{},
				Fetch:      fetchClient,
				Work:       WorkBindingFor("run-1"),
				Workspaces: dummyWorkspaces{},
			},
		},
	}

	openObjectsChecked := map[string]bool{
		"mcp_call_tool.properties.arguments":                      false,
		"devcouncil_batch.properties.calls.items.properties.args": false,
	}

	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			native := &Registry{deps: v.deps}
			pipe := tools.NewRegistry(bus.New())
			if err := native.Register(pipe); err != nil {
				t.Fatalf("Register failed: %v", err)
			}
			schemas := pipe.Schemas()
			if len(schemas) == 0 {
				t.Fatal("expected registered tools, got 0")
			}
			for _, s := range schemas {
				if len(s.InputSchema) == 0 {
					t.Errorf("tool %q has empty InputSchema", s.Name)
					continue
				}
				var doc any
				if err := json.Unmarshal(s.InputSchema, &doc); err != nil {
					t.Errorf("tool %q has invalid JSON InputSchema: %v", s.Name, err)
					continue
				}
				auditSchemaNode(t, s.Name, doc, openObjectsChecked)
			}
		})
	}

	for path, seen := range openObjectsChecked {
		if !seen {
			t.Errorf("expected free-form open object at %s was not encountered during audit", path)
		}
	}
}

func auditSchemaNode(t *testing.T, path string, node any, openObjects map[string]bool) {
	t.Helper()
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	if _, wantOpen := openObjects[path]; wantOpen {
		openObjects[path] = true
		if ap, hasAP := obj["additionalProperties"]; hasAP {
			if b, isBool := ap.(bool); isBool && !b {
				t.Errorf("%s must remain an open free-form object, but sets additionalProperties: false", path)
			}
		}
	} else if _, hasProps := obj["properties"]; hasProps {
		ap, hasAP := obj["additionalProperties"]
		if !hasAP {
			t.Errorf("%s declares properties but omits \"additionalProperties\": false", path)
		} else if b, isBool := ap.(bool); !isBool || b {
			t.Errorf("%s declares properties but has additionalProperties=%v, want false", path, ap)
		}
	}

	if props, ok := obj["properties"].(map[string]any); ok {
		for k, child := range props {
			auditSchemaNode(t, path+".properties."+k, child, openObjects)
		}
	}
	if items, ok := obj["items"]; ok {
		auditSchemaNode(t, path+".items", items, openObjects)
	}
	if ap, ok := obj["additionalProperties"].(map[string]any); ok {
		auditSchemaNode(t, path+".additionalProperties", ap, openObjects)
	}
	for _, kw := range []string{"oneOf", "anyOf", "allOf"} {
		if list, ok := obj[kw].([]any); ok {
			for i, child := range list {
				auditSchemaNode(t, fmt.Sprintf("%s.%s[%d]", path, kw, i), child, openObjects)
			}
		}
	}
	for _, kw := range []string{"$defs", "definitions"} {
		if defs, ok := obj[kw].(map[string]any); ok {
			for k, child := range defs {
				auditSchemaNode(t, path+"."+kw+"."+k, child, openObjects)
			}
		}
	}
}

func TestWriteAndPatchFileSchemaValidationPreventsDataLoss(t *testing.T) {
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureYolo})
	target := filepath.Join(f.root, "keep.txt")
	const original = "important line 1\nimportant line 2\n"
	if err := os.WriteFile(target, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	// Mark keep.txt as read so overwrite guard does not mask validation behavior.
	if res := f.call("devcouncil_read_file", map[string]any{"path": "keep.txt"}); res.IsError {
		t.Fatalf("read seed file: %s", res.Text)
	}

	assertUnchanged := func(t *testing.T, label string) {
		t.Helper()
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("%s: read %s: %v", label, target, err)
		}
		if string(got) != original {
			t.Fatalf("%s: disk file was modified! got %q, want %q", label, string(got), original)
		}
	}

	// 1. write_file without content
	res := f.call("devcouncil_write_file", map[string]any{"path": "keep.txt"})
	if !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("write_file without content: got IsError=%v Blocked=%v Rule=%q text=%q", res.IsError, res.Blocked, res.Rule, res.Text)
	}
	if !strings.Contains(res.Text, `"content"`) {
		t.Errorf("write_file without content error should name content: %q", res.Text)
	}
	assertUnchanged(t, "write_file without content")

	// 2. write_file with aliased "text" instead of "content"
	res = f.call("devcouncil_write_file", map[string]any{"path": "keep.txt", "text": "abc"})
	if !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("write_file with text alias: got IsError=%v Blocked=%v Rule=%q text=%q", res.IsError, res.Blocked, res.Rule, res.Text)
	}
	if !strings.Contains(res.Text, `"text"`) || !strings.Contains(res.Text, `"content"`) {
		t.Errorf("write_file alias error should name text and content: %q", res.Text)
	}
	assertUnchanged(t, "write_file with text alias")

	// 3. write_file with null content
	res = f.pipe.Run(context.Background(), tools.Call{
		ID:        "w-null",
		Name:      "devcouncil_write_file",
		Arguments: json.RawMessage(`{"path":"keep.txt","content":null}`),
	})
	if !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("write_file with null content: got IsError=%v Blocked=%v Rule=%q text=%q", res.IsError, res.Blocked, res.Rule, res.Text)
	}
	assertUnchanged(t, "write_file with null content")

	// 4. patch_file without replacement_content
	res = f.call("devcouncil_patch_file", map[string]any{"path": "keep.txt", "target_content": "important line 1"})
	if !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("patch_file without replacement_content: got IsError=%v Blocked=%v Rule=%q text=%q", res.IsError, res.Blocked, res.Rule, res.Text)
	}
	if !strings.Contains(res.Text, `"replacement_content"`) {
		t.Errorf("patch_file missing replacement_content error should name replacement_content: %q", res.Text)
	}
	assertUnchanged(t, "patch_file without replacement_content")

	// 5. patch_file with aliased "new_content" instead of "replacement_content"
	res = f.call("devcouncil_patch_file", map[string]any{"path": "keep.txt", "target_content": "important line 1", "new_content": "abc"})
	if !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("patch_file with new_content alias: got IsError=%v Blocked=%v Rule=%q text=%q", res.IsError, res.Blocked, res.Rule, res.Text)
	}
	if !strings.Contains(res.Text, `"new_content"`) || !strings.Contains(res.Text, `"replacement_content"`) {
		t.Errorf("patch_file alias error should name new_content and replacement_content: %q", res.Text)
	}
	assertUnchanged(t, "patch_file with new_content alias")

	// 6. patch_file with explicit empty replacement_content passes validation.
	res = f.call("devcouncil_patch_file", map[string]any{
		"path":                "keep.txt",
		"target_content":      "important line 1\n",
		"replacement_content": "",
	})
	if res.IsError {
		t.Fatalf("patch_file with explicit empty replacement_content failed: %s", res.Text)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "important line 2\n" {
		t.Fatalf("patch_file empty replacement result = %q, want %q", string(got), "important line 2\n")
	}

	// 7. write_file with explicit empty content passes validation.
	res = f.call("devcouncil_write_file", map[string]any{"path": "keep.txt", "content": ""})
	if res.IsError {
		t.Fatalf("write_file with explicit empty content failed: %s", res.Text)
	}
	got, err = os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "" {
		t.Fatalf("write_file empty content result = %q, want empty", string(got))
	}
}

func TestNativeToolsRejectAliasedMissingDuplicateNullAndOutOfBoundsArgs(t *testing.T) {
	f := newFixture(t)
	f.reg.deps.Map = devmap.New(makeExecutableStub(t, t.TempDir(), "devmap"), f.root)
	f.reopenSession()

	cases := []struct {
		name         string
		tool         string
		raw          string
		wantContains []string
	}{
		{
			name:         "read_file aliased start_line",
			tool:         "devcouncil_read_file",
			raw:          `{"path":"seed.txt","start_line":1,"end_line":2}`,
			wantContains: []string{"devcouncil_read_file", "start_line", "allowed:"},
		},
		{
			name:         "read_file aliased file_path",
			tool:         "devcouncil_read_file",
			raw:          `{"file_path":"seed.txt"}`,
			wantContains: []string{"devcouncil_read_file", "file_path", "path"},
		},
		{
			name:         "list_dir aliased dir",
			tool:         "devcouncil_list_dir",
			raw:          `{"dir":"."}`,
			wantContains: []string{"devcouncil_list_dir", "dir", "allowed:"},
		},
		{
			name:         "git_show aliased commit",
			tool:         "devcouncil_git_show",
			raw:          `{"commit":"HEAD"}`,
			wantContains: []string{"devcouncil_git_show", "commit", "object"},
		},
		{
			name:         "git_log aliased limit",
			tool:         "devcouncil_git_log",
			raw:          `{"limit":5}`,
			wantContains: []string{"devcouncil_git_log", "limit", "max"},
		},
		{
			name:         "invoke_subagent misspelled item keys",
			tool:         "devcouncil_invoke_subagent",
			raw:          `{"subagents":[{"name":"r","task":"do work"}]}`,
			wantContains: []string{"devcouncil_invoke_subagent", "subagents[0]", "prompt"},
		},
		{
			name:         "create_artifact missing metadata.summary",
			tool:         "devcouncil_create_artifact",
			raw:          `{"name":"plan.md","content":"hello","metadata":{"user_facing":true}}`,
			wantContains: []string{"devcouncil_create_artifact", "metadata", "summary"},
		},
		{
			name:         "code out of bounds depth",
			tool:         "devcouncil_code",
			raw:          `{"kind":"explore","query":"main","depth":99}`,
			wantContains: []string{"devcouncil_code", "depth", "8"},
		},
		{
			name:         "duplicate JSON key rejected",
			tool:         "devcouncil_read_file",
			raw:          `{"path":"seed.txt","path":"other.txt"}`,
			wantContains: []string{"devcouncil_read_file", "duplicate"},
		},
		{
			name:         "null payload rejected",
			tool:         "devcouncil_list_dir",
			raw:          `null`,
			wantContains: []string{"devcouncil_list_dir", "null"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.pipe.Run(context.Background(), tools.Call{
				ID:        "c1",
				Name:      tc.tool,
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("%s(%s): got IsError=false, text=%q", tc.tool, tc.raw, res.Text)
			}
			if res.Blocked {
				t.Errorf("%s(%s): schema error set Blocked=true", tc.tool, tc.raw)
			}
			if res.Rule != "" {
				t.Errorf("%s(%s): schema error set Rule=%q, want empty", tc.tool, tc.raw, res.Rule)
			}
			if strings.Contains(res.Text, "\n") {
				t.Errorf("%s(%s): error text contains newline: %q", tc.tool, tc.raw, res.Text)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(res.Text, sub) {
					t.Errorf("%s(%s): error %q missing %q", tc.tool, tc.raw, res.Text, sub)
				}
			}
		})
	}
}
