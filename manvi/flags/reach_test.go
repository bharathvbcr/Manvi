package flags

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/flagreg"
)

func TestEveryHarnessFlagDeclaresMutability(t *testing.T) {
	r := testRegistry(t)
	for _, key := range r.Keys() {
		d, ok := r.Def(key)
		if !ok {
			t.Fatalf("%s: defined key has no definition", key)
		}
		switch d.Mutable {
		case flagreg.Startup, flagreg.HumanOnly, flagreg.AgentSettable:
		default:
			t.Errorf("%s declares mutability %q, which is not one of startup/human/agent", key, d.Mutable)
		}
	}
}

func TestFlagReachCoversTheCatalogue(t *testing.T) {
	r := testRegistry(t)
	for _, key := range r.Keys() {
		d, _ := r.Def(key)
		switch ReachOf(d) {
		case ReachLive, ReachReload, ReachNewSession, ReachBoot:
		default:
			t.Errorf("%s: ReachOf returned %q, which is not a defined Reach", key, ReachOf(d))
		}
	}

	for _, entry := range reachByPrefix {
		matched := false
		for _, key := range r.Keys() {
			if strings.HasPrefix(key, entry.prefix) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("reachByPrefix names %q, which matches no flag in the catalogue", entry.prefix)
		}
	}
}

func TestStartupFlagsReachOnlyBoot(t *testing.T) {
	r := testRegistry(t)
	sawStartup := false
	for _, key := range r.Keys() {
		d, _ := r.Def(key)
		if d.Mutable != flagreg.Startup {
			continue
		}
		sawStartup = true
		if got := ReachOf(d); got != ReachBoot {
			t.Errorf("%s is startup-only but reaches %q", key, got)
		}
	}
	if !sawStartup {
		t.Fatal("no startup flags in the catalogue; this test asserts nothing")
	}
}
