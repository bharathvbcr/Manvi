package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// commandHost is a host with one idle session, S1, whose transcript is
// captured, so what a slash command reports there can be asserted.
func commandHost(t *testing.T) (*harnessHost, *capturingSink) {
	t.Helper()
	sink := &capturingSink{}
	h := &harnessHost{
		reg:       newTestRegistry(t),
		sessions:  map[string]*tuiSession{"S1": {id: "S1"}},
		busyTurns: func(string) []string { return nil },
		sinks:     func(string) ui.Sink { return sink },
	}
	return h, sink
}

// kinds is the sequence of event kinds a transcript received.
func kinds(events []ui.Event) []ui.Kind {
	out := make([]ui.Kind, 0, len(events))
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}

func sameKinds(got, want []ui.Kind) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestASlashCommandReportsIntoTheTranscript pins what Command puts in front of
// the operator for each way a command can end. A command's failure is reported
// into the transcript and never returned: a failed command is not a reason to
// end the session.
func TestASlashCommandReportsIntoTheTranscript(t *testing.T) {
	// A failure is answered with a failed result before the error: the start
	// row is paired with its result, and one left unanswered read "Running
	// /nope" for the rest of the session.
	cases := []struct {
		name, cmd, args string
		busy            []string
		want            []ui.Kind
		// text is a fragment the last event must carry.
		text string
	}{
		{
			name: "unreadable arguments", cmd: "flags", args: `set llm.local.stop "unterminated`,
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindError}, text: "unterminated",
		},
		{
			name: "unknown command", cmd: "nope",
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindError}, text: `unknown command "nope"`,
		},
		{
			name: "a command handled by the face", cmd: "quit",
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult}, text: "(no output)",
		},
		{
			name: "reading the flag table", cmd: "flags",
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindNotice}, text: "/settings opens",
		},
		{
			name: "pull while another session is busy", cmd: "pull", busy: []string{"S2"},
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindError}, text: "/pull needs every session idle; active sessions: S2",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, sink := commandHost(t)
			if c.busy != nil {
				h.busyTurns = func(string) []string { return c.busy }
			}
			if err := h.Command(context.Background(), "S1", c.cmd, c.args); err != nil {
				t.Fatalf("Command returned %v; a command's own failure belongs in the transcript", err)
			}
			if got := kinds(sink.events); !sameKinds(got, c.want) {
				t.Fatalf("transcript kinds = %v, want %v (%+v)", got, c.want, sink.events)
			}
			if start := sink.events[0]; start.Tool != "/"+c.cmd || start.Detail != c.args {
				t.Errorf("tool start = %q %q, want %q %q", start.Tool, start.Detail, "/"+c.cmd, c.args)
			}
			if last := sink.events[len(sink.events)-1]; !strings.Contains(last.Text, c.text) {
				t.Errorf("last event text = %q, want it to contain %q", last.Text, c.text)
			}
		})
	}
}

// TestASlashFlagsSetAppliesTheChange: a set that moved a flag hands the key to
// the host, which tells every session what the move reaches, and does not
// offer the /settings pointer that belongs to reading the table.
func TestASlashFlagsSetAppliesTheChange(t *testing.T) {
	h, sink := commandHost(t)
	if err := h.Command(context.Background(), "S1", "flags", "set "+flags.LLMLocalTemperature+" 0.2"); err != nil {
		t.Fatal(err)
	}
	if got, want := kinds(sink.events), []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindNotice}; !sameKinds(got, want) {
		t.Fatalf("transcript kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	if notice := sink.events[2].Text; strings.Contains(notice, "/settings opens") {
		t.Errorf("a set was followed by the read-only pointer rather than the change notice: %q", notice)
	}
	if v, _, err := h.reg.String(flags.LLMLocalTemperature); err != nil || v != "0.2" {
		t.Errorf("%s = %q, %v after the set", flags.LLMLocalTemperature, v, err)
	}
}

// TestASlashCommandForAnUnknownSessionIsAnError: the one failure Command
// returns rather than reports, because there is no transcript to report it in.
func TestASlashCommandForAnUnknownSessionIsAnError(t *testing.T) {
	h, sink := commandHost(t)
	if err := h.Command(context.Background(), "S9", "quit", ""); err == nil {
		t.Fatal("a command for a session that does not exist was accepted")
	}
	if len(sink.events) != 0 {
		t.Errorf("events were emitted for a session that does not exist: %+v", sink.events)
	}
}

// TestATurnReportsItsSpendAndOutcomeIntoTheTranscript pins what Submit puts in
// front of the operator after a turn: one usage line summing every step, then
// one line per outcome notice — here, the bounce the end-of-turn check made
// and the output cap the first answer hit.
func TestATurnReportsItsSpendAndOutcomeIntoTheTranscript(t *testing.T) {
	h := tuiTurnHost(t, truncatedThenDone(), map[string]string{checkpointBouncesKey: "2"})
	sink := &capturingSink{}
	h.sinks = func(string) ui.Sink { return sink }
	if err := h.Submit(context.Background(), "S1", "answer me"); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if got, want := kinds(sink.events), []ui.Kind{ui.KindUsage, ui.KindReport, ui.KindReport}; !sameKinds(got, want) {
		t.Fatalf("transcript kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	if usage := sink.events[0]; usage.InputTokens != 300 || usage.OutputTokens != 30 {
		t.Errorf("usage = %d in / %d out, want both steps summed: 300 / 30", usage.InputTokens, usage.OutputTokens)
	}
	for i, fragment := range []string{"sent this turn back 1 time", "output cap"} {
		if text := sink.events[i+1].Text; !strings.Contains(text, fragment) {
			t.Errorf("report %d = %q, want it to mention %q", i, text, fragment)
		}
	}
}

// TestTUISessionCalibratorPersistsAcrossTurnsAndResetsOnDetach verifies that a
// tuiSession hands the same *agent.Calibrator across consecutive Submit turns
// and replaces it with a fresh uncalibrated instance when detach() runs.
func TestTUISessionCalibratorPersistsAcrossTurnsAndResetsOnDetach(t *testing.T) {
	p := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "first reply"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "first reply"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 6000, OutputTokens: 10},
			},
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "second reply"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "second reply"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 6050, OutputTokens: 10},
			},
		},
	})

	h := tuiTurnHost(t, p, nil)
	s := h.sessions["S1"]

	at0 := s.attachment()
	if at0.calib == nil {
		t.Fatal("attachment().calib is nil")
	}
	if at0.calib.Samples() != 0 || at0.calib.Ratio() != 1 {
		t.Fatalf("initial calibrator = (%d samples, ratio %.4f), want (0, 1)", at0.calib.Samples(), at0.calib.Ratio())
	}

	if err := h.Submit(context.Background(), "S1", "turn one"); err != nil {
		t.Fatalf("turn 1 Submit: %v", err)
	}
	at1 := s.attachment()
	if at1.calib != at0.calib {
		t.Fatal("attachment().calib pointer changed after turn 1")
	}
	samplesAfterTurn1 := at1.calib.Samples()
	if samplesAfterTurn1 == 0 {
		t.Fatal("calibrator recorded 0 samples after turn 1")
	}

	if err := h.Submit(context.Background(), "S1", "turn two"); err != nil {
		t.Fatalf("turn 2 Submit: %v", err)
	}
	at2 := s.attachment()
	if at2.calib != at0.calib {
		t.Fatal("attachment().calib pointer changed after turn 2")
	}
	if at2.calib.Samples() <= samplesAfterTurn1 {
		t.Fatalf("calibrator samples did not advance across turn 2: got %d, had %d", at2.calib.Samples(), samplesAfterTurn1)
	}

	// detach() must replace the session's calibrator with a fresh uncalibrated
	// instance without mutating the old pointer in place.
	s.detach()
	at3 := s.attachment()
	if at3.calib == nil {
		t.Fatal("attachment().calib is nil after detach")
	}
	if at3.calib == at0.calib {
		t.Fatal("detach() reused the old calibrator pointer instead of replacing it")
	}
	if at3.calib.Samples() != 0 || at3.calib.Ratio() != 1 {
		t.Fatalf("post-detach calibrator = (%d samples, ratio %.4f), want (0, 1)", at3.calib.Samples(), at3.calib.Ratio())
	}
	if at0.calib.Samples() <= samplesAfterTurn1 {
		t.Fatal("detach() mutated the previous calibrator in place")
	}
}

// TestTUISessionDetachDuringTurnHasNoCalibratorRace verifies that replacing
// s.calib in detach() does not race with an in-flight turn reading and updating
// its own attached snapshot's *agent.Calibrator.
func TestTUISessionDetachDuringTurnHasNoCalibratorRace(t *testing.T) {
	s := &tuiSession{id: "S1"}
	inFlight := s.attachment().calib

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			inFlight.Observe(1000, 650)
			_ = inFlight.Ratio()
			_ = inFlight.Calibrated(5000)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			s.detach()
			at := s.attachment()
			if at.calib == nil {
				t.Errorf("nil calibrator after detach")
				return
			}
		}
	}()
	wg.Wait()
}
