package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// savedLog is a log being written for a replay test. A resume reads what the
// store kept, which is not all of what a live log holds: the streamed deltas are
// not saved. So every test here replays reopened(), never the log it wrote.
type savedLog struct {
	t   *testing.T
	log *session.Log
}

func newSavedLog(t *testing.T) *savedLog { return &savedLog{t: t, log: session.NewLog()} }

func (s *savedLog) add(kind session.Type, data any) {
	s.t.Helper()
	if _, err := s.log.Append(kind, data); err != nil {
		s.t.Fatal(err)
	}
}

func (s *savedLog) prompt(text string) {
	s.t.Helper()
	s.add(session.TurnStart, nil)
	s.add(session.UserMessage, session.MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}})
}

// answer is a step's reply as the loop records it: the deltas, then the message.
func (s *savedLog) answer(blocks ...llm.ContentBlock) {
	s.t.Helper()
	s.add(session.StepStart, nil)
	for _, b := range blocks {
		switch b := b.(type) {
		case llm.TextBlock:
			s.add(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: b.Text})
		case llm.ReasoningBlock:
			if b.Text != "" {
				s.add(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkReasoning, Text: b.Text})
			}
		}
	}
	s.add(session.AssistantMessage, session.MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: blocks}})
	s.add(session.StepEnd, session.StepEndData{})
}

// reopened is the log after a real save and load.
func (s *savedLog) reopened() []session.Event {
	s.t.Helper()
	dir := filepath.Join(s.t.TempDir(), "sessions")
	s.t.Cleanup(func() { removeClosedStore(s.t, dir) })
	store := session.NewStore(dir)
	defer func() {
		if err := store.Close(); err != nil {
			s.t.Errorf("closing the session store: %v", err)
		}
	}()
	const id = "0123456789abcdef"
	if _, err := store.Save(id, s.log); err != nil {
		s.t.Fatal(err)
	}
	loaded, _, err := store.Load(id)
	if err != nil {
		s.t.Fatal(err)
	}
	events := loaded.Events()
	if len(events) == 0 {
		s.t.Fatal("nothing was saved")
	}
	for _, e := range events {
		if e.Type == session.AssistantChunk {
			s.t.Fatal("the store kept a streamed delta; these tests no longer show what a resume has to work with")
		}
	}
	return events
}

// removeClosedStore deletes a closed store's files. On Windows two of these tests
// found sessions.sqlite still in use for the 2 s TempDir's own cleanup allows.
// A handle this process leaked is never released, so it still fails here; one
// that something else on the machine holds for a while does not.
func removeClosedStore(t *testing.T, dir string) {
	t.Helper()
	start := time.Now()
	for {
		err := os.RemoveAll(dir)
		held := time.Since(start)
		if err == nil {
			if held > 2*time.Second {
				t.Logf("the closed store's files were in use for %v", held)
			}
			return
		}
		if runtime.GOOS != "windows" || held > 30*time.Second {
			t.Errorf("removing the closed store after %v: %v", held, err)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// replayed is what a tab opened on events is sent, and the tab.
func replayed(events []session.Event) ([]ui.Event, *tui.AgentView) {
	v := tui.NewAgentView("S1", "t")
	var got []ui.Event
	replayResumedLog(ui.SinkFunc(func(e ui.Event) {
		got = append(got, e)
		v.Apply(e)
	}), events, "")
	return got, v
}

func transcriptText(events []ui.Event) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString(string(e.Kind) + ": " + e.Text + "\n")
	}
	return b.String()
}

func TestASavedSessionReplaysItsRepliesAndThoughts(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("the question")
	s.answer(llm.ReasoningBlock{Text: "the thought"}, llm.TextBlock{Text: "the answer"})
	// The harness's own stand-in for a reply is not something the model said.
	s.add(session.AssistantMessage, session.MessageData{Origin: session.OriginHarness,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "placeholder"}}}})
	s.answer(llm.ReasoningBlock{Redacted: true, Signature: "x"}, llm.TextBlock{Text: "the rest"})
	s.add(session.TurnEnd, nil)

	const want = "turn.start: the question\nassistant.reasoning: the thought\nassistant.text: the answer\n" +
		"assistant.reasoning: \nassistant.text: the rest\nturn.end: \n"
	got, _ := replayed(s.reopened())
	if text := transcriptText(got); text != want {
		t.Fatalf("replay of the saved log:\n%s\nwant:\n%s", text, want)
	}
	if len(got) < 4 || got[3].ReasoningState != ui.ReasoningRedacted {
		t.Errorf("redacted thought not replayed as one: %+v", got)
	}

	// A log that still holds its deltas has the same reply twice, and must not
	// draw it twice.
	live, _ := replayed(s.log.Events())
	if n := strings.Count(transcriptText(live), "the answer"); n != 1 {
		t.Errorf("the reply is drawn %d times from a log that kept its deltas", n)
	}
}

func TestASavedSessionSaysWhichChecksDidNotPass(t *testing.T) {
	for _, tc := range []struct {
		verdict  agent.SensorVerdict
		degraded string // "" is a session that stays strict
	}{
		{agent.SensorPassed, ""},
		{agent.SensorSkipped, ""},
		{agent.SensorFailed, "end-of-turn check failed"},
		{agent.SensorDegraded, "end-of-turn check degraded"},
		{agent.SensorInterrupted, "end-of-turn check never ran"},
		{"renamed", "end-of-turn check returned an unrecognised verdict"},
		// A report that names no verdict is not "no check was owed".
		{"", "end-of-turn check returned an unrecognised verdict"},
	} {
		s := newSavedLog(t)
		s.prompt("fix the parser")
		s.answer(llm.TextBlock{Text: "Fixed the parser, everything passes."})
		s.add(session.VerifyReport, session.VerifyReportData{Verdict: string(tc.verdict), Source: "end-of-turn"})
		s.add(session.TurnEnd, nil)
		s.prompt("thanks")
		s.answer(llm.TextBlock{Text: "You are welcome."})
		s.add(session.TurnEnd, nil)

		got, v := replayed(s.reopened())
		strict, _ := v.Status.StrictSummary()
		if tc.degraded == "" {
			if !strict {
				t.Errorf("verdict %q: the resumed session is not strict: %v", tc.verdict, v.Status.Degraded)
			}
			continue
		}
		if strict || !slices.Equal(v.Status.Degraded, []string{tc.degraded}) {
			t.Errorf("verdict %q: strict=%v degraded=%q, want %q", tc.verdict, strict, v.Status.Degraded, tc.degraded)
		}
		// Said with the turn it is about, in the words the live run used.
		said := ""
		for _, e := range got {
			if e.Text == "thanks" {
				break
			}
			if len(e.Degraded) > 0 {
				said = e.Text
			}
		}
		if said == "" {
			t.Errorf("verdict %q: nothing is said before the next prompt", tc.verdict)
		}
		for _, live := range outcomeNotices(agent.Outcome{Sensor: tc.verdict}, 0) {
			if said != live.Text {
				t.Errorf("verdict %q: replay says %q, the live run said %q", tc.verdict, said, live.Text)
			}
		}
	}
}

// Only the last verdict of a turn is what the turn ended on.
func TestASavedTurnThatPassedAfterABounceReadsAsPassed(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("fix the parser")
	s.add(session.VerifyReport, session.VerifyReportData{Verdict: string(agent.SensorFailed)})
	s.add(session.VerifyReport, session.VerifyReportData{Verdict: string(agent.SensorPassed), Bounce: 1})
	s.add(session.TurnEnd, nil)
	got, v := replayed(s.reopened())
	if strict, why := v.Status.StrictSummary(); !strict {
		t.Errorf("not strict: %s", why)
	}
	if !strings.Contains(transcriptText(got), "sent this turn back 1 time(s)") {
		t.Errorf("the bounce is not mentioned:\n%s", transcriptText(got))
	}
}

func TestASavedSessionSaysWhatElseWentWrongInATurn(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("go")
	s.add(session.MalformedToolCall, session.MalformedCallData{Tool: "read_file", Reason: "cut off"})
	s.add(session.MalformedRecovery, session.MalformedRecoveryData{Action: "exhausted", Reason: "total", Total: 6})
	s.add(session.DecodingCompensated, session.DecodingData{ArgumentsRepaired: true})
	s.add(session.DecodingCompensated, session.DecodingData{FallbackFormat: "hermes"})
	s.add(session.ContextOverflow, session.OverflowData{EstimatedTokens: 9, Threshold: 5, ContextWindow: 6})
	s.add(session.TurnEnd, nil)
	_, v := replayed(s.reopened())
	for _, want := range []string{
		"repeated malformed tool calls exhausted retries", "tool call arguments repaired",
		"tool calls recovered from text", "history exceeded the context budget",
	} {
		if !slices.Contains(v.Status.Degraded, want) {
			t.Errorf("%q is missing from %q", want, v.Status.Degraded)
		}
	}
}

func TestTheReplaysCutKeepsOverridesAndUnrunChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		add  func(*savedLog)
		want func(tui.Status) bool
	}{
		{"override", func(s *savedLog) {
			for range 2 {
				s.add(session.GrantApplied, session.GrantData{GrantID: "g1", Rule: "protected-path", Target: "/etc/hosts", GrantedBy: "op"})
			}
		}, func(st tui.Status) bool { return st.Grants == 2 }},
		{"unrun check", func(s *savedLog) {
			for range 2 {
				s.add(session.PolicyQualified, session.QualificationData{Tool: "write_file", Degraded: []string{"secret scan could not run"}})
			}
		}, func(st tui.Status) bool { return slices.Equal(st.Degraded, []string{"secret scan could not run"}) }},
		{"failed end-of-turn check", func(s *savedLog) {
			s.add(session.VerifyReport, session.VerifyReportData{Verdict: string(agent.SensorFailed)})
		}, func(st tui.Status) bool { return slices.Equal(st.Degraded, []string{"end-of-turn check failed"}) }},
	} {
		s := newSavedLog(t)
		s.prompt("first")
		tc.add(s)
		s.add(session.TurnEnd, nil)
		for range 250 {
			s.prompt("next")
			s.answer(llm.TextBlock{Text: "ok"})
			s.add(session.TurnEnd, nil)
		}
		got, v := replayed(s.reopened())
		if len(got) == 0 || len(got) > maxReplayEvents+3 {
			t.Fatalf("%s: %d events replayed", tc.name, len(got))
		}
		if strict, _ := v.Status.StrictSummary(); strict || !tc.want(v.Status) {
			t.Errorf("%s: strict=%v grants=%d degraded=%q after the cut", tc.name, strict, v.Status.Grants, v.Status.Degraded)
		}
		if tc.name == "override" && !strings.Contains(got[0].Text, "2 override(s)") {
			t.Errorf("the omission notice does not mention the overrides: %q", got[0].Text)
		}
		if !got[0].Qualified() {
			t.Errorf("%s: the omission notice reads as a clean one", tc.name)
		}
	}
}
