package tools

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestPathsOverlap(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"pkg/a.go", "pkg/a.go", true},
		{"pkg/a.go", "pkg/b.go", false},
		{"pkg", "pkg/a.go", true},
		{"pkg/a.go", "pkg", true},
		{"pkg", "pkg2/a.go", false},
		{".", "pkg/a.go", true},
		{"pkg/a.go", ".", true},
		{"./pkg/a.go", "pkg/a.go", true},
		{"pkg/sub/../a.go", "pkg/a.go", true},
		{"", "pkg/a.go", true},
		{"../outside.go", "pkg/a.go", true},
		{"/abs/path.go", "pkg/a.go", true},
		{"Foo.go", "foo.go", true},
		{"PKG/A.go", "pkg/a.go", true},
		{"PKG", "pkg/a.go", true},
		{"pkg/a.go", "PKG", true},
		{"pkg/A.go", "PKG/a.go", true},
		{"PKG", "pkg2/a.go", false},
		{"C:foo", "foo", true},
		{"c:foo", "bar", true},
		{"c:foo\\bar.go", "bar.go", true},
		{"C:/abs.go", "pkg/a.go", true},
		{"C:/../foo", "bar", true},
		{"./C:foo", "bar", true},
		{"foo.txt.", "foo.txt", true},
		{"foo.txt:stream", "foo.txt", true},
		{"foo.txt ", "foo.txt", true},
		{"CONIN$", "foo.txt", true},
		{"sub/COM\u00b2.txt", "sub/other.txt", true},
		{`a\..\..\etc\passwd`, "pkg/a.go", true},
	}
	for _, tc := range tests {
		if got := PathsOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("PathsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}

	for _, bad := range []string{
		"C:foo", "c:foo", "c:sub/file.go", "C:", "C:/foo", `C:\foo`, `C:\abs.go`, "C:/abs.go", "C:/../foo", "./C:foo",
		"foo.txt.", "foo.txt:stream", "foo.txt ", "CONIN$", "CONOUT$", "CLOCK$", "COM0", "LPT0", "COM\u00b2", `a\..\..\etc\passwd`,
	} {
		if got, ok := cleanRelPath(bad); ok {
			t.Errorf("cleanRelPath(%q) = (%q, true), want (_, false)", bad, got)
		}
	}
}

func TestPathAccessConflictsWith(t *testing.T) {
	readA := PathAccess{Read: []string{"a.go"}}
	readB := PathAccess{Read: []string{"b.go"}}
	readRoot := PathAccess{Read: []string{"."}}
	writeA := PathAccess{Write: []string{"a.go"}}
	writeB := PathAccess{Write: []string{"b.go"}}
	patchA := PathAccess{Read: []string{"a.go"}, Write: []string{"a.go"}}
	opaque := PathAccess{Opaque: true}

	tests := []struct {
		name string
		a, b PathAccess
		want bool
	}{
		{"read-read same", readA, readA, false},
		{"read-read disjoint", readA, readB, false},
		{"read-read root", readRoot, readA, false},
		{"read-write disjoint", readA, writeB, false},
		{"write-read disjoint", writeB, readA, false},
		{"write-write disjoint", writeA, writeB, false},
		{"read-write same", readA, writeA, true},
		{"write-read same", writeA, readA, true},
		{"write-write same", writeA, writeA, true},
		{"read-patch same", readA, patchA, true},
		{"read-patch disjoint", readB, patchA, false},
		{"root read vs write", readRoot, writeB, true},
		{"opaque vs read", opaque, readA, true},
		{"read vs opaque", readA, opaque, true},
		{"opaque vs opaque", opaque, opaque, true},
	}
	for _, tc := range tests {
		if got := tc.a.ConflictsWith(tc.b); got != tc.want {
			t.Errorf("%s: ConflictsWith = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRegistryPathAccessDefaults(t *testing.T) {
	reg := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	if err := reg.Register(Tool{
		Schema:    llm.ToolSchema{Name: "batchable_default", Description: "d"},
		ReadOnly:  true,
		Batchable: true,
		Handler:   noop,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(Tool{
		Schema:  llm.ToolSchema{Name: "opaque_default", Description: "d"},
		Handler: noop,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(Tool{
		Schema:     llm.ToolSchema{Name: "nonbatch_empty_access", Description: "d"},
		PathAccess: func([]byte) PathAccess { return PathAccess{} },
		Handler:    noop,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(Tool{
		Schema:     llm.ToolSchema{Name: "scoped_write", Description: "d"},
		PathAccess: func([]byte) PathAccess { return PathAccess{Write: []string{"x.go"}} },
		Handler:    noop,
	}); err != nil {
		t.Fatal(err)
	}

	if got := reg.PathAccess("unknown", nil); !got.Opaque {
		t.Fatalf("unknown tool PathAccess = %+v, want Opaque", got)
	}
	if got := reg.PathAccess("opaque_default", nil); !got.Opaque {
		t.Fatalf("opaque_default PathAccess = %+v, want Opaque", got)
	}
	if got := reg.PathAccess("nonbatch_empty_access", nil); !got.Opaque {
		t.Fatalf("nonbatch_empty_access PathAccess = %+v, want Opaque", got)
	}
	bd := reg.PathAccess("batchable_default", nil)
	if bd.Opaque || len(bd.Write) != 0 || len(bd.Read) != 1 || bd.Read[0] != "." {
		t.Fatalf("batchable_default PathAccess = %+v, want Read:[\".\"]", bd)
	}
	sw := reg.PathAccess("scoped_write", nil)
	if sw.Opaque || len(sw.Write) != 1 || sw.Write[0] != "x.go" {
		t.Fatalf("scoped_write PathAccess = %+v, want Write:[\"x.go\"]", sw)
	}
	if !bd.ConflictsWith(sw) {
		t.Fatalf("workspace-wide Batchable read must conflict with scoped write")
	}
}
