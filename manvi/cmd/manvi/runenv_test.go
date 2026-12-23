package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
)

// The provider, tier, model and effort setup has one owner. `manvi reflect`
// once carried its own copy that omitted the effort validation `manvi run`
// had; this pins that neither command, nor the serve verification critic,
// spells the setup out again, so a check added to buildRunEnv reaches all
// three.
func TestRunAndReflectShareOneRunEnvSetup(t *testing.T) {
	owned := []string{"agent.PlanEffort(", "checkTiers(", "registerSessionLLM(", "resolveModelFor(", "mainEffort(", "buildProvider(", "buildTeamRegistry("}
	for _, file := range []string{"run.go", "reflect.go", "verifycritic.go"} {
		// #nosec G304 -- fixed names in this package's own directory.
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		if !strings.Contains(src, "buildRunEnv(") {
			t.Errorf("%s does not build its run environment through buildRunEnv", file)
		}
		for _, call := range owned {
			if strings.Contains(src, call) {
				t.Errorf("%s calls %s itself; that setup belongs to buildRunEnv", file, call)
			}
		}
	}
	// The effort validation is in the shared owner (internal/harnessrun/runenv.go),
	// not dropped.
	raw, err := os.ReadFile("../../internal/harnessrun/runenv.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"agent.PlanEffort(", "capability.Validate("} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("internal/harnessrun/runenv.go lacks %s", want)
		}
	}
}

// TestUnknownProviderErrorNamesTheProvidersInOrder pins the operator-facing
// refusal for a mistyped provider: it lists exactly what providerNames lists,
// in that (sorted) order. When provider construction moved to
// internal/harnessrun, that package carried its own differently ordered list,
// and `manvi probe not-a-provider` changed what it printed.
func TestUnknownProviderErrorNamesTheProvidersInOrder(t *testing.T) {
	_, err := buildProvider(context.Background(), "not-a-provider", nil, nil, io.Discard, "")
	if err == nil {
		t.Fatal("buildProvider accepted an unknown provider")
	}
	want := "unknown provider \"not-a-provider\" (" + strings.Join(providerNames(), ", ") + ")"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
	for _, name := range providerNames() {
		if !knownProvider(name) {
			t.Errorf("knownProvider(%q) = false for a listed provider", name)
		}
	}
}

// TestHarnessKeysMatchTheSharedOwner keeps the flag keys and tool names this
// package names in its own prompt and settings code equal to the ones
// internal/harnessrun resolves the turn surface and providers from, so the
// two cannot read different settings.
func TestHarnessKeysMatchTheSharedOwner(t *testing.T) {
	for _, c := range []struct{ local, shared string }{
		{toolProfileKey, harnessrun.ToolProfileKey},
		{toolIdleTurnsKey, harnessrun.ToolIdleTurnsKey},
		{coreToolsOnlyKey, harnessrun.CoreToolsOnlyKey},
		{dynamicToolsKey, harnessrun.DynamicToolsKey},
		{autoCompactKey, harnessrun.AutoCompactKey},
		{bedrockRegionKey, harnessrun.BedrockRegionKey},
		{bedrockModelKey, harnessrun.BedrockModelKey},
	} {
		if c.local != c.shared {
			t.Errorf("cmd/manvi key %q != internal/harnessrun key %q", c.local, c.shared)
		}
	}
}
