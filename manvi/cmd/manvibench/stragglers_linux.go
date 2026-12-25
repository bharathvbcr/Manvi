package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const prSetChildSubreaper = 36

// adoptStragglers makes this process the parent of any descendant whose own
// parent exits, so one that left its process group can still be found.
func adoptStragglers() {
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
}

type procInfo struct {
	parent int
	state  string
	start  string // clock ticks since boot; with the pid it names one process
}

func readProcs() map[int]procInfo {
	procs := map[int]procInfo{}
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, path := range stats {
		raw, err := os.ReadFile(path) //nolint:gosec // a /proc path from the glob above
		if err != nil {
			continue
		}
		// The command name is in parentheses and may itself contain any character.
		_, rest, ok := strings.Cut(string(raw[strings.LastIndexByte(string(raw), ')'):]), " ")
		fields := strings.Fields(rest)
		pid, pidErr := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		if !ok || pidErr != nil || len(fields) < 20 {
			continue
		}
		parent, _ := strconv.Atoi(fields[1])
		procs[pid] = procInfo{parent: parent, state: fields[0], start: fields[19]}
	}
	return procs
}

// descendants maps the pid of every process below this one to its start time.
func descendants() map[int]procInfo {
	procs := readProcs()
	self := os.Getpid()
	found := map[int]procInfo{}
	for pid, info := range procs {
		for up, hops := info.parent, 0; up > 1 && hops < len(procs); up, hops = procs[up].parent, hops+1 {
			if up == self {
				found[pid] = info
				break
			}
		}
	}
	return found
}

// killStragglers kills every descendant that was not there before the episode and
// returns how many were still running. An agent's detached test loop would
// otherwise take CPU from every episode after it.
func killStragglers(before map[int]procInfo) int {
	killed := map[int]bool{}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		left := 0
		for pid, info := range descendants() {
			if old, ok := before[pid]; ok && old.start == info.start {
				continue
			}
			left++
			if info.state == "Z" {
				var status syscall.WaitStatus
				_, _ = syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
				continue
			}
			killed[pid] = true
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if left == 0 {
			break
		}
	}
	return len(killed)
}
