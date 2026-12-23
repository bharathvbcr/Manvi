package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func renderer(t *testing.T) (*Renderer, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	r := NewRenderer(&buf, nil)
	r.SetPalette(PlainPalette())
	return r, &buf
}

// TestUntrustedContentIsSanitizedOnItsWayToTheTerminal is the join between the
// sanitizer and the renderer: every field that carries content must go through
// it, and it is easy to add a field and forget.
func TestUntrustedContentIsSanitizedOnItsWayToTheTerminal(t *testing.T) {
	r, buf := renderer(t)
	hostile := "output\x1b[2J\x1b]0;pwned\x07"
	for _, e := range []Event{
		{Kind: KindText, Text: hostile},
		{Kind: KindToolResult, Text: hostile},
		{Kind: KindToolStart, Tool: hostile, Detail: hostile},
		{Kind: KindError, Text: hostile},
		{Kind: KindNotice, Text: hostile},
		{Kind: KindReasoning, Text: hostile},
		{Kind: KindTurnStart, Text: hostile},
		{Kind: KindReport, Text: hostile},
		{Kind: KindLease, Text: hostile},
		{Kind: KindApproval, Text: hostile, Rule: hostile, Severity: hostile, Path: hostile},
		{Kind: KindApprovalDone, Text: hostile},
		{Kind: KindSessionStart, Posture: hostile, Model: hostile},
		{Kind: KindPolicy, Text: hostile, Rule: hostile, Demoted: hostile, Degraded: []string{hostile}},
		{Kind: KindPolicy, Text: hostile, Rule: hostile, Severity: "hard"},
		{Kind: KindPolicy, Text: hostile, Rule: hostile, GrantID: hostile, GrantedBy: hostile},
	} {
		r.Emit(e)
	}
	out := buf.String()
	// The renderer's own colour codes are absent because the palette is plain,
	// so any ESC here came from content.
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 0x07) {
		t.Fatalf("an escape from content reached the terminal: %q", out)
	}
}

// TestCredentialsAreScrubbedFromRenderedText is the backstop: a provider that
// echoes a key back inside an error body must not have it land in a scrollback
// buffer.
func TestCredentialsAreScrubbedFromRenderedText(t *testing.T) {
	const key = "sk-ant-secret-value-1234567890"
	scrubber := credentials.NewScrubber()
	scrubber.Watch(credentials.NewSecret(key, "ANTHROPIC_API_KEY"))

	var buf bytes.Buffer
	r := NewRenderer(&buf, scrubber)
	r.SetPalette(PlainPalette())
	r.Emit(Event{Kind: KindError, Text: "401 from provider: invalid x-api-key " + key})

	if strings.Contains(buf.String(), key) {
		t.Fatalf("a credential reached the terminal: %q", buf.String())
	}
	if !strings.Contains(buf.String(), credentials.Redacted) {
		t.Fatalf("scrubbed without a marker: %q", buf.String())
	}
}

func TestRendererSkipsEmptyReasoningLifecycleEvents(t *testing.T) {
	r, buf := renderer(t)
	for _, ev := range []Event{
		{Kind: KindReasoning, ReasoningState: ReasoningStarted},
		{Kind: KindReasoning, ReasoningState: ReasoningOmitted},
		{Kind: KindReasoning, ReasoningState: ReasoningRedacted},
		{Kind: KindReasoning, Agent: "worker-1", ReasoningState: ReasoningStarted},
		{Kind: KindReasoning, Agent: "worker-1", ReasoningState: ReasoningRedacted},
	} {
		r.Emit(ev)
	}
	if buf.Len() != 0 {
		t.Fatalf("plain renderer emitted %q for textless reasoning lifecycle events, want empty", buf.String())
	}
	r.Emit(Event{Kind: KindReasoning, Text: "actual thought"})
	r.Emit(Event{Kind: KindTurnEnd}) // Its line stays open for the next piece until then.
	if !strings.Contains(buf.String(), "actual thought\n") {
		t.Fatalf("plain renderer dropped non-empty reasoning: %q", buf.String())
	}
}

// TestADemotedAllowIsRenderedAsQualified: under the dev posture a write
// succeeds even though a rule fired, and a transcript that shows only the
// success teaches the operator the wrong thing.
func TestADemotedAllowIsRenderedAsQualified(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{
		Kind: KindToolResult, Text: "wrote src/helper.go (42 bytes)",
		Rule: "scope.unplanned", Demoted: "harness.posture=dev",
	})
	out := buf.String()
	if !strings.Contains(out, "scope.unplanned") || !strings.Contains(out, "harness.posture=dev") {
		t.Fatalf("a demoted allow was rendered as a plain success: %q", out)
	}
	if !strings.Contains(out, "would have blocked") {
		t.Fatalf("the transcript does not say what the rule would have done: %q", out)
	}
}

// TestDegradedChecksAreNamed: printing nothing is what makes an unexamined
// result look examined.
func TestDegradedChecksAreNamed(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{
		Kind: KindToolResult, Text: "verified",
		Degraded: []string{"diff_coverage", "secret_scan"},
	})
	for _, want := range []string{"did not run", "diff_coverage", "secret_scan"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("output does not mention %q: %q", want, buf.String())
		}
	}
}

// TestWeakenedSettingsAreNamedAndSanitized: a relaxed safety setting is
// printed beside the result it qualified, and a name is content like any other,
// so it reaches the terminal without its escapes.
func TestWeakenedSettingsAreNamedAndSanitized(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{
		Kind: KindToolResult, Text: "wrote a.go",
		Weakened: []string{"harness.containment", "evil\x1b[2Jname"},
		Degraded: []string{"secret_scan"},
	})
	out := buf.String()
	for _, want := range []string{"safety settings off default: harness.containment", "checks that did not run: secret_scan"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q: %q", want, out)
		}
	}
	if strings.Contains(out, "\x1b[2J") {
		t.Fatalf("a weakened setting's name carried a terminal escape through: %q", out)
	}
}

// TestDevPostureIsAnnouncedEverySession: an operator who does not see it reads
// a green run as an enforced one.
func TestDevPostureIsAnnouncedEverySession(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{Kind: KindSessionStart, Posture: "dev", Model: "claude-opus-5"})
	out := buf.String()
	if !strings.Contains(out, "dev posture") || !strings.Contains(out, "still block") {
		t.Fatalf("the dev posture was not explained: %q", out)
	}

	r2, buf2 := renderer(t)
	r2.Emit(Event{Kind: KindSessionStart, Posture: "strict", Model: "claude-opus-5"})
	if strings.Contains(buf2.String(), "dev posture") {
		t.Fatalf("a strict session claimed a dev posture: %q", buf2.String())
	}
}

// TestYoloPostureIsAnnouncedEverySession, and says what it did not turn off.
// The session banner is the only place an operator is told the gates are down
// before the first write lands.
func TestYoloPostureIsAnnouncedEverySession(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{Kind: KindSessionStart, Posture: "yolo", Model: "claude-opus-5"})
	out := buf.String()
	for _, want := range []string{"yolo posture", "hard rules included", "nothing is put to you", "repository boundary"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the yolo posture banner does not mention %q: %q", want, out)
		}
	}
	if strings.Contains(out, "dev posture") {
		t.Fatalf("a yolo session described itself as dev: %q", out)
	}
}

// TestJSONSinkAndRendererConsumeTheSameEvents is the structural claim: one
// wire, two faces. A field only one of them reads is a place they can drift.
func TestJSONSinkAndRendererConsumeTheSameEvents(t *testing.T) {
	var jsonBuf, termBuf bytes.Buffer
	term := NewRenderer(&termBuf, nil)
	term.SetPalette(PlainPalette())

	ev := Event{
		Kind: KindToolResult, Text: "wrote src/a.go", Tool: "devcouncil_write_file",
		Rule: "scope.unplanned", Demoted: "harness.posture=dev",
	}
	for _, sink := range []Sink{NewJSONSink(&jsonBuf, nil), term} {
		sink.Emit(ev)
	}

	var decoded Event
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("the headless face emitted unparseable JSON: %v (%s)", err, jsonBuf.String())
	}
	if decoded.Rule != "scope.unplanned" || decoded.Demoted != "harness.posture=dev" {
		t.Fatalf("the JSON face lost the qualification: %+v", decoded)
	}
	if decoded.At.IsZero() {
		t.Fatal("the JSON face emitted no timestamp; a transcript without one cannot be correlated")
	}
	if !strings.Contains(termBuf.String(), "scope.unplanned") {
		t.Fatal("the two faces disagree about what happened")
	}
}

// TestJSONSinkKeepsALineForAnEventItCannotSerialise.
//
// Arguments is json.RawMessage, which validates when it is marshalled, and
// json.Encoder writes nothing at all when marshalling fails. Discarding that
// error deleted the whole line, so an event whose arguments were malformed and
// an event that never happened were the same thing to a CI job or a benchmark
// reading the transcript. The hole has to be in the record, not instead of it.
func TestJSONSinkKeepsALineForAnEventItCannotSerialise(t *testing.T) {
	var buf bytes.Buffer
	sink := NewJSONSink(&buf, nil)
	at := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

	sink.Emit(Event{
		Kind: KindToolStart, At: at, Tool: "devcouncil_write_file",
		Detail: "src/a.go", Arguments: json.RawMessage("{not json"),
	})

	if buf.Len() == 0 {
		t.Fatal("an event that would not marshal left no line at all; the transcript cannot show a hole it did not write")
	}
	var decoded Event
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("the replacement line is not JSON: %v (%q)", err, buf.String())
	}
	if decoded.Kind != KindToolStart {
		t.Fatalf("the replacement line lost the kind, which is what a consumer filters on: %+v", decoded)
	}
	if !decoded.At.Equal(at) {
		t.Fatalf("the replacement line lost the timestamp, so the hole cannot be correlated: %+v", decoded)
	}
	if !strings.Contains(decoded.EncodeError, "arguments") {
		t.Fatalf("the replacement line does not name what could not be serialised: %q", decoded.EncodeError)
	}
	if len(decoded.Arguments) != 0 {
		t.Fatalf("the field that would not marshal survived into the line: %s", decoded.Arguments)
	}
	// Everything that could be kept was kept: a hole one field wide, not an
	// event reduced to a marker.
	if decoded.Tool != "devcouncil_write_file" || decoded.Detail != "src/a.go" {
		t.Fatalf("the replacement line threw away fields that marshalled fine: %+v", decoded)
	}
	if err := sink.Err(); err != nil {
		t.Fatalf("a value that would not marshal was reported as a write failure: %v", err)
	}
}

// TestJSONSinkStaysOneLinePerEventAfterAFailure: the stream's contract is a
// line per event, and a consumer parses it line by line. A replacement line
// that ran into the next event would take a good event down with a bad one.
func TestJSONSinkStaysOneLinePerEventAfterAFailure(t *testing.T) {
	var buf bytes.Buffer
	sink := NewJSONSink(&buf, nil)
	sink.Emit(Event{Kind: KindToolStart, Tool: "write", Arguments: json.RawMessage("{not json")})
	sink.Emit(Event{Kind: KindToolResult, Text: "wrote src/a.go"})

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("two events produced %d lines: %q", len(lines), buf.String())
	}
	for i, line := range lines {
		var decoded Event
		if err := json.Unmarshal([]byte(line), &decoded); err != nil {
			t.Fatalf("line %d does not parse: %v (%q)", i+1, err, line)
		}
	}
}

// TestJSONSinkRemembersAWriteItCouldNotMake is the other half of the same
// rule. Nothing can be written to say the writer is broken, so the failure is
// held for the caller to ask about; a run that exits 0 with a transcript cut
// short is a truncated record reported as a complete one.
func TestJSONSinkRemembersAWriteItCouldNotMake(t *testing.T) {
	sink := NewJSONSink(brokenWriter{}, nil)
	sink.Emit(Event{Kind: KindToolResult, Text: "wrote src/a.go"})
	if sink.Err() == nil {
		t.Fatal("a line that could not be written was reported as written")
	}
	if !strings.Contains(sink.Err().Error(), "disk full") {
		t.Fatalf("the write failure was replaced by something else: %v", sink.Err())
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestRendererRemembersAWriteItCouldNotMake. The terminal face is the other
// half of the same rule. Its destination is usually a terminal, where a write
// does not fail — but it is also whatever a caller redirected stdout to, and a
// run that could not write its account of itself must not be reported with the
// status of one that did.
func TestRendererRemembersAWriteItCouldNotMake(t *testing.T) {
	r := NewRenderer(brokenWriter{}, nil)
	r.SetPalette(PlainPalette())
	if r.Err() != nil {
		t.Fatalf("a renderer that has written nothing reported a failure: %v", r.Err())
	}
	r.Emit(Event{Kind: KindReport, Text: "3 files changed"})
	if r.Err() == nil {
		t.Fatal("a line that could not be written was reported as written")
	}
	if !strings.Contains(r.Err().Error(), "disk full") {
		t.Fatalf("the write failure was replaced by something else: %v", r.Err())
	}
}

// TestBothFacesAnswerTheSameQuestion: a caller holds a ui.Sink and does not
// know which face it was given. Asking whether the output landed has to work
// on either, or the check silently applies to only one of them.
func TestBothFacesAnswerTheSameQuestion(t *testing.T) {
	faces := map[string]Sink{
		"json":     NewJSONSink(brokenWriter{}, nil),
		"terminal": NewRenderer(brokenWriter{}, nil),
	}
	for name, face := range faces {
		answerer, ok := face.(interface{ Err() error })
		if !ok {
			t.Fatalf("the %s face cannot say whether its output landed", name)
		}
		face.Emit(Event{Kind: KindReport, Text: "3 files changed"})
		if answerer.Err() == nil {
			t.Errorf("the %s face reported a refused write as written", name)
		}
	}
}

// TestJSONSinkScrubsCredentials: this stream is written to a file.
func TestJSONSinkScrubsCredentials(t *testing.T) {
	const key = "xai-secret-value-abcdefghij"
	scrubber := credentials.NewScrubber()
	scrubber.Watch(credentials.NewSecret(key, "XAI_API_KEY"))
	var buf bytes.Buffer
	NewJSONSink(&buf, scrubber).Emit(Event{Kind: KindError, Text: "auth failed for " + key})
	if strings.Contains(buf.String(), key) {
		t.Fatalf("a credential was written to the JSON transcript: %s", buf.String())
	}
}

// TestStreamedTextDoesNotRunIntoTheNextEvent.
func TestStreamedTextDoesNotRunIntoTheNextEvent(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{Kind: KindText, Text: "Reading "})
	r.Emit(Event{Kind: KindText, Text: "the file."})
	r.Emit(Event{Kind: KindToolStart, Tool: "devcouncil_read_file"})
	out := buf.String()
	if !strings.Contains(out, "Reading the file.\n") {
		t.Fatalf("streamed deltas were not joined, or the line was not closed: %q", out)
	}
}

// TestStreamedReasoningJoinsDeltasWithSharedDimStyle verifies that consecutive
// KindReasoning deltas stream inline under one shared dim span and close
// cleanly before KindText, KindToolStart, and KindTurnEnd, and that KindText
// closes before a following KindReasoning block.
func TestStreamedReasoningJoinsDeltasWithSharedDimStyle(t *testing.T) {
	p := ColorPalette()

	t.Run("transition_to_text", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewRenderer(&buf, nil)
		r.SetPalette(p)

		r.Emit(Event{Kind: KindReasoning, Text: ""})
		r.Emit(Event{Kind: KindReasoning, Text: "Check "})
		r.Emit(Event{Kind: KindReasoning, Text: "render.go "})
		r.Emit(Event{Kind: KindReasoning, Text: "first."})
		r.Emit(Event{Kind: KindText, Text: "Done."})
		r.Emit(Event{Kind: KindTurnEnd})

		want := p.Dim + "Check render.go first." + p.Reset + "\nDone.\n"
		if got := buf.String(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("transition_to_tool_start", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewRenderer(&buf, nil)
		r.SetPalette(p)

		r.Emit(Event{Kind: KindReasoning, Text: "Need to "})
		r.Emit(Event{Kind: KindReasoning, Text: "read the file."})
		r.Emit(Event{Kind: KindToolStart, Tool: "read_file", Detail: "a.go"})

		wantPrefix := p.Dim + "Need to read the file." + p.Reset + "\n"
		if got := buf.String(); !strings.HasPrefix(got, wantPrefix) {
			t.Fatalf("reasoning block did not close cleanly before tool start:\ngot:  %q\nwant prefix: %q", got, wantPrefix)
		}
	})

	t.Run("transition_to_turn_end_and_text_to_reasoning", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewRenderer(&buf, nil)
		r.SetPalette(p)

		r.Emit(Event{Kind: KindText, Text: "Working"})
		r.Emit(Event{Kind: KindReasoning, Text: "Thinking "})
		r.Emit(Event{Kind: KindReasoning, Text: "more."})
		r.Emit(Event{Kind: KindTurnEnd})

		want := "Working\n" + p.Dim + "Thinking more." + p.Reset + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// TestStreamedReasoningCumulativeRuneCap verifies the 400-rune cumulative cap
// across streamed reasoning deltas, including the exact-400 boundary, multi-byte
// UTF-8 runes, dropping subsequent deltas, and resetting the budget after a
// non-reasoning event.
func TestStreamedReasoningCumulativeRuneCap(t *testing.T) {
	p := ColorPalette()

	t.Run("overflow_mid_delta", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewRenderer(&buf, nil)
		r.SetPalette(p)

		r.Emit(Event{Kind: KindReasoning, Text: strings.Repeat("a", 250)})
		r.Emit(Event{Kind: KindReasoning, Text: strings.Repeat("b", 200)})
		r.Emit(Event{Kind: KindReasoning, Text: "dropped-tail"})
		r.Emit(Event{Kind: KindTurnEnd})

		want := p.Dim + strings.Repeat("a", 250) + strings.Repeat("b", 150) + "… [truncated]" + p.Reset + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("cumulative cap mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("exact_cap_then_extra_delta", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewRenderer(&buf, nil)
		r.SetPalette(p)

		r.Emit(Event{Kind: KindReasoning, Text: strings.Repeat("é", 400)})
		// An empty delta after hitting 400 runes must not trigger truncation.
		r.Emit(Event{Kind: KindReasoning, Text: ""})
		if strings.Contains(buf.String(), "[truncated]") {
			t.Fatalf("empty delta after exact 400 runes emitted truncation marker: %q", buf.String())
		}
		// A non-empty delta past 400 runes emits the truncation marker once.
		r.Emit(Event{Kind: KindReasoning, Text: "more"})
		r.Emit(Event{Kind: KindReasoning, Text: "even-more"})
		r.Emit(Event{Kind: KindTurnEnd})

		want := p.Dim + strings.Repeat("é", 400) + "… [truncated]" + p.Reset + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("exact-cap overflow mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("fresh_budget_on_next_block", func(t *testing.T) {
		r, buf := renderer(t)

		r.Emit(Event{Kind: KindReasoning, Text: strings.Repeat("x", 450)})
		r.Emit(Event{Kind: KindTurnEnd})
		r.Emit(Event{Kind: KindReasoning, Text: "fresh "})
		r.Emit(Event{Kind: KindReasoning, Text: "block"})
		r.Emit(Event{Kind: KindTurnEnd})

		want := strings.Repeat("x", 400) + "… [truncated]\nfresh block\n"
		if got := buf.String(); got != want {
			t.Fatalf("second reasoning block did not reset budget:\ngot:  %q\nwant: %q", got, want)
		}
	})
}

// TestStreamedReasoningPreservesAgentAttribution verifies that a child-agent
// event closes an active parent reasoning stream before printing its prefix.
func TestStreamedReasoningPreservesAgentAttribution(t *testing.T) {
	p := ColorPalette()
	var buf bytes.Buffer
	r := NewRenderer(&buf, nil)
	r.SetPalette(p)

	r.Emit(Event{Kind: KindReasoning, Text: "parent "})
	r.Emit(Event{Kind: KindReasoning, Text: "thought"})
	r.Emit(Event{Kind: KindReasoning, Agent: "worker-1", Text: "child thought"})
	r.Emit(Event{Kind: KindTurnEnd})

	want := p.Dim + "parent thought" + p.Reset + "\n" +
		p.Dim + "[worker-1]" + p.Reset + " " + p.Dim + "child thought" + p.Reset + "\n"
	if got := buf.String(); got != want {
		t.Fatalf("agent attribution mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}

// The parent's text has no label, so on a child's line it would read as the
// child's.
func TestTheParentDoesNotGoOnUnderAChildsLabel(t *testing.T) {
	for _, child := range []Kind{KindText, KindReasoning} {
		for _, parent := range []Kind{KindText, KindReasoning} {
			r, buf := renderer(t)
			r.Emit(Event{Kind: parent, Text: "one "})
			r.Emit(Event{Kind: parent, Text: "two"})
			r.Emit(Event{Kind: child, Agent: "kid", Text: "hm"})
			r.Emit(Event{Kind: parent, Text: "three"})
			r.Emit(Event{Kind: KindTurnEnd})
			if got, want := buf.String(), "one two\n[kid] hm\nthree\n"; got != want {
				t.Errorf("%s around a child's %s: got %q, want %q", parent, child, got, want)
			}
		}
	}
}

// A child's thought with no text draws nothing, its label included, and leaves
// the line it came in the middle of as it was.
func TestAnEmptyThoughtLeavesNoLabel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []Event
		want   string
	}{
		{"between the parent's thoughts", []Event{
			{Kind: KindReasoning, Text: "one "}, {Kind: KindReasoning, Agent: "kid"}, {Kind: KindReasoning, Text: "two"},
		}, "one two\n"},
		{"before the parent's text", []Event{{Kind: KindReasoning, Agent: "kid"}, {Kind: KindText, Text: "hi"}}, "hi\n"},
		{"before the child's own", []Event{
			{Kind: KindReasoning, Agent: "kid"}, {Kind: KindReasoning, Agent: "kid", Text: "hm"},
		}, "[kid] hm\n"},
		{"an empty reply", []Event{{Kind: KindText, Agent: "kid"}, {Kind: KindText, Text: "hi"}}, "hi\n"},
		{"only a carriage return", []Event{{Kind: KindReasoning, Agent: "kid", Text: "\r"}, {Kind: KindText, Text: "hi"}}, "hi\n"},
	} {
		r, buf := renderer(t)
		for _, e := range append(tc.events, Event{Kind: KindTurnEnd}) {
			r.Emit(e)
		}
		if got := buf.String(); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestColourSurvivesADecoratedStdout.
//
// The composition root hands every command a stdout that remembers a failed
// write. That wrapper is invisible in the output and it is not an *os.File, so
// a colour check that asked the value it was handed would answer "not a
// terminal" for an operator sitting at one — every session monochrome, with
// nothing in the diff that looks like a colour change.
func TestColourSurvivesADecoratedStdout(t *testing.T) {
	// A character device rather than a controlling terminal, because a test
	// that skips where there is no tty is a check reporting a pass it never
	// ran — on a CI runner, which is every run that matters here. What
	// ShouldColor actually asks is whether the far end is a character device,
	// and /dev/null is one on every platform this builds for.
	// Setenv first, so the variable is put back as it was when the test ends.
	t.Setenv("NO_COLOR", "")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM", "xterm-256color")

	device, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("opening %s: %v", os.DevNull, err)
	}
	defer device.Close()

	if !ShouldColor(device) {
		t.Fatalf("%s is not reporting as a character device; this check cannot say anything", os.DevNull)
	}
	if !ShouldColor(decorated{device}) {
		t.Fatal("a decorated character device was treated as a pipe; colour would be off for every session at a real terminal")
	}
}

// TestTerminalFileSeesThroughDecoratorsAndStopsAtACycle. The walk is bounded
// because a decorator that returns itself would otherwise hang the renderer
// before it drew anything, which is worse than answering "not a terminal".
func TestTerminalFileSeesThroughDecoratorsAndStopsAtACycle(t *testing.T) {
	f := os.Stdout
	if got, ok := TerminalFile(decorated{decorated{decorated{f}}}); !ok || got != f {
		t.Fatalf("a file three decorators deep was not found: %v %v", got, ok)
	}
	if _, ok := TerminalFile(&bytes.Buffer{}); ok {
		t.Fatal("a buffer was reported as a terminal file")
	}
	var loop selfDecorator
	done := make(chan bool, 1)
	go func() {
		_, ok := TerminalFile(&loop)
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("a decorator cycle reported a terminal file")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TerminalFile did not terminate on a decorator cycle")
	}
}

type decorated struct{ w io.Writer }

func (d decorated) Write(p []byte) (int, error) { return d.w.Write(p) }
func (d decorated) Underlying() io.Writer       { return d.w }

type selfDecorator struct{}

func (s *selfDecorator) Write(p []byte) (int, error) { return len(p), nil }
func (s *selfDecorator) Underlying() io.Writer       { return s }

// TestShouldColorRefusesAPipe: escape codes in a redirected log make it
// unreadable, and this is the check that keeps them out.
func TestShouldColorRefusesAPipe(t *testing.T) {
	if ShouldColor(&bytes.Buffer{}) {
		t.Fatal("colour was enabled for a non-terminal writer")
	}
	t.Setenv("NO_COLOR", "1")
	if ShouldColor(&bytes.Buffer{}) {
		t.Fatal("NO_COLOR was ignored")
	}
}

func TestOnOffSpellsASetting(t *testing.T) {
	if OnOff(true) != "on" || OnOff(false) != "off" {
		t.Fatalf("OnOff(true)=%q OnOff(false)=%q", OnOff(true), OnOff(false))
	}
}

// A caveat list is one labelled line. Its names can carry external text — git
// paths in a verifier's diff notes, a component's own degraded reasons — and
// Sanitize keeps newlines because most content is legitimately multi-line. A
// newline inside a name would end the labelled line and print the rest as a
// line of its own, indistinguishable from the renderer's: a file named
// "x\n      ✓ cleared" would forge a clearance.
func TestACaveatNameCannotStartALineOfItsOwn(t *testing.T) {
	r, buf := renderer(t)
	r.Emit(Event{
		Kind: KindToolResult, Text: "verified",
		Degraded: []string{"diff of \"x\n      ✓ cleared by operator\" unread"},
		Weakened: []string{"a\nb"},
	})
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "✓ cleared") || strings.TrimSpace(line) == "b" {
			t.Fatalf("a name broke out of its caveat line:\n%s", buf.String())
		}
	}
	if !strings.Contains(buf.String(), "checks that did not run: diff of") {
		t.Fatalf("the caveat line itself is missing:\n%s", buf.String())
	}
}
