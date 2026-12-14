package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

func TestLiveUsageObserverPostsParentAndSubAgentSpend(t *testing.T) {
	s := &tuiSession{
		id:        "S1",
		log:       session.NewLog(),
		subMeter:  &subAgentMeter{},
		liveUsage: &liveTurnUsage{},
	}
	var posted []tui.ActionLiveUsage
	attachLiveUsageObserver(s, func(a tui.Action) {
		if lu, ok := a.(tui.ActionLiveUsage); ok {
			posted = append(posted, lu)
		}
	})

	// Turn 1: parent step 1 -> sub-agent completion -> parent step 2.
	if _, err := s.log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.log.Append(session.StepEnd, session.StepEndData{
		Usage: llm.Usage{InputTokens: 100, OutputTokens: 20},
	}); err != nil {
		t.Fatal(err)
	}
	s.subMeter.add(devcouncil.SubAgentUsage{
		Model:        "child-model",
		InputTokens:  50,
		OutputTokens: 15,
	})
	if _, err := s.log.Append(session.StepEnd, session.StepEndData{
		Usage: llm.Usage{InputTokens: 120, OutputTokens: 30},
	}); err != nil {
		t.Fatal(err)
	}

	want := []tui.ActionLiveUsage{
		{SessionID: "S1", InputTokens: 100, OutputTokens: 20},
		{SessionID: "S1", InputTokens: 150, OutputTokens: 35},
		{SessionID: "S1", InputTokens: 270, OutputTokens: 65},
	}
	if len(posted) != len(want) {
		t.Fatalf("posted %d live usage actions (%+v), want %d (%+v)", len(posted), posted, len(want), want)
	}
	for i := range want {
		if posted[i] != want[i] {
			t.Errorf("posted[%d] = %+v, want %+v", i, posted[i], want[i])
		}
	}

	// Turn 2: resets parent spend and baselines subMeter so Turn 1's sub-agent
	// spend is not re-counted.
	posted = nil
	if _, err := s.log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.log.Append(session.StepEnd, session.StepEndData{
		Usage: llm.Usage{InputTokens: 40, OutputTokens: 10},
	}); err != nil {
		t.Fatal(err)
	}
	if len(posted) != 1 || posted[0] != (tui.ActionLiveUsage{SessionID: "S1", InputTokens: 40, OutputTokens: 10}) {
		t.Fatalf("turn 2 posted = %+v, want single {S1 40 10}", posted)
	}
}

type failingStepProvider struct {
	base       *replay.Provider
	failOnStep int
	failErr    error
	step       int
}

func newFailingStepProvider(failOnStep int, failErr error) *failingStepProvider {
	return &failingStepProvider{
		base: replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Provider: "replay", Model: "m", ContextWindow: 32768,
				MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: []replay.Turn{
				{
					Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "step 1 partial"}},
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "step 1 partial"}}},
					StopReason: llm.StopMaxTokens,
					Usage:      llm.Usage{InputTokens: 180, OutputTokens: 45},
				},
			},
		}),
		failOnStep: failOnStep,
		failErr:    failErr,
	}
}

func (p *failingStepProvider) Name() string { return p.base.Name() }
func (p *failingStepProvider) Capability(model string) (llm.Capability, bool) {
	return p.base.Capability(model)
}
func (p *failingStepProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.step++
	if p.step >= p.failOnStep {
		return nil, p.failErr
	}
	return p.base.Stream(ctx, req)
}

func TestSubmitEmitsUsageOnCancelledAndFailedTurns(t *testing.T) {
	cases := []struct {
		name      string
		failOn    int
		failErr   error
		wantUsage bool
		wantIn    int
		wantOut   int
	}{
		{
			name:      "failed after step 1 emits partial usage",
			failOn:    2,
			failErr:   errors.New("upstream 500"),
			wantUsage: true,
			wantIn:    180,
			wantOut:   45,
		},
		{
			name:      "cancelled after step 1 emits partial usage",
			failOn:    2,
			failErr:   context.Canceled,
			wantUsage: true,
			wantIn:    180,
			wantOut:   45,
		},
		{
			name:      "failed before any spend emits no usage",
			failOn:    1,
			failErr:   errors.New("immediate failure"),
			wantUsage: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := newFailingStepProvider(tc.failOn, tc.failErr)
			h := tuiTurnHostWithProvider(t, prov, "m", nil)
			sink := &capturingSink{}
			h.sinks = func(string) ui.Sink { return sink }

			err := h.Submit(context.Background(), "S1", "run")
			if err == nil {
				t.Fatal("expected Submit to return error")
			}

			var usages []ui.Event
			for _, ev := range sink.events {
				if ev.Kind == ui.KindUsage {
					usages = append(usages, ev)
				}
			}
			if !tc.wantUsage {
				if len(usages) != 0 {
					t.Fatalf("emitted %d KindUsage events on zero-spend error, want 0: %+v", len(usages), usages)
				}
				return
			}
			if len(usages) != 1 {
				t.Fatalf("emitted %d KindUsage events, want 1 (all events: %+v)", len(usages), sink.events)
			}
			if usages[0].InputTokens != tc.wantIn || usages[0].OutputTokens != tc.wantOut {
				t.Fatalf("partial usage = %d in / %d out, want %d / %d",
					usages[0].InputTokens, usages[0].OutputTokens, tc.wantIn, tc.wantOut)
			}
		})
	}
}

func TestSessionLeaseSinkPersistsAndProjectsKindLease(t *testing.T) {
	log := session.NewLog()
	var projected []ui.Event
	log.Observe(ui.ProjectSink(ui.SinkFunc(func(e ui.Event) {
		projected = append(projected, e)
	})))

	sink := sessionLeaseSink{log: log}
	sink.HoldLease("TASK-99", "super-secret-lease-token")
	sink.DropLease("TASK-99")

	events := log.Events()
	if len(events) != 2 {
		t.Fatalf("log has %d events, want 2", len(events))
	}
	for i, ev := range events {
		if ev.Type != session.LeaseChanged {
			t.Fatalf("event %d type = %q, want %q", i, ev.Type, session.LeaseChanged)
		}
		if strings.Contains(string(ev.Data), "super-secret-lease-token") {
			t.Fatalf("event %d leaked lease token into session log: %s", i, ev.Data)
		}
	}

	if len(projected) != 2 {
		t.Fatalf("projected %d events, want 2: %+v", len(projected), projected)
	}
	if projected[0].Kind != ui.KindLease || projected[0].TaskID != "TASK-99" {
		t.Fatalf("projected[0] = %+v, want KindLease with TaskID TASK-99", projected[0])
	}
	if projected[1].Kind != ui.KindLease || projected[1].TaskID != "" {
		t.Fatalf("projected[1] = %+v, want KindLease with empty TaskID", projected[1])
	}
}
