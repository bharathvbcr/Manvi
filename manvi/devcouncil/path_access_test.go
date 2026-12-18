package devcouncil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestDevCouncilPathAccessCanonicalizationAndBarriers(t *testing.T) {
	root := t.TempDir()
	reg := &Registry{deps: Deps{Root: root}}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	// Create real files and an in-repo symlink pointing to real.go.
	pkgDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkgDir, 0o750); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(pkgDir, "real.go")
	otherFile := filepath.Join(pkgDir, "other.go")
	if err := os.WriteFile(realFile, []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(root, "link.go")
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatal(err)
	}

	// Relative path normalization: ./pkg/../pkg/real.go -> pkg/real.go.
	readRel := pipe.PathAccess("devcouncil_read_file", []byte(`{"path":"./pkg/../pkg/real.go"}`))
	if readRel.Opaque || len(readRel.Read) != 1 || readRel.Read[0] != "pkg/real.go" {
		t.Fatalf("read relative PathAccess = %+v, want Read:[pkg/real.go]", readRel)
	}

	// Symlink resolution: link.go -> pkg/real.go, so reading link.go conflicts
	// with writing pkg/real.go.
	readLink := pipe.PathAccess("devcouncil_read_file", []byte(`{"path":"link.go"}`))
	writeReal := pipe.PathAccess("devcouncil_write_file", []byte(`{"path":"pkg/real.go","content":"x"}`))
	if readLink.Opaque || len(readLink.Read) != 1 || readLink.Read[0] != "pkg/real.go" {
		t.Fatalf("read symlink PathAccess = %+v, want Read:[pkg/real.go]", readLink)
	}
	if writeReal.Opaque || len(writeReal.Write) != 1 || writeReal.Write[0] != "pkg/real.go" {
		t.Fatalf("write PathAccess = %+v, want Write:[pkg/real.go]", writeReal)
	}
	if !readLink.ConflictsWith(writeReal) {
		t.Fatalf("symlink read %+v must conflict with direct write %+v", readLink, writeReal)
	}

	// Disjoint read and patch do not conflict.
	patchOther := pipe.PathAccess("devcouncil_patch_file", []byte(`{"path":"pkg/other.go","target_content":"a","replacement_content":"b"}`))
	if patchOther.Opaque || len(patchOther.Write) != 1 || patchOther.Write[0] != "pkg/other.go" {
		t.Fatalf("patch PathAccess = %+v, want Read/Write:[pkg/other.go]", patchOther)
	}
	if readRel.ConflictsWith(patchOther) {
		t.Fatalf("disjoint read %+v and patch %+v must not conflict", readRel, patchOther)
	}

	// Directory read conflicts with write inside directory, not outside.
	listPkg := pipe.PathAccess("devcouncil_list_dir", []byte(`{"path":"pkg"}`))
	if listPkg.Opaque || len(listPkg.Read) != 1 || listPkg.Read[0] != "pkg" {
		t.Fatalf("list_dir(pkg) PathAccess = %+v, want Read:[pkg]", listPkg)
	}
	if !listPkg.ConflictsWith(writeReal) {
		t.Fatalf("list_dir(pkg) must conflict with write(pkg/real.go)")
	}
	writeOutsidePkg := pipe.PathAccess("devcouncil_write_file", []byte(`{"path":"cmd/main.go","content":"x"}`))
	if listPkg.ConflictsWith(writeOutsidePkg) {
		t.Fatalf("list_dir(pkg) must not conflict with write(cmd/main.go)")
	}

	// Default root grep/find_files/list_dir read "." and conflict with any write.
	grepRoot := pipe.PathAccess("devcouncil_grep", []byte(`{"pattern":"func"}`))
	if grepRoot.Opaque || len(grepRoot.Read) != 1 || grepRoot.Read[0] != "." {
		t.Fatalf("grep root PathAccess = %+v, want Read:[\".\"]", grepRoot)
	}
	if !grepRoot.ConflictsWith(writeOutsidePkg) {
		t.Fatalf("root grep must conflict with any write")
	}

	// Escaping paths and unparseable arguments default conservatively to Opaque.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"devcouncil_read_file", `{"path":"../escape.go"}`},
		{"devcouncil_read_file", `{not valid json`},
		{"devcouncil_read_file", `{}`},
		{"devcouncil_write_file", `{"path":"../escape.go","content":"x"}`},
		{"devcouncil_write_file", `{"path":".","content":"x"}`},
		{"devcouncil_patch_file", `null`},
		{"devcouncil_delete_file", `{"path":"../escape.go"}`},
		{"devcouncil_grep", `{not valid json`},
		{"devcouncil_exec_command", `{"command":"echo hi"}`},
		{tools.ActivateToolName, `{"tools":["nav"]}`},
		{"devcouncil_spawn_subagents", `{"tasks":[]}`},
	} {
		got := pipe.PathAccess(tc.tool, []byte(tc.args))
		if !got.Opaque {
			t.Errorf("%s(%s) PathAccess = %+v, want Opaque=true", tc.tool, tc.args, got)
		}
	}
}
