package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func watching(t *testing.T, values ...string) *credentials.Scrubber {
	t.Helper()
	s := credentials.NewScrubber()
	for _, v := range values {
		s.Watch(credentials.NewSecret(v, "TEST_KEY"))
	}
	t.Cleanup(s.Close)
	return s
}

func TestCleanText(t *testing.T) {
	const key, mark = "sk-ant-0123456789", credentials.Redacted
	s := watching(t, key)
	for in, want := range map[string]string{
		"":                                     "",
		"plain":                                "plain",
		"a " + key + " b":                      "a " + mark + " b",
		"sk-ant-\r0123456789":                  mark,
		"s\u200dk-ant\ufe0f\u034f-0123456789!": mark + "!",
		"sk-ant-\x1b0123456789":                `sk-ant-\e0123456789`,
		mark + key + mark:                      mark + mark + mark,
		"a\u200db ❤\ufe0f":                     "a\u200db ❤\ufe0f",
		"a\u200db " + key:                      "a\u200db " + mark,
		"\ufe0f" + "sk-ant-\ufe0f0123456789" + "\ufe0f": "\ufe0f" + mark + "\ufe0f",
		"\xff\u200dx sk-ant-\u200d0123456789 \xe7":      "\ufffd\u200dx " + mark + " \ufffd",
	} {
		if got := CleanText(s, in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
		if again := CleanText(s, CleanText(s, in)); again != CleanText(s, in) {
			t.Errorf("%q: cleaning twice gave %q", in, again)
		}
	}
	if got := CleanText(nil, "a\x1b"); got != `a\e` {
		t.Errorf("without a scrubber: %q", got)
	}
	own := watching(t, "redacted", "a longer redacted value")
	text := "redacted, [redacted] and a longer redacted value"
	once := CleanText(own, text)
	if got := CleanText(own, once); got != once || strings.Contains(strings.ReplaceAll(once, mark, ""), "redacted") {
		t.Errorf("a key that is part of the mark: %q then %q", once, got)
	}
}

func TestScrubReach(t *testing.T) {
	for _, tc := range []struct {
		text    string
		n, want int
	}{{"", 5, 0}, {"abc", 5, 0}, {"abcdef", 2, 4}, {"abc\u200d\ufe0fdef", 4, 2}, {"abc", 0, 3}} {
		if got := ScrubReach(tc.text, tc.n); got != tc.want {
			t.Errorf("%q, %d: %d, want %d", tc.text, tc.n, got, tc.want)
		}
	}
	if got := ScrubReach(strings.Repeat("\ufe0f", 1<<20), 20); got < 1<<20 {
		t.Errorf("looked back to %d", got)
	}
}

// The line renderer has the same order, so the same carriage return got by it.
func TestTheLineRendererScrubsAfterItSanitizes(t *testing.T) {
	const key = "sk-ant-0123456789"
	var out bytes.Buffer
	r := NewRenderer(&out, watching(t, key))
	for _, kind := range []Kind{KindNotice, KindError, KindText, KindTurnStart} {
		r.Emit(Event{Kind: kind, Text: "it is sk-ant-\r0123456789"})
	}
	if strings.Contains(out.String(), key) || !strings.Contains(out.String(), credentials.Redacted) {
		t.Errorf("printed %q", out.String())
	}
}
