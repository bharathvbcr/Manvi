package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestServeHostResourceEnvAndFlagOverrides(t *testing.T) {
	stateEnv := filepath.Join(t.TempDir(), "env-state.json")
	stateFlag := filepath.Join(t.TempDir(), "flag-state.json")

	t.Setenv("MANVI_HOST_RESOURCE_STATE_FILE", stateEnv)
	t.Setenv("MANVI_HOST_RESOURCE_DISK_PATH", "/tmp")
	t.Setenv("MANVI_HOST_RESOURCE_POLL_INTERVAL", "3s")
	t.Setenv("MANVI_HOST_RESOURCE_STATE_MAX_AGE", "8s")
	t.Setenv("MANVI_HOST_RESOURCE_ENTER_SAMPLES", "4")
	t.Setenv("MANVI_HOST_RESOURCE_EXIT_SAMPLES", "6")
	t.Setenv("MANVI_HOST_RESOURCE_PRESSURE_ELEVATED", "2")
	t.Setenv("MANVI_HOST_RESOURCE_PRESSURE_SEVERE", "4")
	t.Setenv("MANVI_HOST_RESOURCE_LOAD1_PER_CPU_ELEVATED", "2.5")
	t.Setenv("MANVI_HOST_RESOURCE_MEM_AVAIL_ELEVATED_MIB", "4096")
	t.Setenv("MANVI_HOST_RESOURCE_MEM_AVAIL_SEVERE_MIB", "1536")
	t.Setenv("MANVI_HOST_RESOURCE_SWAP_USED_ELEVATED_MIB", "3072")
	t.Setenv("MANVI_HOST_RESOURCE_DISK_FREE_ELEVATED_GIB", "15")
	t.Setenv("MANVI_HOST_RESOURCE_DISK_FREE_SEVERE_GIB", "5")

	cfg, err := parseHostResourceEnv()
	if err != nil {
		t.Fatalf("parseHostResourceEnv: %v", err)
	}
	if cfg.StateFile != stateEnv || cfg.DiskPath != filepath.Clean("/tmp") || cfg.PollInterval != 3*time.Second || cfg.StateMaxAge != 8*time.Second {
		t.Fatalf("unexpected env cfg: %+v", cfg)
	}
	if cfg.EnterSamples != 4 || cfg.ExitSamples != 6 || cfg.Thresholds.MemAvailElevatedMiB != 4096 || cfg.Thresholds.MemAvailSevereMiB != 1536 {
		t.Fatalf("unexpected env thresholds: %+v", cfg)
	}
	if err := serve.ValidateHostResourceConfig(cfg); err != nil {
		t.Fatalf("ValidateHostResourceConfig(env): %v", err)
	}

	// CLI flags override environment variables.
	args := []string{
		"--host-resource-state-file", stateFlag,
		"--host-resource-poll-interval", "2s",
		"--host-resource-enter-samples", "7",
		"--host-resource-mem-avail-severe-mib", "1024",
	}
	for i := 0; i < len(args); i++ {
		next, handled, err := applyHostResourceFlag(args, i, &cfg)
		if err != nil || !handled {
			t.Fatalf("applyHostResourceFlag(%q) = (%d, %v, %v)", args[i], next, handled, err)
		}
		i = next
	}
	if cfg.StateFile != stateFlag || cfg.PollInterval != 2*time.Second || cfg.EnterSamples != 7 || cfg.Thresholds.MemAvailSevereMiB != 1024 {
		t.Fatalf("CLI flags did not override env: %+v", cfg)
	}
	if err := serve.ValidateHostResourceConfig(cfg); err != nil {
		t.Fatalf("ValidateHostResourceConfig(cli): %v", err)
	}
}

func TestServeHostResourceStartupValidationRejectsBadConfig(t *testing.T) {
	t.Run("relative state file env", func(t *testing.T) {
		t.Setenv("MANVI_HOST_RESOURCE_STATE_FILE", "relative/state.json")
		err := serveCommand(io.Discard, nil, []string{"--posture", "not-a-posture"})
		if err == nil || !strings.Contains(err.Error(), "MANVI_HOST_RESOURCE_STATE_FILE") {
			t.Fatalf("want error naming MANVI_HOST_RESOURCE_STATE_FILE, got %v", err)
		}
	})

	t.Run("inverted mem severe > elevated", func(t *testing.T) {
		err := serveCommand(io.Discard, nil, []string{
			"--host-resource-mem-avail-elevated-mib", "1024",
			"--host-resource-mem-avail-severe-mib", "2048",
		})
		if err == nil || !strings.Contains(err.Error(), "mem_avail_severe_mib") {
			t.Fatalf("want error about mem_avail_severe_mib, got %v", err)
		}
	})

	t.Run("negative poll interval flag", func(t *testing.T) {
		err := serveCommand(io.Discard, nil, []string{
			"--host-resource-poll-interval", "-1s",
		})
		if err == nil || !strings.Contains(err.Error(), "--host-resource-poll-interval") {
			t.Fatalf("want error naming --host-resource-poll-interval, got %v", err)
		}
	})
}

// TestServeHostResourceSampleCountsCannotGoBelowTheFloor pins the #467
// hysteresis as a floor: 3 samples to enter a tier and 5 to leave it.
// Operators may raise either, never lower it.
func TestServeHostResourceSampleCountsCannotGoBelowTheFloor(t *testing.T) {
	for _, tc := range []struct {
		env, value string
	}{
		{"MANVI_HOST_RESOURCE_ENTER_SAMPLES", "1"},
		{"MANVI_HOST_RESOURCE_ENTER_SAMPLES", "2"},
		{"MANVI_HOST_RESOURCE_EXIT_SAMPLES", "1"},
		{"MANVI_HOST_RESOURCE_EXIT_SAMPLES", "4"},
	} {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.env, tc.value)
			if _, err := parseHostResourceEnv(); err == nil || !strings.Contains(err.Error(), tc.env) {
				t.Fatalf("want %s=%s refused, got %v", tc.env, tc.value, err)
			}
		})
	}
	for _, tc := range []struct {
		flag, value string
	}{
		{"--host-resource-enter-samples", "2"},
		{"--host-resource-exit-samples", "4"},
	} {
		var cfg serve.HostResourceConfig
		if _, _, err := applyHostResourceFlag([]string{tc.flag, tc.value}, 0, &cfg); err == nil || !strings.Contains(err.Error(), tc.flag) {
			t.Fatalf("want %s %s refused, got %v", tc.flag, tc.value, err)
		}
	}
	t.Setenv("MANVI_HOST_RESOURCE_ENTER_SAMPLES", "3")
	t.Setenv("MANVI_HOST_RESOURCE_EXIT_SAMPLES", "5")
	cfg, err := parseHostResourceEnv()
	if err != nil || cfg.EnterSamples != 3 || cfg.ExitSamples != 5 {
		t.Fatalf("the floor values themselves must be accepted: cfg=%+v err=%v", cfg, err)
	}
	if err := serve.ValidateHostResourceConfig(serve.HostResourceConfig{EnterSamples: 2}); err == nil {
		t.Fatal("ValidateHostResourceConfig accepted enter samples below the floor")
	}
	if err := serve.ValidateHostResourceConfig(serve.HostResourceConfig{ExitSamples: 4}); err == nil {
		t.Fatal("ValidateHostResourceConfig accepted exit samples below the floor")
	}
}
