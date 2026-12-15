package replay

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type replayCtxKey struct{}

type contextAwareReplayInner struct {
	capCtx      context.Context
	textOnlyCtx context.Context
}

func (p *contextAwareReplayInner) Name() string { return "ctx-inner" }
func (p *contextAwareReplayInner) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{Provider: "ctx-inner", Model: model, ContextWindow: 16384}, true
}
func (p *contextAwareReplayInner) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	p.capCtx = ctx
	if ctx.Err() != nil {
		return llm.Capability{}, false
	}
	return llm.Capability{Provider: "ctx-inner", Model: model, ContextWindow: 65536}, true
}
func (p *contextAwareReplayInner) RequiresTextOnlyToolHistory(string) bool { return false }
func (p *contextAwareReplayInner) RequiresTextOnlyToolHistoryContext(ctx context.Context, model string) bool {
	p.textOnlyCtx = ctx
	return ctx.Err() == nil && model == "text-only"
}
func (p *contextAwareReplayInner) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}

func TestRecordForwardsContextCapabilityAndTextOnlyToolHistory(t *testing.T) {
	inner := &contextAwareReplayInner{}
	rec := NewRecord(inner)

	ctx := context.WithValue(context.Background(), replayCtxKey{}, "turn-1")
	cap, ok := llm.CapabilityFor(ctx, rec, "m1")
	if !ok || cap.ContextWindow != 65536 {
		t.Fatalf("CapabilityFor = (%+v, %v), want window 65536", cap, ok)
	}
	if inner.capCtx != ctx {
		t.Fatal("replay.Record did not forward ctx to inner CapabilityContext")
	}
	if len(rec.Fixture().Capabilities) != 1 || rec.Fixture().Capabilities[0].ContextWindow != 65536 {
		t.Fatalf("recorded capabilities = %+v, want 1 entry with window 65536", rec.Fixture().Capabilities)
	}

	if !llm.RequiresTextOnlyToolHistoryContext(ctx, rec, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistoryContext = false, want true")
	}
	if inner.textOnlyCtx != ctx {
		t.Fatal("replay.Record did not forward ctx to inner RequiresTextOnlyToolHistoryContext")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := llm.CapabilityFor(cancelled, rec, "m1"); ok {
		t.Fatal("CapabilityFor(cancelled) = ok, want false")
	}
	if llm.RequiresTextOnlyToolHistoryContext(cancelled, rec, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistoryContext(cancelled) = true, want false")
	}
}
