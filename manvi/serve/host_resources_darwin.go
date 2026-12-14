//go:build darwin

package serve

import (
	"context"
	"runtime"

	"golang.org/x/sys/unix"
)

type platformHostSampler struct {
	diskPath string
}

func newPlatformHostSampler(diskPath string) *platformHostSampler {
	return &platformHostSampler{diskPath: diskPath}
}

func (p *platformHostSampler) Sample(_ context.Context) (HostResourceSample, error) {
	s := HostResourceSample{
		NumCPU: runtime.NumCPU(),
	}
	if totalBytes, err := unix.SysctlUint64("hw.memsize"); err == nil && totalBytes > 0 {
		s.MemoryTotalMiB = int64(totalBytes / (1024 * 1024))
		// Without cgo mach host_statistics64, report conservative available estimate.
		s.MemoryAvailableMiB = s.MemoryTotalMiB / 2
	}
	path := p.diskPath
	if path == "" {
		path = "/"
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err == nil {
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
	return s, nil
}
