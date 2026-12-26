package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestScheduledTurnIsJudgedByItsFolder(t *testing.T) {
	root := hp.Repo(t)
	defer setProjectRootForTest(root)()
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "dcstore").Dir, "dcstore")
	ctx := hostprogram.WithHost(t.Context(), hostprogram.Component{Path: binary})
	store := session.NewStore(t.TempDir())
	defer func() { _ = store.Close() }()
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	err = executeScheduledSessionTurn(ctx, reg, io.Discard, store, session.Schedule{ID: "1", SessionID: "s", WorkDir: root, PermissionMode: "ask"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no program to run") {
		t.Errorf("err = %v", err)
	}
}

// A value with no separator would name a file in the folder Manvi was started
// in; it is not taken as a path, and "off" turns the program off.
func TestASettingIsAPathOnlyWithASeparator(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, value := range []string{"off", "dcstore", "none"} {
		if err := os.WriteFile(filepath.Join(dir, value), []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- a test program.
			t.Fatal(err)
		}
		t.Setenv("MANVI_STORE_BINARY", value)
		found := component("MANVI_STORE_BINARY", "dcstore")
		if isExecutableFile(found.Path) || isExecutableFile(toolBinary("MANVI_STORE_BINARY", "dcstore")) {
			t.Errorf("%q runs %s", value, found.Path)
		}
		if _, err := found.For(context.Background(), hp.Repo(t)); err == nil {
			t.Errorf("%q was not refused", value)
		}
	}
	t.Setenv("MANVI_STORE_BINARY", "."+string(filepath.Separator)+"dcstore")
	if got := toolBinary("MANVI_STORE_BINARY", "dcstore"); !isExecutableFile(got) {
		t.Errorf("a path the person gave is %q", got)
	}
}
