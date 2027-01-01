package proctree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// TestMain stands in for the programs the tests start: "parent" starts "child"
// and, asked to, outlives it; "child" writes a file after a while.
func TestMain(m *testing.M) {
	mark := os.Getenv("PROCTREE_TEST_MARK")
	switch os.Getenv("PROCTREE_TEST_ROLE") {
	case "":
		os.Exit(m.Run())
	case "child":
		if err := os.WriteFile(mark+".started", nil, 0o600); err != nil { //nolint:gosec // this test binary on the test's own path
			os.Exit(1)
		}
		time.Sleep(childDelay)
		_ = os.WriteFile(mark, nil, 0o600) //nolint:gosec // this test binary on the test's own path
	default:
		self, _ := os.Executable()
		child := exec.CommandContext(context.Background(), self) //nolint:gosec // this test binary on the test's own path
		child.Env = append(os.Environ(), "PROCTREE_TEST_ROLE=child")
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
		for !exists(mark + ".started") {
			time.Sleep(5 * time.Millisecond)
		}
		if os.Getenv("PROCTREE_TEST_ROLE") == "parent" {
			time.Sleep(time.Minute)
		}
		os.Exit(3)
	}
}

const childDelay = 1500 * time.Millisecond

func exists(path string) bool {
	_, err := os.Stat(path) //nolint:gosec // this test binary on the test's own path
	return err == nil
}

func command(t *testing.T, ctx context.Context, role, mark string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, self) //nolint:gosec // this test binary on the test's own path
	cmd.Env = append(os.Environ(), "PROCTREE_TEST_ROLE="+role, "PROCTREE_TEST_MARK="+mark)
	cmd.WaitDelay = 5 * time.Second
	proc.ConfigureGroup(cmd)
	return cmd
}

func TestTheContextEndsWhatTheChildStarted(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for !exists(mark+".started") && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if err := Run(command(t, ctx, "parent", mark)); err == nil {
		t.Fatal("a cancelled child ended without an error")
	}
	time.Sleep(childDelay + 500*time.Millisecond)
	if exists(mark) {
		t.Fatal("what the child started outlived its context")
	}
}

func TestRunEndsWhatTheChildLeftBehind(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	cmd := command(t, t.Context(), "leaver", mark)
	err := Run(cmd)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("Run = %v, want the child's own exit status 3", err)
	}
	time.Sleep(childDelay + 500*time.Millisecond)
	if exists(mark) {
		t.Fatal("what the child left behind went on")
	}
}

func TestCloseEndsNothing(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	cmd := command(t, t.Context(), "leaver", mark)
	tree, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	tree.Close()
	for limit := time.Now().Add(20 * time.Second); !exists(mark); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("closing the tree ended what the child left behind")
		}
	}
	tree.Close()
}

func TestAProgramThatIsNotThereIsAnErrorOfTheStart(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "none.exe")) //nolint:gosec // this test binary on the test's own path
	proc.ConfigureGroup(cmd)
	if err := Run(cmd); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Run = %v, want not found", err)
	}
}

func TestAnEndedContextStartsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mark := filepath.Join(t.TempDir(), "mark")
	if err := Run(command(t, ctx, "parent", mark)); err == nil {
		t.Fatal("Run started a child after its context ended")
	}
}
