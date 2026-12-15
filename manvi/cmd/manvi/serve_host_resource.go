package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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

// applyHostResourceFlag consumes one --host-resource-* flag at args[i] and
// updates cfg. It returns (nextIndex, handled, err).
func applyHostResourceFlag(args []string, i int, cfg *serve.HostResourceConfig) (int, bool, error) {
	flagName := args[i]
	nextVal := func() (string, error) {
		if i+1 >= len(args) {
			return "", fmt.Errorf("%s needs a value", flagName)
		}
		i++
		return args[i], nil
	}
	switch flagName {
	case "--host-resource-state-file":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		if !filepath.IsAbs(v) || strings.ContainsRune(v, '\x00') {
			return i, true, fmt.Errorf("--host-resource-state-file needs an absolute file path")
		}
		cfg.StateFile = filepath.Clean(v)
		return i, true, nil
	case "--host-resource-disk-path":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		if strings.ContainsRune(v, '\x00') {
			return i, true, fmt.Errorf("--host-resource-disk-path must not contain NUL bytes")
		}
		cfg.DiskPath = filepath.Clean(v)
		return i, true, nil
	case "--host-resource-poll-interval":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		d, err := parsePosDuration(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.PollInterval = d
		return i, true, nil
	case "--host-resource-state-max-age":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		d, err := parsePosDuration(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.StateMaxAge = d
		return i, true, nil
	case "--host-resource-enter-samples":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		n, err := parseSamples(flagName, v, serve.MinHostResourceEnterSamples)
		if err != nil {
			return i, true, err
		}
		cfg.EnterSamples = n
		return i, true, nil
	case "--host-resource-exit-samples":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		n, err := parseSamples(flagName, v, serve.MinHostResourceExitSamples)
		if err != nil {
			return i, true, err
		}
		cfg.ExitSamples = n
		return i, true, nil
	case "--host-resource-pressure-elevated":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		n, err := parsePosInt(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.PressureLevelElevated = n
		return i, true, nil
	case "--host-resource-pressure-severe":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		n, err := parsePosInt(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.PressureLevelSevere = n
		return i, true, nil
	case "--host-resource-load1-per-cpu-elevated":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.Load1PerCPUElevated = f
		return i, true, nil
	case "--host-resource-mem-avail-elevated-mib":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.MemAvailElevatedMiB = f
		return i, true, nil
	case "--host-resource-mem-avail-severe-mib":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.MemAvailSevereMiB = f
		return i, true, nil
	case "--host-resource-swap-used-elevated-mib":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.SwapUsedElevatedMiB = f
		return i, true, nil
	case "--host-resource-disk-free-elevated-gib":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.DiskFreeElevatedGiB = f
		return i, true, nil
	case "--host-resource-disk-free-severe-gib":
		v, err := nextVal()
		if err != nil {
			return i, true, err
		}
		f, err := parsePosFloat(flagName, v)
		if err != nil {
			return i, true, err
		}
		cfg.Thresholds.DiskFreeSevereGiB = f
		return i, true, nil
	default:
		return i, false, nil
	}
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
