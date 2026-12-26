package waylodepr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary is its own fake waylode-worktree. In fakeModeEnv's "echo"
// mode it reports what it was started with; in "loop" mode it is a stale
// waylode-worktree whose pr goes back to Manvi, which runs Run again, nested
// at most loopCap deep so a missing guard shows as "looped" rather than as a
// fork bomb.
const (
	fakeModeEnv  = "WAYLODEPR_TEST_FAKE"
	fakeDepthEnv = "WAYLODEPR_TEST_DEPTH"
	loopCap      = 4
)

func TestMain(m *testing.M) {
	switch os.Getenv(fakeModeEnv) {
	case "echo":
		out, _ := json.Marshal(map[string]any{"active": os.Getenv(EnvActive), "args": os.Args[1:]})
		fmt.Println(string(out))
		os.Exit(0)
	case "loop":
		depth, _ := strconv.Atoi(os.Getenv(fakeDepthEnv))
		if depth >= loopCap {
			fmt.Println(`{"looped":true}`)
			os.Exit(0)
		}
		_ = os.Setenv(fakeDepthEnv, strconv.Itoa(depth+1))
		out, err := Run(context.Background(), ".", os.Args[2:len(os.Args)-3], time.Minute)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(string(out))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func useSelfAsFake(t *testing.T, mode string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvBinary, self)
	t.Setenv(fakeModeEnv, mode)
	t.Setenv(fakeDepthEnv, "0")
	t.Setenv(EnvActive, "")
}

func TestRunMarksTheChildWithTheCallItRuns(t *testing.T) {
	useSelfAsFake(t, "echo")
	root := t.TempDir()
	out, err := Run(t.Context(), root, []string{"sync", "--offline"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Active string   `json:"active"`
		Args   []string `json:"args"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("fake output %q: %v", out, err)
	}
	if got.Active != "pr sync" {
		t.Fatalf("child saw %s=%q, want %q", EnvActive, got.Active, "pr sync")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"pr", "sync", "--offline", "--repo", resolved, "--json"}
	if strings.Join(got.Args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("child argv = %q, want %q", got.Args, want)
	}
}

// The loop itself: a waylode-worktree that hands pr back to Manvi. The inner
// Manvi refuses, and the outer call fails naming the loop, at depth one.
func TestAWaylodeThatRoutesPRBackToManviFailsLoudlyInsteadOfLooping(t *testing.T) {
	useSelfAsFake(t, "loop")
	out, err := Run(t.Context(), t.TempDir(), []string{"cluster"}, time.Minute)
	if err == nil {
		t.Fatalf("the loop was not refused; the outer call returned %s", out)
	}
	for _, want := range []string{"re-entered", "routes pr back to Manvi", "pr cluster", EnvActive} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

func TestRunRefusesBeforeStartingAnythingWhenAlreadyInsideAPRCall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(EnvBinary, filepath.Join(dir, "never-resolved"))
	t.Setenv(EnvActive, "pr plan")
	_, err := Run(t.Context(), dir, []string{"dry-run"}, time.Minute)
	if !errors.Is(err, ErrReentered) {
		t.Fatalf("err = %v, want ErrReentered", err)
	}
	if errors.Is(err, ErrUnavailable) {
		t.Fatalf("a re-entry was reported as an unresolved binary: %v", err)
	}
}

func TestRunReportsAnUnresolvableBinaryAsUnavailable(t *testing.T) {
	t.Setenv(EnvActive, "")
	t.Setenv(EnvBinary, filepath.Join(t.TempDir(), "does-not-exist"))
	if _, err := Run(t.Context(), t.TempDir(), []string{"sync"}, time.Minute); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}
