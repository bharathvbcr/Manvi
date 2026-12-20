//go:build !linux && !darwin

package hosttelemetry

import (
	"context"
	"runtime"
	"time"
)

// SensorsSupported reports whether this platform has native host telemetry
// sensors.
func SensorsSupported() bool { return false }

// Sample returns an incomplete snapshot naming all required sensors as missing
// on unsupported platforms.
func Sample(_ context.Context, _ string) HostSnapshot {
	cpus := runtime.NumCPU()
	if cpus < 1 {
		cpus = 1
	}
	return HostSnapshot{
		Envelope: Envelope{
			SchemaVersion: SchemaVersion,
			Kind:          KindHostSnapshot,
		},
		CPUs:            cpus,
		SampledAtUnixMS: time.Now().UnixMilli(),
		Missing: []string{
			SensorDiskFreeGiB,
			SensorLoad1PerCPU,
			SensorMemAvailMiB,
			SensorSwapUsedMiB,
		},
	}
}
