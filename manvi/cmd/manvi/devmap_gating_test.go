package main

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func stubDevmapForTest(t *testing.T) string {
	t.Helper()
	name := "devmap"
	content := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		name = "devmap.bat"
		content = "@echo off\r\nexit /b 0\r\n"
	}
	p := filepath.Join(t.TempDir(), name)
	if err := execfiletest.WriteFile(p, []byte(content)); err != nil {
		t.Fatalf("write fake devmap: %v", err)
	}
	t.Setenv("MANVI_MAP_BINARY", p)
	return p
}

func TestBuildNativeToolsOmitsCodeGraphSchemasWhenDevmapAbsent(t *testing.T) {
	codeGraphTools := []string{
		"devcouncil_code",
		"devcouncil_code_extended",
		"devcouncil_graph_query",
		"devcouncil_code_dead",
		"devcouncil_graph_context",
	}

	t.Run("absent from PATH", func(t *testing.T) {
		repo := e2eRepo(t)
		t.Setenv("MANVI_MAP_BINARY", "")
		t.Setenv("PATH", t.TempDir())
		reg := newTestRegistry(t)
		native, pipeline, err := buildNativeTools(context.Background(), reg, nil, nil, repo)
		if err != nil {
			t.Fatalf("buildNativeTools: %v", err)
		}
		if native.CodeMapConfigured() {
			t.Fatal("native.CodeMapConfigured() = true when devmap is absent from PATH, want false")
		}
		for _, name := range codeGraphTools {
			if pipeline.Has(name) {
				t.Errorf("pipeline unexpectedly offered %q when devmap is absent from PATH", name)
			}
		}
		for _, grp := range []string{tools.GroupNav, tools.GroupNavLegacy} {
			if _, err := pipeline.Activate(grp); err == nil {
				t.Errorf("Activate(%q) succeeded when devmap is absent from PATH", grp)
			}
		}
	})

	t.Run("explicitly disabled via MANVI_MAP_BINARY=off", func(t *testing.T) {
		t.Setenv("MANVI_MAP_BINARY", "off")
		reg := newTestRegistry(t)
		native, pipeline, err := buildNativeTools(context.Background(), reg, nil, nil, e2eRepo(t))
		if err != nil {
			t.Fatalf("buildNativeTools: %v", err)
		}
		if native.CodeMapConfigured() {
			t.Fatal("native.CodeMapConfigured() = true when MANVI_MAP_BINARY=off, want false")
		}
		for _, name := range codeGraphTools {
			if pipeline.Has(name) {
				t.Errorf("pipeline unexpectedly offered %q when MANVI_MAP_BINARY=off", name)
			}
		}
	})

	t.Run("present via MANVI_MAP_BINARY", func(t *testing.T) {
		stubDevmapForTest(t)
		reg := newTestRegistry(t)
		native, pipeline, err := buildNativeTools(context.Background(), reg, nil, nil, e2eRepo(t))
		if err != nil {
			t.Fatalf("buildNativeTools: %v", err)
		}
		if !native.CodeMapConfigured() {
			t.Fatal("native.CodeMapConfigured() = false when MANVI_MAP_BINARY points to executable stub, want true")
		}
		for _, name := range codeGraphTools {
			if !pipeline.Has(name) {
				t.Errorf("pipeline missing %q when devmap is available", name)
			}
		}
	})
}
