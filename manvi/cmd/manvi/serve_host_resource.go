package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// parseHostResourceEnv reads MANVI_HOST_RESOURCE_* environment variables into
// a serve.HostResourceConfig. Invalid values fail immediately with an error
// naming the variable.
func parseHostResourceEnv() (serve.HostResourceConfig, error) {
	var cfg serve.HostResourceConfig

	if v := strings.TrimSpace(os.Getenv("MANVI_HOST_RESOURCE_STATE_FILE")); v != "" {
		if !filepath.IsAbs(v) || strings.ContainsRune(v, '\x00') {
			return cfg, fmt.Errorf("MANVI_HOST_RESOURCE_STATE_FILE needs an absolute file path")
		}
		cfg.StateFile = filepath.Clean(v)
	}
	if v := strings.TrimSpace(os.Getenv("MANVI_HOST_RESOURCE_DISK_PATH")); v != "" {
		if strings.ContainsRune(v, '\x00') {
			return cfg, fmt.Errorf("MANVI_HOST_RESOURCE_DISK_PATH must not contain NUL bytes")
		}
		cfg.DiskPath = filepath.Clean(v)
	}
	if err := parseEnvDuration("MANVI_HOST_RESOURCE_POLL_INTERVAL", &cfg.PollInterval); err != nil {
		return cfg, err
	}
	if err := parseEnvDuration("MANVI_HOST_RESOURCE_STATE_MAX_AGE", &cfg.StateMaxAge); err != nil {
		return cfg, err
	}
	if err := parseEnvSamples("MANVI_HOST_RESOURCE_ENTER_SAMPLES", serve.MinHostResourceEnterSamples, &cfg.EnterSamples); err != nil {
		return cfg, err
	}
	if err := parseEnvSamples("MANVI_HOST_RESOURCE_EXIT_SAMPLES", serve.MinHostResourceExitSamples, &cfg.ExitSamples); err != nil {
		return cfg, err
	}
	if err := parseEnvPosInt("MANVI_HOST_RESOURCE_PRESSURE_ELEVATED", &cfg.Thresholds.PressureLevelElevated); err != nil {
		return cfg, err
	}
	if err := parseEnvPosInt("MANVI_HOST_RESOURCE_PRESSURE_SEVERE", &cfg.Thresholds.PressureLevelSevere); err != nil {
		return cfg, err
	}
	if err := parseEnvPosFloat("MANVI_HOST_RESOURCE_LOAD1_PER_CPU_ELEVATED", &cfg.Thresholds.Load1PerCPUElevated); err != nil {
		return cfg, err
	}
	if err := parseEnvPosFloat("MANVI_HOST_RESOURCE_MEM_AVAIL_ELEVATED_MIB", &cfg.Thresholds.MemAvailElevatedMiB); err != nil {
		return cfg, err
	}
	if err := parseEnvPosFloat("MANVI_HOST_RESOURCE_MEM_AVAIL_SEVERE_MIB", &cfg.Thresholds.MemAvailSevereMiB); err != nil {
		return cfg, err
	}
	if err := parseEnvPosFloat("MANVI_HOST_RESOURCE_SWAP_USED_ELEVATED_MIB", &cfg.Thresholds.SwapUsedElevatedMiB); err != nil {
		return cfg, err
	}
	if err := parseEnvPosFloat("MANVI_HOST_RESOURCE_DISK_FREE_ELEVATED_GIB", &cfg.Thresholds.DiskFreeElevatedGiB); err != nil {
		return cfg, err
	}
	if err := parseEnvPosFloat("MANVI_HOST_RESOURCE_DISK_FREE_SEVERE_GIB", &cfg.Thresholds.DiskFreeSevereGiB); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func isHostResourceFlag(name string) bool {
	for _, fl := range clidocs.ServeHostResourceFlags {
		if fl.Flag() == name {
			return true
		}
	}
	return false
}

// applyHostResourceValue parses and applies one --host-resource-* flag value to
// cfg. It reports whether flagName is a known host-resource flag.
func applyHostResourceValue(flagName, v string, cfg *serve.HostResourceConfig) (bool, error) {
	switch flagName {
	case clidocs.ServeFlagHostResourceStateFile.Flag():
		if !filepath.IsAbs(v) || strings.ContainsRune(v, '\x00') {
			return true, fmt.Errorf("--host-resource-state-file needs an absolute file path")
		}
		cfg.StateFile = filepath.Clean(v)
		return true, nil
	case clidocs.ServeFlagHostResourceDiskPath.Flag():
		if strings.ContainsRune(v, '\x00') {
			return true, fmt.Errorf("--host-resource-disk-path must not contain NUL bytes")
		}
		cfg.DiskPath = filepath.Clean(v)
		return true, nil
	case clidocs.ServeFlagHostResourcePollInterval.Flag():
		d, err := parsePosDuration(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.PollInterval = d
		return true, nil
	case clidocs.ServeFlagHostResourceStateMaxAge.Flag():
		d, err := parsePosDuration(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.StateMaxAge = d
		return true, nil
	case clidocs.ServeFlagHostResourceEnterSamples.Flag():
		n, err := parseSamples(flagName, v, serve.MinHostResourceEnterSamples)
		if err != nil {
			return true, err
		}
		cfg.EnterSamples = n
		return true, nil
	case clidocs.ServeFlagHostResourceExitSamples.Flag():
		n, err := parseSamples(flagName, v, serve.MinHostResourceExitSamples)
		if err != nil {
			return true, err
		}
		cfg.ExitSamples = n
		return true, nil
	case clidocs.ServeFlagHostResourcePressureElevated.Flag():
		n, err := parsePosInt(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.PressureLevelElevated = n
		return true, nil
	case clidocs.ServeFlagHostResourcePressureSevere.Flag():
		n, err := parsePosInt(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.PressureLevelSevere = n
		return true, nil
	case clidocs.ServeFlagHostResourceLoad1PerCPUElevated.Flag():
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.Load1PerCPUElevated = f
		return true, nil
	case clidocs.ServeFlagHostResourceMemAvailElevatedMiB.Flag():
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.MemAvailElevatedMiB = f
		return true, nil
	case clidocs.ServeFlagHostResourceMemAvailSevereMiB.Flag():
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.MemAvailSevereMiB = f
		return true, nil
	case clidocs.ServeFlagHostResourceSwapUsedElevatedMiB.Flag():
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.SwapUsedElevatedMiB = f
		return true, nil
	case clidocs.ServeFlagHostResourceDiskFreeElevatedGiB.Flag():
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.DiskFreeElevatedGiB = f
		return true, nil
	case clidocs.ServeFlagHostResourceDiskFreeSevereGiB.Flag():
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return true, err
		}
		cfg.Thresholds.DiskFreeSevereGiB = f
		return true, nil
	default:
		return false, nil
	}
}

// applyHostResourceFlag consumes one --host-resource-* flag at args[i] (in
// either space-separated or --flag=value form) and updates cfg. It returns
// (nextIndex, handled, err).
func applyHostResourceFlag(args []string, i int, cfg *serve.HostResourceConfig) (int, bool, error) {
	arg := args[i]
	if name, val, hasEq := strings.Cut(arg, "="); hasEq {
		if !isHostResourceFlag(name) {
			return i, false, nil
		}
		if val == "" {
			return i, true, fmt.Errorf("option %q requires a value (see: manvi serve --help)", name)
		}
		handled, err := applyHostResourceValue(name, val, cfg)
		return i, handled, err
	}
	if !isHostResourceFlag(arg) {
		return i, false, nil
	}
	if i+1 >= len(args) || args[i+1] == "" {
		return i, true, fmt.Errorf("option %q requires a value (see: manvi serve --help)", arg)
	}
	i++
	handled, err := applyHostResourceValue(arg, args[i], cfg)
	return i, handled, err
}

func parseEnvDuration(name string, dst *time.Duration) error {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil
	}
	d, err := parsePosDuration(name, v)
	if err != nil {
		return err
	}
	*dst = d
	return nil
}

func parseEnvPosInt(name string, dst *int) error {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil
	}
	n, err := parsePosInt(name, v)
	if err != nil {
		return err
	}
	*dst = n
	return nil
}

func parseEnvPosFloat(name string, dst *float64) error {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil
	}
	f, err := parsePosFloat(name, v)
	if err != nil {
		return err
	}
	*dst = f
	return nil
}

// parseEnvSamples reads a hysteresis sample count that may not go below
// floor, the value #467 set; an operator may only make it stricter.
func parseEnvSamples(name string, floor int, dst *int) error {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil
	}
	n, err := parseSamples(name, v, floor)
	if err != nil {
		return err
	}
	*dst = n
	return nil
}

func parseSamples(name, raw string, floor int) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < floor {
		return 0, fmt.Errorf("%s must be an integer >= %d (the default; it may only be raised), got %q", name, floor, raw)
	}
	return n, nil
}

func parsePosDuration(name, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive Go duration, got %q", name, raw)
	}
	return d, nil
}

func parsePosInt(name, raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be an integer >= 1, got %q", name, raw)
	}
	return n, nil
}

func parsePosFloat(name, raw string) (float64, error) {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, fmt.Errorf("%s must be a positive finite number, got %q", name, raw)
	}
	return f, nil
}
