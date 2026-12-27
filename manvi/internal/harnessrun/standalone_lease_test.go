package harnessrun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestStandaloneTaskLeaseIsValidatedByTheStore pins the fix-forward for #862.
// A standalone task (manvibench's pre-checked-out scope) once put a fixed token
// in the session that the native tools accepted without asking the lease
// store, so a write went through on a lease the store had never issued and
// would still have gone through after the store took it back. The lease must be
// the store's: valid when the pipeline is built, and refused once the store no
// longer honours it.
func TestStandaloneTaskLeaseIsValidatedByTheStore(t *testing.T) {
	storeBin := testsupport.DCStore(t)
	// BuildPipeline runs the store binary by name, as manvibench does.
	t.Setenv("PATH", filepath.Dir(storeBin)+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"}, {"config", "user.email", "h@test"}, {"config", "user.name", "h"},
		{"commit", "-q", "--allow-empty", "-m", "seed"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			testsupport.Unavailable(t, "git %v: %v %s", args, err, out)
		}
	}
	tmp := t.TempDir()

	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}
	pipe, err := BuildPipeline(context.Background(), PipelineConfig{
		Flags:                 reg,
		Root:                  root,
		ExecContainment:       devcouncil.ContainmentOff,
		ExecContainmentTmpDir: tmp,
		StandaloneTask: &dc.Task{
			ID:    "bench-lease",
			Title: "lease",
			PlannedFiles: []dc.PlannedFile{
				{Path: "**", AllowedChange: dc.ChangeModify},
				{Path: "**", AllowedChange: dc.ChangeCreate},
				{Path: "**", AllowedChange: dc.ChangeDelete},
			},
		},
		// Longer than the default, as a host with long episodes asks for.
		StandaloneLeaseTTL: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("BuildPipeline: %v", err)
	}
	defer pipe.Close()

	ctx := context.Background()
	state := pipe.Native.Session()
	if state.TaskID != "bench-lease" {
		t.Fatalf("session holds task %q, want bench-lease", state.TaskID)
	}
	client := storeguard.NewClient(t, storeBin, filepath.Join(tmp, "manvibench-store.sqlite"))
	valid, err := client.Valid(ctx, state.TaskID, state.Token)
	if err != nil || !valid {
		t.Fatalf("the session holds a lease the store did not issue: valid=%v err=%v", valid, err)
	}
	active, err := client.Active(ctx, state.TaskID)
	if err != nil || active == nil {
		t.Fatalf("Active: lease=%v err=%v", active, err)
	}
	expires, err := time.Parse(time.RFC3339, active.ExpiresAt)
	if err != nil {
		t.Fatalf("lease expiry %q: %v", active.ExpiresAt, err)
	}
	if left := time.Until(expires); left < 2*time.Hour {
		t.Fatalf("the standalone lease expires in %v; the episode asked for 3h and nothing renews it", left)
	}

	write := func(name string) tools.Result {
		return pipe.Tools.Run(ctx, tools.Call{
			ID: llm.CallID(name), Name: "devcouncil_write_file",
			Arguments: []byte(`{"path":"` + name + `","content":"x\n"}`),
		})
	}
	if res := write("before.txt"); res.IsError {
		t.Fatalf("write under a valid store lease was refused: %s (%s)", res.Text, res.Rule)
	}

	// The store takes the lease back. The tools must ask it, not the session.
	if _, err := client.Release(ctx, state.TaskID, state.Token); err != nil {
		t.Fatalf("Release: %v", err)
	}
	res := write("after.txt")
	if !res.Blocked || res.Rule != "lease.invalid" {
		t.Fatalf("write after the store released the lease = %+v, want a lease.invalid refusal", res)
	}
	if _, err := os.Stat(filepath.Join(root, "after.txt")); !os.IsNotExist(err) {
		t.Fatalf("after.txt was written on a released lease (stat err %v)", err)
	}
}

// Close ends the dcstore the pipeline started. It used to leave it running, one
// for every episode, and on Windows the live child kept the episode's directory
// from being removed.
func TestAClosedPipelineLeavesNoStoreRunning(t *testing.T) {
	storeBin := testsupport.DCStore(t)
	t.Setenv("PATH", filepath.Dir(storeBin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	storeguard.NoNewChildren(t, func() {
		pipe, err := BuildPipeline(context.Background(), PipelineConfig{
			Flags: reg, Root: t.TempDir(), ExecContainment: devcouncil.ContainmentOff,
			ExecContainmentTmpDir: t.TempDir(),
			StandaloneTask:        &dc.Task{ID: "bench-close", Title: "close"},
		})
		if err != nil {
			t.Fatal(err)
		}
		pipe.Close()
	})
}
