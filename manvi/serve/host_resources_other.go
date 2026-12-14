//go:build !linux && !darwin

package serve

import "context"

// hostResourceSensorsSupported reports whether this platform has a sensor
// implementation; without one the steward runs inactive.
const hostResourceSensorsSupported = false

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
