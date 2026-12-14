//go:build linux

package serve

import (
	"bufio"
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

type platformHostSampler struct {
	diskPath string

	mu        sync.Mutex
	havePrev  bool
	prevTotal uint64
	prevIdle  uint64
}

func newPlatformHostSampler(diskPath string) *platformHostSampler {
	return &platformHostSampler{diskPath: diskPath}
}

func (p *platformHostSampler) Sample(_ context.Context) (HostResourceSample, error) {
	s := HostResourceSample{
		NumCPU: runtime.NumCPU(),
	}

	if cpuPct, ok := p.readCPUPercent(); ok {
		s.CPUPercent = cpuPct
	}
	readLinuxMeminfo(&s)
	readUnixDisk(p.diskPath, &s)
	return s, nil
}

func (p *platformHostSampler) readCPUPercent() (float64, bool) {
	total, idle, ok := readProcStatCPU()
	if !ok {
		return readLoadavgCPUPercent()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.havePrev {
		p.havePrev = true
		p.prevTotal = total
		p.prevIdle = idle
		return readLoadavgCPUPercent()
	}
	dTotal := total - p.prevTotal
	dIdle := idle - p.prevIdle
	p.prevTotal = total
	p.prevIdle = idle
	if dTotal == 0 {
		return 0, true
	}
	busy := float64(dTotal-dIdle) / float64(dTotal) * 100.0
	if busy < 0 {
		busy = 0
	}
	if busy > 100 {
		busy = 100
	}
	return busy, true
}

func readProcStatCPU() (total, idle uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0, false
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i := 1; i < len(fields); i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			continue
		}
		total += v
		// fields[4] = idle, fields[5] = iowait
		if i == 4 || i == 5 {
			idle += v
		}
	}
	return total, idle, total > 0
}

func readLoadavgCPUPercent() (float64, bool) {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0, false
	}
	load1, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, false
	}
	cpus := float64(max(1, runtime.NumCPU()))
	pct := (load1 / cpus) * 100.0
	if pct > 100 {
		pct = 100
	}
	return pct, true
}

func readLinuxMeminfo(s *HostResourceSample) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	var memTotalKB, memAvailKB, swapTotalKB, swapFreeKB int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			memTotalKB = v
		case "MemAvailable:":
			memAvailKB = v
		case "SwapTotal:":
			swapTotalKB = v
		case "SwapFree:":
			swapFreeKB = v
		}
	}
	if memTotalKB > 0 {
		s.MemoryTotalMiB = memTotalKB / 1024
		s.MemoryAvailableMiB = memAvailKB / 1024
		used := memTotalKB - memAvailKB
		if used < 0 {
			used = 0
		}
		s.MemoryUsedPercent = float64(used) / float64(memTotalKB) * 100.0
	}
	if swapTotalKB > 0 {
		swapUsed := swapTotalKB - swapFreeKB
		if swapUsed < 0 {
			swapUsed = 0
		}
		s.SwapUsedPercent = float64(swapUsed) / float64(swapTotalKB) * 100.0
	}
}

func readUnixDisk(path string, s *HostResourceSample) {
	if path == "" {
		path = "/"
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return
	}
	bsize := uint64(max(1, st.Bsize))
	totalBytes := st.Blocks * bsize
	availBytes := st.Bavail * bsize
	if totalBytes > 0 {
		s.DiskTotalMiB = int64(totalBytes / (1024 * 1024))
		s.DiskFreeMiB = int64(availBytes / (1024 * 1024))
		usedBytes := uint64(0)
		if totalBytes > availBytes {
			usedBytes = totalBytes - availBytes
		}
		s.DiskUsedPercent = float64(usedBytes) / float64(totalBytes) * 100.0
	}
}
