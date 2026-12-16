package codingagent

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type capabilityLocalProvider struct {
	fakeLocalProvider
	probeModel string
}

func (*capabilityLocalProvider) RequiresTextOnlyToolHistory(_ context.Context, model string) bool {
	return model == "text-only"
}

func (p *capabilityLocalProvider) ProbeRuntimeContext(_ context.Context, model string) (int, bool) {
	p.probeModel = model
	return 16384, true
}

// The observing wrapper sits between the agent loop and the local adapter, so
// it must forward the adapter's optional capabilities: hiding the text-only
// tool history rule leaves native tool blocks in a text-fallback request, which
// the openaicompat wire refuses, and hiding the runtime context probe leaves
// the loop on the declared window.
func TestManviObservingProviderForwardsLocalCapabilities(t *testing.T) {
	inner := &capabilityLocalProvider{fakeLocalProvider: fakeLocalProvider{name: "local"}}
	var p llm.Provider = &manviObservingProvider{inner: inner, emit: func(Event) {}}

	if !llm.RequiresTextOnlyToolHistory(context.Background(), p, "text-only") {
		t.Fatal("observing provider hid inner RequiresTextOnlyToolHistory=true")
	}
	if llm.RequiresTextOnlyToolHistory(context.Background(), p, "native") {
		t.Fatal("observing provider reported text-only history for a native-tools model")
	}
	prober, ok := p.(llm.RuntimeContextProber)
	if !ok {
		t.Fatal("observing provider does not forward llm.RuntimeContextProber")
	}
	if n, ok := prober.ProbeRuntimeContext(context.Background(), "m"); !ok || n != 16384 || inner.probeModel != "m" {
		t.Fatalf("ProbeRuntimeContext = (%d, %v), inner saw %q; want (16384, true) for m", n, ok, inner.probeModel)
	}

	plain := &manviObservingProvider{inner: &fakeLocalProvider{name: "local"}, emit: func(Event) {}}
	if llm.RequiresTextOnlyToolHistory(context.Background(), plain, "text-only") {
		t.Fatal("observing provider reported text-only history for an inner provider without the rule")
	}
	if n, ok := plain.ProbeRuntimeContext(context.Background(), "m"); ok || n != 0 {
		t.Fatalf("ProbeRuntimeContext without an inner prober = (%d, %v), want (0, false)", n, ok)
	}
}
