//go:build !linux && !darwin

package sandbox

func newOSWatcher(string) (dirWatcher, error) {
	return nil, ErrWatcherUnsupported
}
