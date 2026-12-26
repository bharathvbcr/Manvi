package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// episodeProcs lists the processes that belong to the episode in root: those working
// in it, and those whose environment names it, as a shell's PWD does. A process that
// left its group, its session and its parent is still found this way.
func episodeProcs(root string) []int {
	var found []int
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, dir := range dirs {
		pid, err := strconv.Atoi(filepath.Base(dir))
		if err != nil || pid == os.Getpid() {
			continue
		}
		cwd, _ := os.Readlink(filepath.Join(dir, "cwd"))
		inRoot := cwd == root || strings.HasPrefix(cwd, root+string(filepath.Separator))
		if !inRoot {
			env, _ := os.ReadFile(filepath.Join(dir, "environ")) //nolint:gosec // a /proc path from the glob above
			inRoot = bytes.Contains(env, []byte(root))
		}
		if inRoot {
			found = append(found, pid)
		}
	}
	return found
}

// killStragglers kills what an episode left running and returns how many processes
// that was. An agent's detached test loop would otherwise take CPU from every
// episode after it.
func killStragglers(root string) int {
	killed := map[int]bool{}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		// A dead process has no cwd or environment, so it is not found again.
		left := episodeProcs(root)
		if len(left) == 0 {
			break
		}
		for _, pid := range left {
			killed[pid] = true
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	return len(killed)
}
