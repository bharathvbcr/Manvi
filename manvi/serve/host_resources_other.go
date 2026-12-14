//go:build !linux && !darwin

package serve

import (
	"context"
	"runtime"
)

type platformHostSampler struct {
	diskPath string
}

func newPlatformHostSampler(diskPath string) *platformHostSampler {
	return &platformHostSampler{diskPath: diskPath}
}

func (p *platformHostSampler) Sample(_ context.Context) (HostResourceSample, error) {
	return HostResourceSample{
		NumCPU: runtime.NumCPU(),
	}, nil
}
