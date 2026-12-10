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
	isolatedUserConfig(t)
	newReg := func(t *testing.T) *flags.Registry {
		t.Helper()
		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}

	// Default dev posture resolves to off on darwin and linux.
	reg := newReg(t)
	for _, goos := range []string{"darwin", "linux", "windows"} {
		if got, origin := effectiveExecContainmentForOS(reg, goos); got != execContainmentOff || origin != flags.OriginDefault {
			t.Errorf("dev posture on %s = (%q, %q), want (off, default)", goos, got, origin)
		}
	}

	// Yolo posture resolves to off on darwin and linux.
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureYolo); err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if got, origin := effectiveExecContainmentForOS(reg, goos); got != execContainmentOff || origin != flags.OriginDefault {
			t.Errorf("yolo posture on %s = (%q, %q), want (off, default)", goos, got, origin)
		}
	}

	// Strict posture defaults to secrets on darwin, workspace on linux, off on unsupported OSes.
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	if got, origin := effectiveExecContainmentForOS(reg, "darwin"); got != execContainmentSecrets || !strings.Contains(string(origin), "harness.posture=strict/") {
		t.Errorf("strict posture on darwin = (%q, %q), want (secrets, harness.posture=strict/...)", got, origin)
	}
	if got, origin := effectiveExecContainmentForOS(reg, "linux"); got != execContainmentWorkspace || !strings.Contains(string(origin), "harness.posture=strict/") {
		t.Errorf("strict posture on linux = (%q, %q), want (workspace, harness.posture=strict/...)", got, origin)
	}
	if got, origin := effectiveExecContainmentForOS(reg, "windows"); got != execContainmentOff || origin != flags.OriginDefault {
		t.Errorf("strict posture on windows = (%q, %q), want (off, default)", got, origin)
	}

	// Explicit operator overrides (off, secrets, workspace) beat strict posture defaults.
	for _, override := range []string{execContainmentOff, execContainmentSecrets, execContainmentWorkspace} {
		r := newReg(t)
		if err := r.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
			t.Fatal(err)
		}
		if err := r.Set(flags.Human, execContainmentKey, override); err != nil {
			t.Fatal(err)
		}
		for _, goos := range []string{"darwin", "linux"} {
			if got, origin := effectiveExecContainmentForOS(r, goos); got != override || origin != flags.OriginOverride {
				t.Errorf("strict + override=%q on %s = (%q, %q), want (%q, override)", override, goos, got, origin, override)
			}
		}
	}
}

// The setting narrows what the agent can read and the repository config is a
// file the agent can write under a relaxed posture: a clone must not be able to
// switch it on or off, and the advice for making it durable must not point at
// the file that refuses it.
func TestExecContainmentIsRefusedFromTheRepository(t *testing.T) {
	isolatedUserConfig(t)
	for _, val := range []string{"secrets", "workspace", "off"} {
		dir := t.TempDir()
		writeFile(t, dir, "config.yaml", execContainmentKey+": "+val+"\n")
		reg, err := newRegistry(filepath.Join(dir, "config.yaml"))
		if err == nil {
			t.Fatalf("a repository config set containment to %q", execContainmentMode(reg))
		}
		if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), execContainmentKey) {
			t.Fatalf("refused without naming the rule for %q: %v", val, err)
		}
	}
	if advice := durableAdvice(execContainmentKey, "secrets"); !strings.Contains(advice, "refused in config files") {
		t.Errorf("durable advice sends the operator to a config file: %s", advice)
	}
}
