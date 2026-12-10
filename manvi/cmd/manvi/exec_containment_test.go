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

func TestExecContainmentStrictPostureDefaultsToWorkspace(t *testing.T) {
	isolatedUserConfig(t)
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}

	// Default dev posture keeps containment off on both darwin and linux.
	for _, goos := range []string{"darwin", "linux"} {
		if got, _ := effectiveExecContainmentForOS(reg, goos); got != execContainmentOff {
			t.Errorf("dev posture on %s = %q, want off", goos, got)
		}
	}

	// Strict posture defaults to workspace on both darwin and linux, and off on windows.
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"darwin", "linux"} {
		got, origin := effectiveExecContainmentForOS(reg, goos)
		if got != execContainmentWorkspace {
			t.Errorf("strict posture on %s = %q, want workspace", goos, got)
		}
		if !strings.Contains(string(origin), flags.HarnessPosture+"="+flags.PostureStrict) {
			t.Errorf("strict posture origin on %s = %q, want posture attribution", goos, origin)
		}
	}
	if got, _ := effectiveExecContainmentForOS(reg, "windows"); got != execContainmentOff {
		t.Errorf("strict posture on windows = %q, want off", got)
	}

	// Yolo posture keeps containment off.
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureYolo); err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if got, _ := effectiveExecContainmentForOS(reg, goos); got != execContainmentOff {
			t.Errorf("yolo posture on %s = %q, want off", goos, got)
		}
	}

	// Explicit operator override always wins under strict posture.
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, execContainmentKey, execContainmentOff); err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"darwin", "linux"} {
		got, origin := effectiveExecContainmentForOS(reg, goos)
		if got != execContainmentOff || origin != flags.OriginOverride {
			t.Errorf("explicit off under strict on %s = (%q, %q), want (off, override)", goos, got, origin)
		}
	}
}

func TestVerifyContainmentFlagAndOperatorScope(t *testing.T) {
	isolatedUserConfig(t)
	reg := flags.New()
	if err := reg.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if got := verifyContainmentMode(reg); got != verifyContainmentOn {
		t.Errorf("default verify containment = %q, want on", got)
	}
	if err := reg.Set(flags.Agent, verifyContainmentKey, verifyContainmentOff); err == nil {
		t.Error("agent was allowed to change human-only harness.verify_containment")
	}
	if err := reg.Set(flags.Human, verifyContainmentKey, verifyContainmentOff); err != nil {
		t.Fatal(err)
	}
	if got := verifyContainmentMode(reg); got != verifyContainmentOff {
		t.Errorf("configured verify containment = %q, want off", got)
	}
	if err := reg.Set(flags.Human, verifyContainmentKey, "maybe"); err == nil {
		t.Error("invalid harness.verify_containment value was accepted")
	}

	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", verifyContainmentKey+": off\n")
	if _, err := newRegistry(filepath.Join(dir, "config.yaml")); err == nil {
		t.Fatal("a repository config was allowed to set harness.verify_containment")
	} else if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), verifyContainmentKey) {
		t.Fatalf("refused without naming operator scope and key: %v", err)
	}
	if advice := durableAdvice(verifyContainmentKey, verifyContainmentOff); !strings.Contains(advice, "refused in config files") {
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
