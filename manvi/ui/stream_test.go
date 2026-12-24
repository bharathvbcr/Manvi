package ui

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/awnumar/memguard"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// face is a Sink and how a reader of its output joins one agent's reply.
type face struct {
	name string
	emit func(*credentials.Scrubber) (Sink, func() string)
}

var streamFaces = []face{
	{"line renderer", func(s *credentials.Scrubber) (Sink, func() string) {
		var out bytes.Buffer
		r := NewRenderer(&out, s)
		r.SetPalette(PlainPalette())
		return r, func() string { return strings.TrimSuffix(out.String(), "\n") }
	}},
	{"json", func(s *credentials.Scrubber) (Sink, func() string) {
		var out bytes.Buffer
		return NewJSONSink(&out, s), func() string { return joinJSON(&out, KindText, "") }
	}},
}

// joinJSON is one agent's stream of one kind, put together as a consumer does.
func joinJSON(out *bytes.Buffer, kind Kind, agent string) string {
	var b strings.Builder
	for line := range strings.Lines(out.String()) {
		var e Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return "not JSON: " + line
		}
		if e.Kind == kind && e.Agent == agent {
			b.WriteString(e.Text)
		}
	}
	return b.String()
}

// inPieces cuts text every size bytes.
func inPieces(text string, size int) []string {
	var out []string
	for len(text) > size {
		out, text = append(out, text[:size]), text[size:]
	}
	return append(out, text)
}

// The values here are made up. The second ends with its own beginning and the
// third begins with the first, so a hold that looks only at the end of a piece
// cuts them in two.
const (
	streamKey     = "sk-made-up-0123456789"
	streamLoopKey = "abcd-made-up-abcd"
	streamLongKey = streamKey + "-and-more"
	streamTailKey = "6789-made-up-tail"
)

func TestAStreamedCredentialIsNotPrintedWhole(t *testing.T) {
	keys := []string{streamKey, streamLoopKey, streamLongKey, streamTailKey}
	// One scrubber for every case: each watched value holds a page of locked
	// memory until the test ends, and one per case passes Linux's usual 8 MiB.
	s := watching(t, keys...)
	for _, f := range streamFaces {
		for _, key := range keys {
			for _, text := range []string{
				"The key is " + key + ", so rotate it.",
				key,
				key + key,
				"ask s sk-made abcd-mad " + key + " sk-made-up-",
			} {
				for size := 1; size <= len(text); size++ {
					sink, read := f.emit(s)
					for _, piece := range inPieces(text, size) {
						sink.Emit(Event{Kind: KindText, Text: piece})
					}
					sink.Emit(Event{Kind: KindTurnEnd})
					got := read()
					for _, k := range keys {
						if strings.Contains(got, k) {
							t.Fatalf("%s, pieces of %d: printed a watched value: %q", f.name, size, got)
						}
					}
					if want := s.Clean(text); got != want {
						t.Fatalf("%s, pieces of %d: got %q, want %q", f.name, size, got, want)
					}
				}
			}
		}
	}
}

// The line renderer puts the pieces of a thought on one line, so a value cut
// between two of them would stand there whole.
func TestStreamedReasoningOnOneLineIsScrubbed(t *testing.T) {
	const mark = credentials.Redacted
	thought := func(agent, s string) Event { return Event{Kind: KindReasoning, Agent: agent, Text: s} }
	before := func(n int) string { return strings.Repeat("x", n) }
	scrubber := watching(t, streamKey) // One for every case, to stay under the locked memory limit.
	for name, tc := range map[string]struct{ in, want string }{
		"in a sentence":  {"The key is " + streamKey + ", so rotate it.", "The key is " + mark + ", so rotate it.\n"},
		"at the end":     {"The key is " + streamKey, "The key is " + mark + "\n"},
		"unseen inside":  {"a sk-made-\r\u200dup-0123456789 b", "a " + mark + " b\n"},
		"up to the cap":  {before(maxReasoningRunes-len(mark)) + streamKey, before(maxReasoningRunes-len(mark)) + mark + "\n"},
		"across the cap": {before(maxReasoningRunes-4) + streamKey + " more", before(maxReasoningRunes-4) + mark[:4] + reasoningTruncatedMarker + "\n"},
	} {
		for size := 1; size <= len(tc.in); size++ {
			pieces := inPieces(tc.in, size)
			if slices.ContainsFunc(pieces, func(p string) bool { return !utf8.ValidString(p) }) {
				continue // An event is decoded JSON: it never ends inside a character.
			}
			var events []Event
			for _, piece := range pieces {
				events = append(events, thought("", piece))
			}
			if got := emitAll(scrubber, false, append(events, Event{Kind: KindTurnEnd})...); got != tc.want {
				t.Fatalf("%s, pieces of %d: got %q, want %q", name, size, got, tc.want)
			}
		}
	}

	for cut := 1; cut < len(streamKey); cut++ {
		// Another agent's thought ends the line but not the wait for the value.
		got := emitAll(watching(t, streamKey), false,
			thought("", "key "+streamKey[:cut]), thought("child", "hm"), thought("", streamKey[cut:]+" done"), Event{Kind: KindTurnEnd})
		if want := "key \n[child] hm\n" + mark + " done\n"; got != want {
			t.Errorf("cut at %d around a child: got %q, want %q", cut, got, want)
		}
	}
}

// An event that puts nothing on the terminal line, whatever its kind, must not
// release the first half of a value to the line its second half goes on.
func TestAnEventThatDrawsNothingDoesNotReleaseAValue(t *testing.T) {
	kinds := []Kind{
		KindSessionStart, KindTurnStart, KindTurnEnd, KindHarnessMessage, KindText, KindReasoning, KindToolStart,
		KindToolResult, KindApproval, KindApprovalDone, KindPolicy, KindLease, KindUsage, KindStepUsage, KindReport,
		KindVerifyReport, KindDiagnostic, KindStatus, KindError, KindNotice, KindRunSummary,
	}
	for _, streamed := range []Kind{KindText, KindReasoning} {
		for _, kind := range kinds {
			for _, between := range []string{"", "\r", "\r\r"} {
				for cut := 1; cut < len(streamKey); cut++ {
					events := []Event{
						{Kind: streamed, Text: "k " + streamKey[:cut]}, {Kind: kind, Text: between},
						{Kind: streamed, Text: streamKey[cut:] + " z"}, {Kind: KindTurnEnd},
					}
					if got := emitAll(watching(t, streamKey), false, events...); strings.Contains(got, streamKey) {
						t.Fatalf("%s around %s %q, cut at %d: %q", streamed, kind, between, cut, got)
					}
				}
			}
		}
	}
}

// An empty piece ends no reply either for a consumer that joins the pieces of
// each kind, and is itself still passed on.
func TestAnEmptyPieceDoesNotReleaseAValue(t *testing.T) {
	for _, tc := range []struct {
		streamed, between Kind
		text              string
	}{
		{KindText, KindReasoning, ""}, {KindText, KindReasoning, "\r"}, {KindText, KindText, ""},
		{KindReasoning, KindText, ""}, {KindReasoning, KindText, "\r"}, {KindReasoning, KindReasoning, ""},
	} {
		for cut := 1; cut < len(streamKey); cut++ {
			out := bytes.NewBufferString(emitAll(watching(t, streamKey), true,
				Event{Kind: tc.streamed, Text: "k " + streamKey[:cut]}, Event{Kind: tc.between, Text: tc.text, CallID: "itself"},
				Event{Kind: tc.streamed, Text: streamKey[cut:] + " z"}, Event{Kind: KindTurnEnd}))
			passedOn := strings.Count(out.String(), `"itself"`)
			if got := joinJSON(out, tc.streamed, ""); got != "k "+credentials.Redacted+" z" || passedOn != 1 {
				t.Fatalf("%s around %s %q, cut at %d: %q, passed on %d times", tc.streamed, tc.between, tc.text, cut, got, passedOn)
			}
		}
	}
}

// A thought without text reports a state. The state reaches a consumer once and
// as it was, and neither it nor its order lets a value through.
func TestAReasoningStateDoesNotReleaseAValue(t *testing.T) {
	for _, state := range []ReasoningState{ReasoningStarted, ReasoningOmitted, ReasoningRedacted} {
		for _, streamed := range []Kind{KindText, KindReasoning} {
			for cut := 1; cut < len(streamKey); cut++ {
				events := []Event{
					{Kind: streamed, Text: "k " + streamKey[:cut]}, {Kind: KindReasoning, ReasoningState: state},
					{Kind: streamed, Text: streamKey[cut:] + " z"}, {Kind: KindTurnEnd},
				}
				want := "k " + credentials.Redacted + " z"
				if got := emitAll(watching(t, streamKey), false, events...); got != want+"\n" {
					t.Fatalf("line: %s around %s, cut at %d: %q", streamed, state, cut, got)
				}
				out := bytes.NewBufferString(emitAll(watching(t, streamKey), true, events...))
				states := strings.Count(out.String(), `"reasoning_state":"`+string(state)+`"`)
				if got := joinJSON(out, streamed, ""); got != want || states != 1 {
					t.Fatalf("json: %s around %s, cut at %d: %q with the state %d times", streamed, state, cut, got, states)
				}
			}
		}
	}
}

// emitAll sends events through a face and returns what it wrote.
func emitAll(s *credentials.Scrubber, asJSON bool, events ...Event) string {
	var out bytes.Buffer
	if asJSON {
		sink := NewJSONSink(&out, s)
		for _, e := range events {
			sink.Emit(e)
		}
		return out.String()
	}
	r := NewRenderer(&out, s)
	r.SetPalette(PlainPalette())
	for _, e := range events {
		r.Emit(e)
	}
	return out.String()
}

func text(agent, s string) Event { return Event{Kind: KindText, Agent: agent, Text: s} }

// A reader of the terminal does not see these characters, so the value reads as
// whole; the seam is put at every place, on either side of them included.
func TestAStreamedCredentialWithUnseenCharactersIsNotPrinted(t *testing.T) {
	for _, whole := range []string{
		"a sk-made-\rup-0123456789 b",
		"a sk-made-\u200d\ufe0fup-0123456789 b",
		"a s\rk-made-\r\rup-012345678\r9 b",
		"a s\u200dk-made-\r\u200dup-012345678\r9 b",
	} {
		for cut := range whole {
			got := emitAll(watching(t, streamKey), false, text("", whole[:cut]), text("", whole[cut:]), Event{Kind: KindTurnEnd})
			if strings.Contains(got, streamKey) || got != "a "+credentials.Redacted+" b\n" {
				t.Errorf("%q cut at %d: got %q", whole, cut, got)
			}
		}
	}
}

// Prose is written as it arrives: only an end that a watched value starts with
// waits, and the next piece releases it.
func TestOrdinaryTextIsNotDelayed(t *testing.T) {
	var out bytes.Buffer
	r := NewRenderer(&out, watching(t, streamKey))
	sent := ""
	for _, step := range []struct{ piece, waiting string }{
		{"Hello, ", ""}, {"thi", ""}, {"s", "s"}, {" is", "s"}, {"k-ma", "sk-ma"}, {"sk", "sk"},
		{"y\n", ""}, {"❤", ""}, {"\r", ""}, {" world.", ""},
	} {
		r.Emit(text("", step.piece))
		sent += strings.ReplaceAll(step.piece, "\r", "")
		if got, want := out.String(), strings.TrimSuffix(sent, step.waiting); got != want {
			t.Fatalf("after %q: wrote %q, want %q", step.piece, got, want)
		}
	}
}

// What waited comes out before the next event of another kind, and at a flush.
func TestTextThatWaitedKeepsItsPlace(t *testing.T) {
	s := watching(t, streamKey)
	for _, next := range []Kind{KindReasoning, KindToolStart, KindToolResult, KindError, KindNotice, KindApproval, KindUsage, KindTurnEnd} {
		got := emitAll(s, false, text("", "ends sk-made"), Event{Kind: next, Tool: "zz", Text: "zz"})
		if !strings.HasPrefix(got, "ends sk-made\n") {
			t.Errorf("%s: %q", next, got)
		}
		e := Event{Kind: next}
		if next == KindReasoning {
			e.Text = "zz" // One without text ends nothing; see below.
		}
		lines := strings.Split(strings.TrimSpace(emitAll(s, true, text("", "ends sk-made"), e)), "\n")
		var kinds, joined string
		for _, line := range lines {
			var e Event
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatal(err)
			}
			if e.Kind == KindText && e.Text == "" || e.At.IsZero() {
				t.Errorf("%s: line %s", next, line)
			}
			kinds += string(e.Kind) + " "
			if e.Kind == KindText {
				joined += e.Text
			}
		}
		if joined != "ends sk-made" || !strings.HasSuffix(kinds, " "+string(next)+" ") || strings.Count(kinds, string(next)) != 1 {
			t.Errorf("%s: %q from %s", next, joined, kinds)
		}
	}
	// An event the terminal has no line for leaves the text on either side joined.
	for _, kind := range []Kind{KindStatus, KindStepUsage, KindDiagnostic} {
		got := emitAll(s, false, text("", "a "+streamKey[:9]), Event{Kind: kind, Text: "zz"}, text("", streamKey[9:]+"."))
		if got != "a "+credentials.Redacted+"." {
			t.Errorf("%s between: %q", kind, got)
		}
	}
	var line, lines bytes.Buffer
	r, j := NewRenderer(&line, s), NewJSONSink(&lines, s)
	for _, sink := range []interface {
		Sink
		Flush()
	}{r, j} {
		sink.Emit(text("", "ends sk"))
		sink.Flush()
		sink.Flush()
	}
	if line.String() != "ends sk" || joinJSON(&lines, KindText, "") != "ends sk" {
		t.Errorf("flushed %q and %q", line.String(), lines.String())
	}
}

// Two agents stream at once. Neither's text finishes or interrupts the other's.
func TestAgentsStreamsAreNotMixed(t *testing.T) {
	s := watching(t, streamKey)
	a, b := "one "+streamKey+" x", "two "+streamKey+" y"
	for size := 1; size < len(a); size++ {
		var events []Event
		pb := inPieces(b, size)
		for i, p := range inPieces(a, size) {
			events = append(events, text("", p), text("kid", pb[i]), Event{Kind: KindNotice, Agent: "other", Text: "n"})
		}
		out := bytes.NewBufferString(emitAll(s, true, append(events, Event{Kind: KindTurnEnd})...))
		copied := *out
		if got := joinJSON(out, KindText, ""); got != "one "+credentials.Redacted+" x" {
			t.Errorf("pieces of %d: parent %q", size, got)
		}
		if got := joinJSON(&copied, KindText, "kid"); got != "two "+credentials.Redacted+" y" {
			t.Errorf("pieces of %d: child %q", size, got)
		}
	}
	// The start of a value from one agent and its end from another is neither's.
	got := emitAll(s, false, text("", "sk-made"), text("kid", "-up-0123456789"), Event{Kind: KindTurnEnd})
	if strings.Contains(got, credentials.Redacted) || !strings.Contains(got, "[kid] -up-0123456789") || !strings.Contains(got, "sk-made\n") {
		t.Errorf("mixed: %q", got)
	}
	// A child's piece that is kept whole leaves no label with nothing after it.
	if got := emitAll(s, false, text("kid", "sk-m"), text("kid", "all")); got != "[kid] sk-mall" {
		t.Errorf("label: %q", got)
	}
}

// A scrubber that could not take a value withholds every piece, as before, and
// keeps none back.
func TestAnUnarmedScrubberStillWithholdsStreamedText(t *testing.T) {
	secret := credentials.NewSecret(streamKey, "TEST_KEY")
	// The secret can no longer be opened. This wipes every guarded buffer in the
	// process, so it holds only while no test of this package runs in parallel.
	memguard.Purge()
	s := credentials.NewScrubber()
	s.Watch(secret)
	for _, asJSON := range []bool{false, true} {
		got := emitAll(s, asJSON, text("", "s"), text("", streamKey[:9]), text("", streamKey[9:]))
		pieces := strings.Count(got, credentials.Withheld)
		if asJSON {
			pieces = strings.Count(got, `"text":"`+credentials.Withheld)
		}
		if pieces != 3 || strings.Contains(got, "sk-made") {
			t.Errorf("json %v: %q", asJSON, got)
		}
	}
}

// Characters that draw nothing are looked past only so far: a run of them after
// the first letter of a value does not keep the reply back for good.
func TestARunOfUnseenCharactersIsNotKeptForever(t *testing.T) {
	for _, unseen := range []string{"\r", "\ufe0f"} {
		var out bytes.Buffer
		r := NewRenderer(&out, watching(t, streamKey))
		r.Emit(text("", "s"))
		for range 2 * unseenMax / len(unseen) {
			r.Emit(text("", unseen))
		}
		if !strings.HasPrefix(out.String(), "s") {
			t.Errorf("%q: nothing written after %d bytes", unseen, 2*unseenMax)
		}
	}
}
