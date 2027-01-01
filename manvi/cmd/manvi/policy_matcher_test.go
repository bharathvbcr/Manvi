package main

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// The command-line gate decides with fnmatch (DevCouncil's
// docs/gusset-candidates.md): a nil Matcher is fnmatch. Only `manvi serve` hands
// its host gates the Gusset engine; this one used to be handed it in a cgo build,
// which answered the same questions about twice as slowly and could refuse a
// decision under path.engine_unavailable.
func TestBuildGateDecidesWithFnmatch(t *testing.T) {
	cleanup := setProjectRootForTest(t.TempDir())
	defer cleanup()
	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatalf("buildGate: %v", err)
	}
	if g.Matcher != nil {
		t.Fatalf("gate matcher is %T; policy decisions must use fnmatch (nil)", g.Matcher)
	}
}
