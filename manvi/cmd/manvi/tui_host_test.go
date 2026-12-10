package main

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/tools"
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
	h := tuiTurnHost(t, truncatedThenDone(), nil)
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

// TestPrepareTurnPreservesActivatedToolsAndSyncsMode verifies that:
//  1. Turn 1 starts in dynamic mode without extended tools (git, dev_inspect).
//  2. Tools activated in turn 1 remain present in s.pipeline.ActiveSchemas() on turn 2.
//  3. Switching harness.dynamic_tools=false between turns sets IsDynamic()==false and
//     removes discovery-only tools from offered schemas.
func TestPrepareTurnPreservesActivatedToolsAndSyncsMode(t *testing.T) {
	h := tuiTurnHost(t, truncatedThenDone(), nil)
	s := h.sessions["S1"]
	at := attached{provider: s.provider, registry: s.registry, model: s.model}

	activeSet := func() map[string]bool {
		out := map[string]bool{}
		for _, sc := range s.pipeline.ActiveSchemas() {
			out[sc.Name] = true
		}
		return out
	}

	// Turn 1: dynamic mode enabled by default, git tools excluded from bootstrap.
	if _, _, _, err := h.prepareTurn(context.Background(), s, "S1", at); err != nil {
		t.Fatalf("turn 1 prepareTurn: %v", err)
	}
	if !s.pipeline.IsDynamic() {
		t.Fatal("turn 1: expected s.pipeline.IsDynamic() == true")
	}
	if activeSet()["devcouncil_git_status"] {
		t.Fatal("turn 1: devcouncil_git_status should not be active before activation")
	}
	if !activeSet()["devcouncil_search_tools"] || !activeSet()[tools.ActivateToolName] {
		t.Fatal("turn 1: discovery tools must be offered in dynamic mode")
	}

	// Activate git group during turn 1.
	res := s.pipeline.Run(context.Background(), tools.Call{
		ID: "act-1", Name: tools.ActivateToolName, Arguments: []byte(`{"tools":["git"]}`),
	})
	if res.IsError {
		t.Fatalf("activating git group failed: %s", res.Text)
	}
	if !activeSet()["devcouncil_git_status"] {
		t.Fatal("turn 1: devcouncil_git_status not active after activation")
	}

	// Turn 2: prepareTurn must keep previously activated tools intact.
	if _, _, _, err := h.prepareTurn(context.Background(), s, "S1", at); err != nil {
		t.Fatalf("turn 2 prepareTurn: %v", err)
	}
	if !s.pipeline.IsDynamic() {
		t.Fatal("turn 2: expected s.pipeline.IsDynamic() == true")
	}
	if !activeSet()["devcouncil_git_status"] {
		t.Fatal("turn 2: devcouncil_git_status activated in turn 1 was lost by prepareTurn")
	}

	// Turn 3: switch harness.dynamic_tools=false between turns.
	if err := h.reg.Set(flags.Human, dynamicToolsKey, "false"); err != nil {
		t.Fatalf("set %s=false: %v", dynamicToolsKey, err)
	}
	if _, _, _, err := h.prepareTurn(context.Background(), s, "S1", at); err != nil {
		t.Fatalf("turn 3 prepareTurn: %v", err)
	}
	if s.pipeline.IsDynamic() {
		t.Fatal("turn 3: expected s.pipeline.IsDynamic() == false after switching harness.dynamic_tools=false")
	}
	turn3 := activeSet()
	if turn3["devcouncil_search_tools"] || turn3[tools.ActivateToolName] {
		t.Fatal("turn 3: discovery tools should be omitted from offered schemas when dynamic mode is off")
	}
	if !turn3["devcouncil_git_status"] || !turn3["devcouncil_dev_inspect"] {
		t.Fatal("turn 3: expected all non-discovery tools to be offered when dynamic mode is off")
	}
}
