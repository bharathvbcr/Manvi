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

	// Under dev and yolo postures at OriginDefault: off on all platforms.
	for _, posture := range []string{flags.PostureDev, flags.PostureYolo} {
		reg := newFullReg(t, posture)
		for _, goos := range []string{"darwin", "linux", "windows"} {
			if mode, origin := effectiveExecContainmentForOS(reg, goos); mode != execContainmentOff || origin != flags.OriginDefault {
				t.Errorf("%s/%s = (%q, %q), want (off, default)", posture, goos, mode, origin)
			}
		}
	}

	// Explicit operator overrides take precedence over strict posture defaults.
	for _, explicit := range []string{execContainmentOff, execContainmentSecrets, execContainmentWorkspace} {
		reg := newFullReg(t, flags.PostureStrict)
		if err := reg.Set(flags.Human, execContainmentKey, explicit); err != nil {
			t.Fatal(err)
		}
		for _, goos := range []string{"darwin", "linux"} {
			if mode, origin := effectiveExecContainmentForOS(reg, goos); mode != explicit || origin != flags.OriginOverride {
				t.Errorf("strict explicit %q on %s = (%q, %q), want (%q, override)", explicit, goos, mode, origin, explicit)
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
