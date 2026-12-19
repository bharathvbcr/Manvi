package codingagent

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type observingCtxKey struct{}

type contextAwareObservingInner struct {
	capCtx          context.Context
	textOnlyCtx     context.Context
	reqTextOnlyCtx  context.Context
	reqTextOnlySeen llm.Request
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
func (p *contextAwareObservingInner) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	p.textOnlyCtx = ctx
	return ctx.Err() == nil && model == "text-only"
}
func (p *contextAwareObservingInner) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	p.reqTextOnlyCtx = ctx
	p.reqTextOnlySeen = req
	return ctx.Err() == nil && req.Model == "text-only" && !req.NoToolCalls && len(req.Tools) > 0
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

	if !llm.RequiresTextOnlyToolHistory(ctx, wrapped, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistory = false, want true")
	}
	if inner.textOnlyCtx != ctx {
		t.Fatal("manviObservingProvider did not forward ctx to inner RequiresTextOnlyToolHistory")
	}

	req := llm.Request{Model: "text-only", Tools: []llm.ToolSchema{{Name: "read_file"}}}
	if !llm.RequiresTextOnlyToolHistoryForRequest(ctx, wrapped, req) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest = false, want true")
	}
	if inner.reqTextOnlyCtx != ctx || len(inner.reqTextOnlySeen.Tools) != 1 {
		t.Fatal("manviObservingProvider did not forward ctx/req to inner RequiresTextOnlyToolHistoryForRequest")
	}
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, wrapped, llm.Request{Model: "text-only", Tools: req.Tools, NoToolCalls: true}) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(NoToolCalls) = true, want false")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := llm.CapabilityFor(cancelled, wrapped, "m1"); ok {
		t.Fatal("CapabilityFor(cancelled) = ok, want false")
	}
	if llm.RequiresTextOnlyToolHistory(cancelled, wrapped, "text-only") {
		t.Fatal("RequiresTextOnlyToolHistory(cancelled) = true, want false")
	}
	if llm.RequiresTextOnlyToolHistoryForRequest(cancelled, wrapped, req) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(cancelled) = true, want false")
	}
}
