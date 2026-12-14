//go:build !linux && !darwin

package serve

import "context"

func samplePlatformHostResources(_ context.Context, _ string) HostResourceSample {
	return HostResourceSample{
		Missing: []string{
			sensorDiskFreeGiB,
			sensorLoad1PerCPU,
			sensorMemAvailMiB,
			sensorSwapUsedMiB,
		},
	}
}
