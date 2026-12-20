//go:build !linux

package sandbox

// ProbeLandlockABI reports that Linux Landlock is unavailable on non-Linux hosts.
func ProbeLandlockABI() (int, bool) {
	return 0, false
}

// ApplyLandlockAndSeccomp fails closed on non-Linux hosts.
func ApplyLandlockAndSeccomp(_ LandlockPolicy) error {
	return ErrLandlockUnsupported
}

// RunLandlockExec fails closed on non-Linux hosts.
func RunLandlockExec(_ []string) error {
	return ErrLandlockUnsupported
}
