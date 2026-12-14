package llm

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSettleCallIsOneRuleForWhatACompleteCallIs(t *testing.T) {
	for _, c := range []struct {
		name string
		e    CallEvidence
		want CallVerdict
		args string
		say  string
	}{
		{"closed object", CallEvidence{ID: "i", Name: "n", Arguments: "{\"a\":1}", Closed: true, Framing: FramingRequired}, CallComplete, "{\"a\":1}", ""},
		{"closed, no bytes, is {}", CallEvidence{ID: "i", Name: "n", Closed: true, Framing: FramingRequired}, CallComplete, "{}", ""},
		{"closed, no bytes, at the limit, is still {}", CallEvidence{ID: "i", Name: "n", Closed: true, Framing: FramingRequired, Stop: StopMaxTokens}, CallComplete, "{}", ""},
		{"unframed wire, no bytes, is {}", CallEvidence{ID: "i", Name: "n", Framing: FramingNone, Stop: StopToolUse}, CallComplete, "{}", ""},
		{"unframed wire, no bytes, content filter", CallEvidence{ID: "i", Name: "n", Framing: FramingNone, Stop: StopOther}, CallUnusable, "", "stop reason"},
		{"unframed wire, no bytes, refusal", CallEvidence{ID: "i", Name: "n", Framing: FramingNone, Stop: StopRefusal}, CallUnusable, "", "stop reason"},
		{"unframed wire, no bytes, no stop reason", CallEvidence{ID: "i", Name: "n", Framing: FramingNone}, CallUnusable, "", "stop reason"},
		{"whole array at the limit is not a cut", CallEvidence{ID: "i", Name: "n", Arguments: "[1]", Closed: true, Stop: StopMaxTokens}, CallUnusable, "", "not a JSON object"},
		{"whole unclosed object at the limit says so", CallEvidence{ID: "i", Name: "n", Arguments: "{}", Framing: FramingRequired, Stop: StopMaxTokens}, CallCutByLimit, "", "before the wire closed"},
		{"unframed wire, no bytes, at the limit, is cut", CallEvidence{ID: "i", Name: "n", Framing: FramingNone, Stop: StopMaxTokens}, CallCutByLimit, "", "output limit after 0 bytes"},
		{"optional framing accepts a whole unclosed object", CallEvidence{ID: "i", Name: "n", Arguments: "{\"a\":1}", Framing: FramingOptional}, CallComplete, "{\"a\":1}", ""},
		{"optional framing, unclosed, no bytes", CallEvidence{ID: "i", Name: "n", Framing: FramingOptional}, CallUnusable, "", "never closed"},
		{"required framing, unclosed whole object", CallEvidence{ID: "i", Name: "n", Arguments: "{}", Framing: FramingRequired}, CallUnusable, "", "never closed"},
		{"required framing, unclosed whole object, at the limit", CallEvidence{ID: "i", Name: "n", Arguments: "{}", Framing: FramingRequired, Stop: StopMaxTokens}, CallCutByLimit, "", "output limit"},
		{"array", CallEvidence{ID: "i", Name: "n", Arguments: "[1]", Closed: true}, CallUnusable, "", "not a JSON object"},
		{"string", CallEvidence{ID: "i", Name: "n", Arguments: "\"x\"", Closed: true}, CallUnusable, "", "not a JSON object"},
		{"cut object", CallEvidence{ID: "i", Name: "n", Arguments: "{\"a\":", Closed: true}, CallUnusable, "", "incomplete arguments"},
		{"cut object at the limit", CallEvidence{ID: "i", Name: "n", Arguments: "{\"a\":", Closed: true, Stop: StopMaxTokens}, CallCutByLimit, "", "output limit"},
		{"no name", CallEvidence{ID: "i", Arguments: "{}", Closed: true}, CallUnusable, "", "no function name"},
		{"blank name at the limit stays unusable", CallEvidence{ID: "i", Name: "  ", Closed: true, Stop: StopMaxTokens}, CallUnusable, "", "no function name"},
		{"no id", CallEvidence{Name: "n", Arguments: "{}", Closed: true}, CallUnusable, "", "no id"},
		{"no id on a wire that answers by name", CallEvidence{Name: "n", Arguments: "{}", Closed: true, IDOptional: true}, CallComplete, "{}", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := SettleCall(c.e)
			if got.Verdict != c.want {
				t.Fatalf("verdict = %d (%s), want %d", got.Verdict, got.Reason, c.want)
			}
			if c.want == CallComplete && string(got.Arguments) != c.args {
				t.Fatalf("arguments = %q, want %q", got.Arguments, c.args)
			}
			if c.want != CallComplete && (len(got.Arguments) != 0 || !strings.Contains(got.Reason, c.say)) {
				t.Fatalf("arguments = %q, reason = %q, want no arguments and a reason containing %q", got.Arguments, got.Reason, c.say)
			}
		})
	}
}

func TestNoteUnknownIsSortedDistinctAndBounded(t *testing.T) {
	var d DecodingReport
	if !d.Clean() {
		t.Fatal("a zero report is not clean")
	}
	d.NoteUnknown("b")
	d.NoteUnknown("a")
	d.NoteUnknown("b")
	if got := strings.Join(d.UnknownKinds, ","); got != "a,b" || d.Clean() {
		t.Fatalf("kinds = %q, clean = %v", got, d.Clean())
	}
	for i := 0; i < 40; i++ {
		d.NoteUnknown(fmt.Sprintf("kind_%02d", i))
	}
	if len(d.UnknownKinds) != maxUnknownKinds || d.UnknownKindsMore != 2+40-maxUnknownKinds {
		t.Fatalf("listed %d and counted %d more; want %d listed and the rest counted", len(d.UnknownKinds), d.UnknownKindsMore, maxUnknownKinds)
	}
	d.NoteUnknown(strings.Repeat("x", 500))
	for _, k := range d.UnknownKinds {
		if len(k) > maxUnknownKindLen {
			t.Fatalf("kind of %d bytes kept", len(k))
		}
	}
}

func TestRefuseDuplicateIDsRefusesBothOrNeither(t *testing.T) {
	done := func() CallSettlement { return CallSettlement{Verdict: CallComplete, Arguments: []byte("{}")} }
	cut := CallSettlement{Verdict: CallCutByLimit, Reason: "cut off by output limit"}
	bad := CallSettlement{Verdict: CallUnusable, Reason: "incomplete arguments"}

	both := []CallSettlement{done(), done(), done()}
	if !RefuseDuplicateIDs([]CallID{"a", "a", "b"}, both) {
		t.Fatal("RefuseDuplicateIDs returned false for colliding CallComplete siblings")
	}
	if both[0].Verdict != CallUnusable || both[1].Verdict != CallUnusable || both[2].Verdict != CallComplete {
		t.Fatalf("verdicts = %+v, want both a refused and b kept", both)
	}
	if both[0].Reportable() || len(both[0].Arguments) != 0 {
		t.Fatalf("a duplicate is a refusal, not a report: %+v", both[0])
	}

	// A whole call sharing an id with a cut or unusable sibling must also be
	// refused, while preserving the sibling's existing verdict and reason.
	mixedCut := []CallSettlement{done(), cut}
	if !RefuseDuplicateIDs([]CallID{"a", "a"}, mixedCut) {
		t.Fatal("RefuseDuplicateIDs returned false for CallComplete sharing id with CallCutByLimit sibling")
	}
	if mixedCut[0].Verdict != CallUnusable || len(mixedCut[0].Arguments) != 0 || !strings.Contains(mixedCut[0].Reason, "shares id") {
		t.Fatalf("whole call sharing id with cut sibling was not refused: %+v", mixedCut[0])
	}
	if mixedCut[1].Verdict != CallCutByLimit || mixedCut[1].Reason != cut.Reason {
		t.Fatalf("cut sibling verdict/reason was overwritten: %+v", mixedCut[1])
	}

	mixedUnusable := []CallSettlement{bad, done()}
	if !RefuseDuplicateIDs([]CallID{"a", "a"}, mixedUnusable) {
		t.Fatal("RefuseDuplicateIDs returned false for CallComplete sharing id with CallUnusable sibling")
	}
	if mixedUnusable[0].Verdict != CallUnusable || mixedUnusable[0].Reason != bad.Reason {
		t.Fatalf("unusable sibling verdict/reason was overwritten: %+v", mixedUnusable[0])
	}
	if mixedUnusable[1].Verdict != CallUnusable || len(mixedUnusable[1].Arguments) != 0 || !strings.Contains(mixedUnusable[1].Reason, "shares id") {
		t.Fatalf("whole call sharing id with unusable sibling was not refused: %+v", mixedUnusable[1])
	}

	// Distinct non-empty ids must not report a refusal.
	distinct := []CallSettlement{done(), done()}
	if RefuseDuplicateIDs([]CallID{"a", "b"}, distinct) {
		t.Fatal("RefuseDuplicateIDs returned true for distinct ids")
	}

	// Blank ids are not duplicates of each other; the wire that tolerates them
	// mints its own.
	blank := []CallSettlement{done(), done()}
	if RefuseDuplicateIDs([]CallID{"", ""}, blank) {
		t.Fatal("RefuseDuplicateIDs returned true for blank ids")
	}
	if blank[0].Verdict != CallComplete || blank[1].Verdict != CallComplete {
		t.Fatalf("blank ids refused: %+v", blank)
	}

	// DecodingReport marks DuplicateIDsRefused as non-clean.
	if (DecodingReport{DuplicateIDsRefused: true}).Clean() {
		t.Fatal("DecodingReport with DuplicateIDsRefused must not be Clean")
	}
}

func TestBoundKindKeepsEmptyDistinctAndNamesDistinctPastTheCut(t *testing.T) {
	if boundKind("") == boundKind("(empty)") {
		t.Fatal("empty name collides with the literal (empty)")
	}
	p := strings.Repeat("p", 80)
	a, b := boundKind(p+"A"), boundKind(p+"B")
	if a == b || len(a) > maxUnknownKindLen || len(b) > maxUnknownKindLen {
		t.Fatalf("a=%q b=%q", a, b)
	}
	if !utf8.ValidString(boundKind(strings.Repeat("€", 100))) || strings.ContainsAny(boundKind("a\x1bb\nc"), "\x1b\n") {
		t.Fatal("not sanitised or cut mid-rune")
	}
}

func TestHitOutputCap(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stop         StopReason
		out, applied int
		want         bool
	}{
		{"wire says max_tokens", StopMaxTokens, 0, 0, true},
		{"normal stop at the bound", StopEndTurn, 100, 100, true},
		{"normal stop above the bound", StopEndTurn, 101, 100, true},
		{"normal stop under the bound", StopEndTurn, 99, 100, false},
		{"no bound known", StopEndTurn, 1 << 20, 0, false},
		{"negative bound", StopEndTurn, 5, -1, false},
	} {
		if got := HitOutputCap(tc.stop, tc.out, tc.applied); got != tc.want {
			t.Errorf("%s: HitOutputCap(%v, %d, %d) = %v, want %v", tc.name, tc.stop, tc.out, tc.applied, got, tc.want)
		}
	}
}
