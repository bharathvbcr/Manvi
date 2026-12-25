//go:build !linux

package sandbox

// heldRootCapabilities returns none: only Linux has capabilities.
func heldRootCapabilities(_ []string) []string { return nil }
