//go:build !linux

package main

type procInfo struct{}

// Only Linux can adopt a process that left its group, so elsewhere cleanup ends
// with the group.
func adoptStragglers() {}

func descendants() map[int]procInfo { return nil }

func killStragglers(map[int]procInfo) int { return 0 }
