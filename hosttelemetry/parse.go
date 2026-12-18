package hosttelemetry

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
)

// ParseProcLoadavg parses the 1-minute load average from Linux /proc/loadavg.
func ParseProcLoadavg(content string) (float64, bool) {
	fields := strings.Fields(content)
	if len(fields) < 1 {
		return 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

// ParseProcMeminfo parses Linux /proc/meminfo into physical memory bytes
// (MemTotal), available memory in MiB (MemAvailable), swap used bytes
// (SwapTotal - SwapFree), and total swap bytes (SwapTotal). Missing fields are
// returned as nil, never zero.
func ParseProcMeminfo(content string) (physBytes *uint64, memAvailMiB *float64, swapUsedBytes *uint64, swapTotalBytes *uint64) {
	var (
		hasMemTotal  bool
		memTotalKB   float64
		hasMemAvail  bool
		memAvailKB   float64
		hasSwapTotal bool
		swapTotalKB  float64
		hasSwapFree  bool
		swapFreeKB   float64
	)
	for line := range strings.SplitSeq(content, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		val, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			continue
		}
		switch strings.TrimSpace(key) {
		case "MemTotal":
			memTotalKB = val
			hasMemTotal = true
		case "MemAvailable":
			memAvailKB = val
			hasMemAvail = true
		case "SwapTotal":
			swapTotalKB = val
			hasSwapTotal = true
		case "SwapFree":
			swapFreeKB = val
			hasSwapFree = true
		}
	}
	if hasMemTotal {
		b := uint64(memTotalKB * 1024.0)
		physBytes = &b
	}
	if hasMemAvail {
		memAvailMiB = Float64Ptr(memAvailKB / 1024.0)
	}
	if hasSwapTotal {
		b := uint64(swapTotalKB * 1024.0)
		swapTotalBytes = &b
	}
	if hasSwapTotal && hasSwapFree {
		usedKB := swapTotalKB - swapFreeKB
		if usedKB < 0 {
			usedKB = 0
		}
		b := uint64(usedKB * 1024.0)
		swapUsedBytes = &b
	}
	return physBytes, memAvailMiB, swapUsedBytes, swapTotalBytes
}

// ParseDarwinLoadavg parses the raw bytes returned by sysctl vm.loadavg
// (struct loadavg: uint32 ldavg[3], padding/long fscale).
func ParseDarwinLoadavg(raw []byte) (float64, bool) {
	if len(raw) < 24 {
		return 0, false
	}
	ld0 := binary.LittleEndian.Uint32(raw[0:4])
	fscale := binary.LittleEndian.Uint64(raw[16:24])
	if fscale == 0 {
		return 0, false
	}
	return float64(ld0) / float64(fscale), true
}

// ParseDarwinSwapUsage parses the raw bytes returned by sysctl vm.swapusage
// (struct xsw_usage: uint64 total, uint64 avail, uint64 used, ...) and returns
// total and used swap in bytes.
func ParseDarwinSwapUsage(raw []byte) (totalBytes, usedBytes uint64, ok bool) {
	if len(raw) < 24 {
		return 0, 0, false
	}
	totalBytes = binary.LittleEndian.Uint64(raw[0:8])
	usedBytes = binary.LittleEndian.Uint64(raw[16:24])
	return totalBytes, usedBytes, true
}

// ParseDarwinVMStat parses `/usr/bin/vm_stat` output into available memory in
// MiB ((free + inactive + purgeable pages) * page size).
func ParseDarwinVMStat(content string) (float64, bool) {
	var (
		pageSize  uint64
		freePages uint64
		inactive  uint64
		purgeable uint64
		hasFree   bool
	)
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if pageSize == 0 && strings.Contains(line, "page size of ") {
			_, after, ok := strings.Cut(line, "page size of ")
			if ok {
				numStr, _, _ := strings.Cut(after, " ")
				if ps, err := strconv.ParseUint(strings.TrimSpace(numStr), 10, 64); err == nil && ps > 0 {
					pageSize = ps
				}
			}
			continue
		}
		key, valStr, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		valStr = strings.TrimSuffix(strings.TrimSpace(valStr), ".")
		val, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Pages free":
			freePages = val
			hasFree = true
		case "Pages inactive":
			inactive = val
		case "Pages purgeable":
			purgeable = val
		}
	}
	if pageSize == 0 || !hasFree {
		return 0, false
	}
	availBytes := float64(freePages+inactive+purgeable) * float64(pageSize)
	return availBytes / bytesPerMiB, true
}
