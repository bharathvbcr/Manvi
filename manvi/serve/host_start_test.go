package serve

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// programName is name as a program's file is named here: Windows finds one only
// by its extension. Nothing runs these stand-ins.
func programName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// storeIn is a context whose one store lies in the folder dir.
func storeIn(t *testing.T, dir string) context.Context {
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(dir, "target"), programName("dcstore")).Dir, "dcstore")
	return hostprogram.WithHost(t.Context(), hostprogram.Component{Path: binary})
}

func TestManagedRunWithoutAHarnessIsJudgedByItsFolder(t *testing.T) {
	started := false
	runner := stopFixture(t, func(context.Context, codingagent.Options) (ManagedSession, error) {
		started = true
		return nil, context.Canceled
	})
	run, _, err := runner.run(t.Context(), "run")
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.Prepare(storeIn(t, run.Cwd), json.RawMessage(`{"id":"run","request_id":"launch","expected_revision":1}`))
	if err == nil || !strings.Contains(err.Error(), "no program to run") {
		t.Errorf("prepare: %v", err)
	}
	if started {
		t.Error("the session was started")
	}
	if after, _, err := runner.run(t.Context(), "run"); err != nil || after.State != "prepared" {
		t.Errorf("the attempt was claimed: %q %v", after.State, err)
	}
}

func TestMaviStartIsJudgedByItsFolder(t *testing.T) {
	started := false
	runner, err := NewMaviManagedRunner(func(context.Context, codingagent.Options) (ManagedSession, error) {
		started = true
		return nil, context.Canceled
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Close() }()
	root := hp.Repo(t)
	params, err := json.Marshal(MaviStartParams{SessionID: "s", Provider: "codex", Cwd: root, Mode: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	_, e := runner.MaviStart(storeIn(t, root), params)
	if e == nil || !strings.Contains(e.Message, "no program to run") {
		t.Errorf("start: %v", e)
	}
	if started {
		t.Error("the session was started")
	}
}
