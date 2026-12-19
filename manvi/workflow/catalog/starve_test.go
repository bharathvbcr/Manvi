package catalog

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

const lockHogHelperEnv = "MANVI_CATALOG_LOCK_HOG_HELPER"

// lockHog is the second process for the starvation test: it takes the entry's
// lock the way every writer does, holds it for lockHogHold, releases it and
// takes it again at once, until its parent closes its stdin.
func lockHog(spec string) int {
	var in struct{ Root, ID string }
	if err := json.Unmarshal([]byte(spec), &in); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	dir, err := os.OpenRoot(filepath.Join(in.Root, in.ID))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defer func() { _ = dir.Close() }()
	stop := make(chan struct{})
	go func() {
		_, _ = os.Stdin.Read(make([]byte, 1))
		close(stop)
	}()
	s := Store{Root: in.Root}
	for n := 0; ; n++ {
		select {
		case <-stop:
			return 0
		default:
		}
		unlock, err := s.lockCurrent(dir, in.ID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "lockCurrent:", err)
			return 1
		}
		if n == 0 {
			fmt.Println("holding")
		}
		time.Sleep(lockHogHold)
		unlock()
	}
}

const lockHogHold = 50 * time.Millisecond

// flock keeps no queue, so a writer that releases the entry lock and retakes it
// at once left a waiter in another process only the instant between to find it
// free: polling every 5ms against a 50ms hold, Revoke lost nearly
// every race and failed after lockWait. The gate in front of the lock queues the
// waiter, so each Revoke waits about one hold.
func TestAWriterInALoopDoesNotStarveAnotherProcessesWriter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("re-executes the test binary with POSIX plumbing")
	}
	savedWait := lockWait
	t.Cleanup(func() { lockWait = savedWait })
	lockWait = time.Second

	s := Store{Root: t.TempDir()}
	e, err := s.Put(catalogFixture(t, "1"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := json.Marshal(struct{ Root, ID string }{s.Root, e.ID})
	if err != nil {
		t.Fatal(err)
	}
	helperCtx, killHelper := context.WithCancel(context.Background())
	defer killHelper()
	cmd := exec.CommandContext(helperCtx, os.Args[0]) // #nosec G204 G702 -- re-executes this test binary; the environment selects the helper role
	cmd.Env = append(os.Environ(), lockHogHelperEnv+"="+string(spec))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var helperErr safeBuffer
	cmd.Stderr = &helperErr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stopHelper := func() {
		if stopped {
			return
		}
		stopped = true
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("the lock hog failed: %v\n%s", err, helperErr.String())
		}
	}
	t.Cleanup(stopHelper)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "holding\n" {
		t.Fatalf("the lock hog never took the lock: %q %v\n%s", line, err, helperErr.String())
	}

	const rounds = 10
	start := time.Now()
	for i := 0; i < rounds; i++ {
		if err := s.Approve(e.ID, e.Revision, e.SHA256); err != nil {
			t.Fatalf("round %d: Approve: %v", i, err)
		}
		if err := s.Revoke(e.ID, e.Revision, e.SHA256); err != nil {
			t.Fatalf("round %d: Revoke: %v", i, err)
		}
	}
	t.Logf("%d writes against a looping holder took %v", 2*rounds, time.Since(start))
	stopHelper()
}
