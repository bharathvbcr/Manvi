package codingagent

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type observingCtxKey struct{}

type contextAwareObservingInner struct {
	capCtx      context.Context
	textOnlyCtx context.Context
}

func (p *contextAwareObservingInner) Name() string { return "ctx-inner" }
func (p *contextAwareObservingInner) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{Provider: "ctx-inner", Model: model, ContextWindow: 16384}, true
}
func (p *contextAwareObservingInner) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	p.capCtx = ctx
	if ctx.Err() != nil {
		return llm.Capability{}, false
	}
	return llm.Capability{Provider: "ctx-inner", Model: model, ContextWindow: 65536}, true
}
func (p *contextAwareObservingInner) RequiresTextOnlyToolHistory(string) bool { return false }
func (p *contextAwareObservingInner) RequiresTextOnlyToolHistoryContext(ctx context.Context, model string) bool {
	p.textOnlyCtx = ctx
	return ctx.Err() == nil && model == "text-only"
}
func (p *contextAwareObservingInner) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}

func TestManviObservingProviderForwardsContextCapabilityAndTextOnlyToolHistory(t *testing.T) {
	inner := &contextAwareObservingInner{}
	wrapped := &manviObservingProvider{inner: inner}

	ctx := context.WithValue(context.Background(), observingCtxKey{}, "turn-1")
	cap, ok := llm.CapabilityFor(ctx, wrapped, "m1")
	if !ok || cap.ContextWindow != 65536 {
		t.Fatalf("CapabilityFor = (%+v, %v), want window 65536", cap, ok)
	}
	if inner.capCtx != ctx {
		t.Fatal("manviObservingProvider did not forward ctx to inner CapabilityContext")
	}

	if !llm.RequiresTextOnlyToolHistoryContext(ctx, wrapped, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistoryContext = false, want true")
	}
	if inner.textOnlyCtx != ctx {
		t.Fatal("manviObservingProvider did not forward ctx to inner RequiresTextOnlyToolHistoryContext")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := llm.CapabilityFor(cancelled, wrapped, "m1"); ok {
		t.Fatal("CapabilityFor(cancelled) = ok, want false")
	}
	if llm.RequiresTextOnlyToolHistoryContext(cancelled, wrapped, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistoryContext(cancelled) = true, want false")
	}
}
