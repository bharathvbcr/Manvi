package devcouncil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestSubdirPathResolutionParity(t *testing.T) {
	t.Run("containedRel resolves relative paths strictly against root", func(t *testing.T) {
		root := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		write(t, root, "subdir/target.txt", "hello\n")
		t.Chdir(filepath.Join(root, "subdir"))

		reg := &Registry{deps: Deps{Root: root}}
		rel, ok := reg.containedRel("target.txt")
		if !ok {
			t.Fatal("containedRel(\"target.txt\") reported outside repository")
		}
		if rel != "target.txt" {
			t.Fatalf("containedRel(\"target.txt\") = %q, want %q", rel, "target.txt")
		}
	})

	t.Run("parity across containedRel resolvePath resolveDirPath and NormalizeRepoPath", func(t *testing.T) {
		root := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		write(t, root, "subdir/target.txt", "hello\n")
		subdir := filepath.Join(root, "subdir")
		absTarget := filepath.Join(subdir, "target.txt")
		t.Chdir(subdir)

		reg := &Registry{deps: Deps{Root: root}}

		cases := []struct {
			name    string
			input   string
			wantRel string
		}{
			{name: "relative_basename_in_cwd", input: "target.txt", wantRel: "target.txt"},
			{name: "relative_repo_path", input: "subdir/target.txt", wantRel: "subdir/target.txt"},
			{name: "relative_subdir", input: "subdir", wantRel: "subdir"},
			{name: "absolute_file_in_subdir", input: absTarget, wantRel: "subdir/target.txt"},
			{name: "absolute_subdir", input: subdir, wantRel: "subdir"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				norm, outside := policy.NormalizeRepoPath(root, tc.input)
				if outside {
					t.Fatalf("NormalizeRepoPath(%q) reported outside", tc.input)
				}
				normSlash := filepath.ToSlash(norm)
				if normSlash != tc.wantRel {
					t.Fatalf("NormalizeRepoPath(%q) = %q, want %q", tc.input, normSlash, tc.wantRel)
				}

				rel, ok := reg.containedRel(tc.input)
				if !ok {
					t.Fatalf("containedRel(%q) reported outside", tc.input)
				}
				if rel != normSlash {
					t.Fatalf("containedRel(%q) = %q, want parity with NormalizeRepoPath %q", tc.input, rel, normSlash)
				}

				wantFull := filepath.Join(root, filepath.FromSlash(normSlash))
				full, err := reg.resolvePath(tc.input)
				if err != nil {
					t.Fatalf("resolvePath(%q) error: %v", tc.input, err)
				}
				if full != wantFull {
					t.Fatalf("resolvePath(%q) = %q, want %q", tc.input, full, wantFull)
				}

				dirFull, err := reg.resolveDirPath(tc.input)
				if err != nil {
					t.Fatalf("resolveDirPath(%q) error: %v", tc.input, err)
				}
				if dirFull != wantFull {
					t.Fatalf("resolveDirPath(%q) = %q, want %q", tc.input, dirFull, wantFull)
				}
			})
		}

		for _, dot := range []string{"", ".", "./"} {
			got, err := reg.resolveDirPath(dot)
			if err != nil {
				t.Fatalf("resolveDirPath(%q) error: %v", dot, err)
			}
			if got != root {
				t.Fatalf("resolveDirPath(%q) = %q, want root %q", dot, got, root)
			}
		}
	})

	t.Run("fixture read and mutations share root-relative contract from subdir cwd", func(t *testing.T) {
		f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		write(t, f.root, "subdir/target.txt", "line one\n")
		t.Chdir(filepath.Join(f.root, "subdir"))

		// Reading a cwd-relative basename must fail because target.txt does not
		// exist at the repository root.
		badRead := f.call("devcouncil_read_file", map[string]any{"path": "target.txt"})
		if !badRead.IsError {
			t.Fatalf("devcouncil_read_file(\"target.txt\") from subdir succeeded: %q", badRead.Text)
		}

		// Reading with the canonical repo-relative path succeeds.
		goodRead := f.call("devcouncil_read_file", map[string]any{"path": "subdir/target.txt"})
		if goodRead.IsError {
			t.Fatalf("devcouncil_read_file(\"subdir/target.txt\") failed: %s", goodRead.Text)
		}
		if goodRead.Text != "line one\n" {
			t.Fatalf("devcouncil_read_file(\"subdir/target.txt\") = %q, want %q", goodRead.Text, "line one\n")
		}
		if goodRead.OnShown != nil {
			goodRead.OnShown()
		}

		// Patching with the canonical repo-relative path succeeds.
		patchRes := f.call("devcouncil_patch_file", map[string]any{
			"path":                "subdir/target.txt",
			"target_content":      "line one",
			"replacement_content": "line two",
		})
		if patchRes.IsError {
			t.Fatalf("devcouncil_patch_file(\"subdir/target.txt\") failed: %s", patchRes.Text)
		}
		gotBytes, err := os.ReadFile(filepath.Join(f.root, "subdir/target.txt"))
		if err != nil {
			t.Fatalf("reading patched file: %v", err)
		}
		if string(gotBytes) != "line two\n" {
			t.Fatalf("patched content = %q, want %q", string(gotBytes), "line two\n")
		}

		// Overwriting with the canonical repo-relative path succeeds.
		writeRes := f.call("devcouncil_write_file", map[string]any{
			"path":    "subdir/target.txt",
			"content": "line three\n",
		})
		if writeRes.IsError {
			t.Fatalf("devcouncil_write_file(\"subdir/target.txt\") failed: %s", writeRes.Text)
		}
		gotBytes, err = os.ReadFile(filepath.Join(f.root, "subdir/target.txt"))
		if err != nil {
			t.Fatalf("reading written file: %v", err)
		}
		if string(gotBytes) != "line three\n" {
			t.Fatalf("written content = %q, want %q", string(gotBytes), "line three\n")
		}
		if _, err := os.Stat(filepath.Join(f.root, "target.txt")); !os.IsNotExist(err) {
			t.Fatalf("unexpected root duplicate target.txt created: err=%v", err)
		}

		// Deleting with the canonical repo-relative path succeeds.
		delRes := f.call("devcouncil_delete_file", map[string]any{
			"path": "subdir/target.txt",
		})
		if delRes.IsError {
			t.Fatalf("devcouncil_delete_file(\"subdir/target.txt\") failed: %s", delRes.Text)
		}
		if _, err := os.Stat(filepath.Join(f.root, "subdir/target.txt")); !os.IsNotExist(err) {
			t.Fatalf("subdir/target.txt still exists after delete: err=%v", err)
		}
	})
}
