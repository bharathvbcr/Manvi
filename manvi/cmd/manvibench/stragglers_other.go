//go:build !linux

package main

// Only Linux shows another process's folder and environment, so elsewhere cleanup
// ends with the process group.
func killStragglers(string) int { return 0 }
