package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// Containment ships off, the operator can turn it on, and a spelling the
// harness does not know is refused where it enters.
func TestExecContainmentFlag(t *testing.T) {
	reg := flags.New()
	if err := reg.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if got := execContainmentMode(reg); got != execContainmentOff {
		t.Errorf("default mode = %q, want off", got)
	}
	if err := reg.LoadConfig(map[string]string{execContainmentKey: "secrets"}); err != nil {
		t.Fatal(err)
	}
	if got := execContainmentMode(reg); got != execContainmentSecrets {
		t.Errorf("configured mode = %q, want secrets", got)
	}
	if err := reg.LoadConfig(map[string]string{execContainmentKey: "workspace"}); err != nil {
		t.Fatal(err)
	}
	if got := execContainmentMode(reg); got != execContainmentWorkspace {
		t.Errorf("configured mode = %q, want workspace", got)
	}
	bad := flags.New()
	if err := bad.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if err := bad.LoadConfig(map[string]string{execContainmentKey: "on"}); err == nil {
		t.Error("an unknown mode was accepted")
	}
	if got := execContainmentMode(flags.New()); got != execContainmentOff {
		t.Errorf("a registry without the key gave %q, want off", got)
	}
}

func TestExecContainmentStrictPostureDefaultsAndOverrides(t *testing.T) {
	newFullReg := func(t *testing.T, posture string) *flags.Registry {
		t.Helper()
		isolatedUserConfig(t)
		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		if posture != "" {
			if err := reg.Set(flags.Human, flags.HarnessPosture, posture); err != nil {
				t.Fatal(err)
			}
		}
		return reg
	}

	// Under strict posture at OriginDefault: darwin -> secrets, linux -> workspace, windows -> off.
	strictReg := newFullReg(t, flags.PostureStrict)
	if mode, origin := effectiveExecContainmentForOS(strictReg, "darwin"); mode != execContainmentSecrets || !strings.Contains(string(origin), flags.PostureStrict) {
		t.Errorf("strict/darwin = (%q, %q), want (secrets, harness.posture=strict/...)", mode, origin)
	}
	if mode, origin := effectiveExecContainmentForOS(strictReg, "linux"); mode != execContainmentWorkspace || !strings.Contains(string(origin), flags.PostureStrict) {
		t.Errorf("strict/linux = (%q, %q), want (workspace, harness.posture=strict/...)", mode, origin)
	}
	if mode, _ := effectiveExecContainmentForOS(strictReg, "windows"); mode != execContainmentOff {
		t.Errorf("strict/windows = %q, want off", mode)
	}

	// Under dev posture at OriginDefault: enables secret containment when a
	// host sandbox launcher is available, and falls back to off when none is.
	oldAvail := execContainmentLauncherAvailableForOS
	t.Cleanup(func() { execContainmentLauncherAvailableForOS = oldAvail })

	execContainmentLauncherAvailableForOS = func(goos string) bool {
		return goos == "darwin" || goos == "linux"
	}
	devReg := newFullReg(t, flags.PostureDev)
	if mode, origin := effectiveExecContainmentForOS(devReg, "darwin"); mode != execContainmentSecrets || !strings.Contains(string(origin), flags.PostureDev) {
		t.Errorf("dev/darwin (launcher available) = (%q, %q), want (secrets, harness.posture=dev/...)", mode, origin)
	}
	if mode, origin := effectiveExecContainmentForOS(devReg, "linux"); mode != execContainmentWorkspace || !strings.Contains(string(origin), flags.PostureDev) {
		t.Errorf("dev/linux (launcher available) = (%q, %q), want (workspace, harness.posture=dev/...)", mode, origin)
	}
	if mode, origin := effectiveExecContainmentForOS(devReg, "windows"); mode != execContainmentOff || origin != flags.OriginDefault {
		t.Errorf("dev/windows = (%q, %q), want (off, default)", mode, origin)
	}

	// Under yolo posture at OriginDefault: always off even when launchers exist.
	yoloReg := newFullReg(t, flags.PostureYolo)
	for _, goos := range []string{"darwin", "linux", "windows"} {
		if mode, origin := effectiveExecContainmentForOS(yoloReg, goos); mode != execContainmentOff || origin != flags.OriginDefault {
			t.Errorf("yolo/%s = (%q, %q), want (off, default)", goos, mode, origin)
		}
	}

	// When no host sandbox launcher is available, dev falls back to off while
	// strict stays fail-closed and explicit overrides still win.
	execContainmentLauncherAvailableForOS = func(string) bool { return false }
	for _, goos := range []string{"darwin", "linux", "windows"} {
		if mode, origin := effectiveExecContainmentForOS(devReg, goos); mode != execContainmentOff || origin != flags.OriginDefault {
			t.Errorf("dev/%s (no launcher) = (%q, %q), want (off, default)", goos, mode, origin)
		}
	}
	if mode, origin := effectiveExecContainmentForOS(strictReg, "darwin"); mode != execContainmentSecrets || !strings.Contains(string(origin), flags.PostureStrict) {
		t.Errorf("strict/darwin (no launcher) = (%q, %q), want (secrets, harness.posture=strict/...)", mode, origin)
	}
	if mode, origin := effectiveExecContainmentForOS(strictReg, "linux"); mode != execContainmentWorkspace || !strings.Contains(string(origin), flags.PostureStrict) {
		t.Errorf("strict/linux (no launcher) = (%q, %q), want (workspace, harness.posture=strict/...)", mode, origin)
	}

	// Explicit operator overrides take precedence over both strict and dev posture defaults.
	execContainmentLauncherAvailableForOS = func(goos string) bool { return goos == "darwin" || goos == "linux" }
	for _, posture := range []string{flags.PostureStrict, flags.PostureDev} {
		for _, explicit := range []string{execContainmentOff, execContainmentSecrets, execContainmentWorkspace} {
			reg := newFullReg(t, posture)
			if err := reg.Set(flags.Human, execContainmentKey, explicit); err != nil {
				t.Fatal(err)
			}
			for _, goos := range []string{"darwin", "linux"} {
				if mode, origin := effectiveExecContainmentForOS(reg, goos); mode != explicit || origin != flags.OriginOverride {
					t.Errorf("%s explicit %q on %s = (%q, %q), want (%q, override)", posture, explicit, goos, mode, origin, explicit)
				}
			}
		}
	}
}

func TestExecContainmentAllowPathsFlagAndRepoRefusal(t *testing.T) {
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(execContainmentAllowPathsKey), " testdata/.env , , fixtures/tls.key ")
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	got := execContainmentAllowPaths(reg)
	want := []string{"testdata/.env", "fixtures/tls.key"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("execContainmentAllowPaths = %v, want %v", got, want)
	}

	// Repository config.yaml must refuse harness.exec_containment_allow_paths.
	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", execContainmentAllowPathsKey+": testdata/.env\n")
	if _, err := newRegistry(filepath.Join(dir, "config.yaml")); err == nil {
		t.Fatal("a repository config was allowed to set harness.exec_containment_allow_paths")
	} else if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), execContainmentAllowPathsKey) {
		t.Fatalf("refused without naming the rule: %v", err)
	}

	if advice := durableAdvice(execContainmentAllowPathsKey, "testdata/.env"); !strings.Contains(advice, "refused in config files") {
		t.Errorf("durable advice sends the operator to a config file: %s", advice)
	}
}

// The setting narrows what the agent can read and the repository config is a
// file the agent can write under a relaxed posture: a clone must not be able to
// switch it on or off, and the advice for making it durable must not point at
// the file that refuses it.
func TestExecContainmentIsRefusedFromTheRepository(t *testing.T) {
	isolatedUserConfig(t)
	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", execContainmentKey+": secrets\n")
	reg, err := newRegistry(filepath.Join(dir, "config.yaml"))
	if err == nil {
		t.Fatalf("a repository config set containment to %q", execContainmentMode(reg))
	}
	if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), execContainmentKey) {
		t.Fatalf("refused without naming the rule: %v", err)
	}
	if advice := durableAdvice(execContainmentKey, "secrets"); !strings.Contains(advice, "refused in config files") {
		t.Errorf("durable advice sends the operator to a config file: %s", advice)
	}
}
