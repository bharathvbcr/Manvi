package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// harness.serial_lookups is deprecated (no-op) so existing operator configs
// carrying off/note/refuse still parse cleanly while unknown spellings fail.
func TestSerialLookupsFlagDeprecatedCompatibility(t *testing.T) {
	reg := flags.New()
	if err := reg.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if got, _, err := reg.String(serialLookupsKey); err != nil || got != "off" {
		t.Errorf("default mode = %q (err=%v), want off", got, err)
	}
	for _, val := range []string{"off", "note", "refuse"} {
		if err := reg.LoadConfig(map[string]string{serialLookupsKey: val}); err != nil {
			t.Errorf("deprecated value %q was rejected: %v", val, err)
		}
	}
	bad := flags.New()
	if err := bad.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if err := bad.LoadConfig(map[string]string{serialLookupsKey: "always"}); err == nil {
		t.Error("an unknown mode was accepted")
	}
}

// Repository configs still cannot set operator-scope harness.serial_lookups.
func TestSerialLookupsIsRefusedFromTheRepository(t *testing.T) {
	isolatedUserConfig(t)
	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", serialLookupsKey+": off\n")
	if _, err := newRegistry(filepath.Join(dir, "config.yaml")); err == nil {
		t.Fatal("a repository config setting harness.serial_lookups was accepted")
	} else if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), serialLookupsKey) {
		t.Fatalf("refused without naming the rule: %v", err)
	}
}
