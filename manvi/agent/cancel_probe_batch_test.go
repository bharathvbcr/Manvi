package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type blockingProberProvider struct {
	probeStarted chan struct{}
	probeCalls   atomic.Int64
}

func (p *blockingProberProvider) Name() string { return "blocking-prober" }
func (p *blockingProberProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{Provider: p.Name(), Model: model, ContextWindow: 32768, MaxOutputTokens: 4096}, true
}
func (p *blockingProberProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, errors.New("not implemented")
}
func (p *blockingProberProvider) ProbeRuntimeContext(ctx context.Context, _ string) (int, bool) {
	if p.probeCalls.Add(1) == 1 && p.probeStarted != nil {
		close(p.probeStarted)
	}
	<-ctx.Done()
	return 0, false
}

func TestNewLoopContextHonorsCancelledStartupContext(t *testing.T) {
	// Pre-cancelled context skips ProbeRuntimeContext completely.
	p1 := &blockingProberProvider{}
	preCancelled, cancel1 := context.WithCancel(context.Background())
	cancel1()

	start := time.Now()
	if _, err := NewLoopContext(preCancelled, Config{
		Provider: p1,
		Model:    "m1",
		MaxSteps: 4,
	}, bus.New(), session.NewLog(), tools.NewRegistry(bus.New())); err != nil {
		t.Fatalf("NewLoopContext(preCancelled): %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("NewLoopContext(preCancelled) took %s, want <200ms", elapsed)
	}
	if got := p1.probeCalls.Load(); got != 0 {
		t.Fatalf("ProbeRuntimeContext called %d times on pre-cancelled context, want 0", got)
	}

	// Context cancelled while ProbeRuntimeContext is in flight exits promptly
	// rather than waiting for runtimeContextProbeTimeout (1500ms).
	p2 := &blockingProberProvider{probeStarted: make(chan struct{})}
	ctx, cancel2 := context.WithCancel(context.Background())
	go func() {
		<-p2.probeStarted
		cancel2()
	}()

	start = time.Now()
	if _, err := NewLoopContext(ctx, Config{
		Provider: p2,
		Model:    "m1",
		MaxSteps: 4,
	}, bus.New(), session.NewLog(), tools.NewRegistry(bus.New())); err != nil {
		t.Fatalf("NewLoopContext(mid-cancel): %v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("NewLoopContext(mid-cancel) took %s, want <300ms (not 1500ms timeout)", elapsed)
	}
}

func TestCancelledTurnCompactionAndPrepareHistoryExitPromptlyOnHungLocalServer(t *testing.T) {
	var hits atomic.Int64
	reached := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(reached)
		}
		select {
		case <-release:
			return
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			return
		}
	}))
	defer srv.Close()
	defer close(release)

	adapter := local.New(local.Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: 5 * time.Second,
	}, func() (credentials.Secret, error) {
		return credentials.Secret{}, &credentials.ErrMissing{Provider: local.Name}
	})

	// Construct loop with an already-cancelled startup context so NewLoopContext
	// does not block on runtime context probing against the hung server.
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	cancelStartup()

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	loop, err := NewLoopContext(startupCtx, Config{
		Provider: adapter,
		Model:    "qwen-local",
		MaxSteps: 4,
	}, b, log, reg)
	if err != nil {
		t.Fatalf("NewLoopContext: %v", err)
	}

	msgs := []llm.Message{{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}},
	}}

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	go func() {
		<-reached
		cancelTurn()
	}()

	start := time.Now()
	_, _, compErr := loop.compactPrepared(turnCtx, msgs)
	elapsed := time.Since(start)
	if !errors.Is(compErr, context.Canceled) {
		t.Fatalf("compactPrepared err = %v, want context.Canceled", compErr)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("compactPrepared took %s after cancel, want <300ms", elapsed)
	}
	if hits.Load() == 0 {
		t.Fatal("expected hung server to be probed before cancel")
	}

	// Pre-cancelled prepareHistoryContext also returns immediately.
	start = time.Now()
	if _, err := loop.prepareHistoryContext(turnCtx, msgs); err != nil {
		t.Fatalf("prepareHistoryContext: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("prepareHistoryContext(cancelled) took %s, want <200ms", elapsed)
	}
}

type countingCapProvider struct {
	llm.Provider
	capCalls atomic.Int64
}

func (p *countingCapProvider) Capability(model string) (llm.Capability, bool) {
	p.capCalls.Add(1)
	return p.Provider.Capability(model)
}

func (p *countingCapProvider) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	p.capCalls.Add(1)
	return llm.CapabilityFor(ctx, p.Provider, model)
}

func TestRunBatchCancelledWithHungHandlerExitsPromptlyAndRaceFree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)

	inner := replay.New(replay.Fixture{
		Provider: "test",
		Capabilities: []llm.Capability{{
			Provider: "test", Model: "m1", ContextWindow: 32768, MaxOutputTokens: 4096, SupportsTools: true,
		}},
		Turns: []replay.Turn{
			toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"hung"},{"tool":"fast"}]}`),
			textTurn("never reached"),
		},
	})
	prov := &countingCapProvider{Provider: inner}

	if err := reg.Register(tools.BatchTool()); err != nil {
		t.Fatal(err)
	}

	hungEntered := make(chan struct{})
	releaseHung := make(chan struct{})
	defer close(releaseHung)

	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "hung",
			Description: "blocks forever ignoring ctx",
			InputSchema: []byte(`{"type":"object","properties":{}}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			close(hungEntered)
			<-releaseHung
			return tools.Result{Text: "late result after detach"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "fast",
			Description: "returns immediately",
			InputSchema: []byte(`{"type":"object","properties":{}}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "fast ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	loop, err := NewLoop(Config{
		Provider: prov,
		Model:    "m1",
		MaxSteps: 4,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	var capCallsBeforeCancel int64
	go func() {
		<-hungEntered
		capCallsBeforeCancel = prov.capCalls.Load()
		cancel()
	}()

	start := time.Now()
	_, err = loop.Run(ctx, userMsg("go"))
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Run with hung batch handler took %s after cancel, want <500ms", elapsed)
	}
	if got := prov.capCalls.Load(); got != capCallsBeforeCancel {
		t.Fatalf("Capability called %d times after cancel (before=%d, after=%d), want 0 post-cancel calls",
			got-capCallsBeforeCancel, capCallsBeforeCancel, got)
	}
	requireBalanced(t, log)
}

func TestRunCallCancelledSkipsToolResultCapBytes(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "echo",
			Description: "echo",
			InputSchema: []byte(`{"type":"object","properties":{}}`),
		},
		ReadOnly: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	inner := replay.New(replay.Fixture{
		Provider: "test",
		Capabilities: []llm.Capability{{
			Provider: "test", Model: "m1", ContextWindow: 32768, MaxOutputTokens: 4096, SupportsTools: true,
		}},
	})
	prov := &countingCapProvider{Provider: inner}

	loop, err := NewLoop(Config{
		Provider: prov,
		Model:    "m1",
		MaxSteps: 4,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	before := prov.capCalls.Load()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	var out Outcome
	var tally stepTally
	_, err = loop.runCall(cancelled, &out, &tally, llm.ToolCallBlock{
		ID: "c1", Name: "echo", Arguments: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("runCall: %v", err)
	}
	if got := prov.capCalls.Load(); got != before {
		t.Fatalf("cancelled runCall invoked Capability %d times, want 0", got-before)
	}
}
