//go:build !windows

package serve

// reserveFaultStack does nothing here: signals are handled on a stack of their
// own. See the Windows version.
func reserveFaultStack() {}
