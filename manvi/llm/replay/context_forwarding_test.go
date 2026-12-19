package replay

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type replayCtxKey struct{}

type contextAwareReplayInner struct {
	capCtx          context.Context
	textOnlyCtx     context.Context
	reqTextOnlyCtx  context.Context
	reqTextOnlySeen llm.Request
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
func (p *contextAwareReplayInner) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	p.textOnlyCtx = ctx
	return ctx.Err() == nil && model == "text-only"
}
func (p *contextAwareReplayInner) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	p.reqTextOnlyCtx = ctx
	p.reqTextOnlySeen = req
	return ctx.Err() == nil && req.Model == "text-only" && !req.NoToolCalls && len(req.Tools) > 0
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

	if !llm.RequiresTextOnlyToolHistory(ctx, rec, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistory = false, want true")
	}
	if inner.textOnlyCtx != ctx {
		t.Fatal("replay.Record did not forward ctx to inner RequiresTextOnlyToolHistory")
	}

	req := llm.Request{Model: "text-only", Tools: []llm.ToolSchema{{Name: "read_file"}}}
	if !llm.RequiresTextOnlyToolHistoryForRequest(ctx, rec, req) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest = false, want true")
	}
	if inner.reqTextOnlyCtx != ctx || len(inner.reqTextOnlySeen.Tools) != 1 {
		t.Fatal("replay.Record did not forward ctx/req to inner RequiresTextOnlyToolHistoryForRequest")
	}
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, rec, llm.Request{Model: "text-only", Tools: req.Tools, NoToolCalls: true}) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(NoToolCalls) = true, want false")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := llm.CapabilityFor(cancelled, rec, "m1"); ok {
		t.Fatal("CapabilityFor(cancelled) = ok, want false")
	}
	if llm.RequiresTextOnlyToolHistory(cancelled, rec, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistory(cancelled) = true, want false")
	}
	if llm.RequiresTextOnlyToolHistoryForRequest(cancelled, rec, req) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(cancelled) = true, want false")
	}
}

type probingReplayInner struct {
	contextAwareReplayInner
	probeCtx context.Context
}

func (p *probingReplayInner) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	p.probeCtx = ctx
	if ctx.Err() != nil || model != "m1" {
		return 0, false
	}
	return 40960, true
}

// TestRecordForwardsRuntimeContextProbe: a recording wrapper must not hide the
// local server's active context window from the loop, which asks for it
// through llm.RuntimeContextProber with the turn's context.
func TestRecordForwardsRuntimeContextProbe(t *testing.T) {
	inner := &probingReplayInner{}
	var wrapped llm.Provider = NewRecord(inner)
	prober, ok := wrapped.(llm.RuntimeContextProber)
	if !ok {
		t.Fatal("replay.Record does not implement llm.RuntimeContextProber, so the inner probe is hidden")
	}
	ctx := context.WithValue(context.Background(), replayCtxKey{}, "turn-1")
	if n, ok := prober.ProbeRuntimeContext(ctx, "m1"); !ok || n != 40960 {
		t.Fatalf("ProbeRuntimeContext = (%d, %v), want (40960, true)", n, ok)
	}
	if inner.probeCtx != ctx {
		t.Fatal("replay.Record did not forward ctx to the inner ProbeRuntimeContext")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := prober.ProbeRuntimeContext(cancelled, "m1"); ok {
		t.Fatal("ProbeRuntimeContext(cancelled) = ok, want false")
	}

	// An inner provider with no probe answers "unknown", never a number.
	plain, _ := llm.Provider(NewRecord(&contextAwareReplayInner{})).(llm.RuntimeContextProber)
	if plain == nil {
		t.Fatal("replay.Record does not implement llm.RuntimeContextProber")
	}
	if n, ok := plain.ProbeRuntimeContext(ctx, "m1"); ok || n != 0 {
		t.Fatalf("ProbeRuntimeContext on a non-probing inner = (%d, %v), want (0, false)", n, ok)
	}
}
