package sandbox

import (
	"fmt"
	"runtime"
)

// ContainmentBackend identifies the active local OS containment backend
// resolved by ProbeHostContainment.
type ContainmentBackend string

const (
	ContainmentBackendUnavailable ContainmentBackend = "unavailable"
	ContainmentBackendBwrap       ContainmentBackend = "bwrap"
	ContainmentBackendLandlock    ContainmentBackend = "landlock"
	ContainmentBackendSeatbelt    ContainmentBackend = "seatbelt"
)

// HostContainmentProbe reports the result of probing local OS containment
// backends on the current host.
type HostContainmentProbe struct {
	Backend      ContainmentBackend
	LauncherPath string
	LandlockABI  int
	PrimaryErr   error
	FallbackErr  error
}

// Available reports whether a local OS containment backend is ready.
func (p HostContainmentProbe) Available() bool {
	return p.Backend != "" && p.Backend != ContainmentBackendUnavailable
}

// Err returns nil when a containment backend is available, or a combined error
// describing both primary and fallback failures when containment is unavailable.
func (p HostContainmentProbe) Err() error {
	if p.Available() {
		return nil
	}
	switch {
	case p.PrimaryErr != nil && p.FallbackErr != nil:
		return fmt.Errorf("%w (landlock fallback unavailable: %w)", p.PrimaryErr, p.FallbackErr)
	case p.PrimaryErr != nil:
		return p.PrimaryErr
	case p.FallbackErr != nil:
		return p.FallbackErr
	default:
		return fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
	}
}
