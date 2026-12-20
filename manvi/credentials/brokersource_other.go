//go:build !(darwin || linux || freebsd || netbsd || openbsd)

package credentials

// InstallBrokerFallbackFromEnv is a no-op on non-Unix platforms (no Windows
// Named Pipes IPC).
func InstallBrokerFallbackFromEnv() (bool, error) {
	return false, nil
}
