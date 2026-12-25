package tui

import (
	"context"
	"encoding/json/v2"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// scrubbedRunner is the production path into the app, watching secret.
func scrubbedRunner(t *testing.T, secret string) *Runner {
	t.Helper()
	scrubber := credentials.NewScrubber()
	scrubber.Watch(credentials.NewSecret(secret, "TEST_KEY"))
	t.Cleanup(scrubber.Close)
	host := &stubHost{}
	r := &Runner{
		cfg: Config{Host: host, Scrubber: scrubber}, app: NewApp(unicodeTheme(), host),
		actions: make(chan Action, 64), sessions: map[string]*sessionCoordinator{}, done: make(chan struct{}),
	}
	r.apply(context.Background(), ActionResize{W: 100, H: 30})
	r.app.AddSession("S1", "session one")
	return r
}

func (r *Runner) testText(kind ui.Kind, text string) {
	r.apply(context.Background(), ActionEvent{SessionID: "S1", Event: ui.Event{Kind: kind, Text: text}})
}

// transcript is every row of the session's entries, with rows joined so that a
// value broken across two of them is still found.
func (r *Runner) transcript(width int) string {
	var b strings.Builder
	for _, e := range r.app.Current().Scroll.entries {
		for _, l := range e.Lines(r.app.Theme, width) {
			b.WriteString(strings.TrimSpace(l.Text()))
		}
	}
	return b.String()
}

// Markup is dropped and characters are decoded after the text was scrubbed, so
// what is drawn can spell a credential that the text did not hold.
func TestDrawnTextIsScrubbed(t *testing.T) {
	const secret = "sk-ant-Ab_c!d@e&f~g~h1234567"
	const plain = "sk-ant-Ab"
	rest := strings.TrimPrefix(secret, plain)
	htmlRest := strings.NewReplacer("!", "&#33;", "@", "&commat;", "&", "&amp;").Replace(rest)
	for name, src := range map[string]string{
		"bold inside":        "key sk-**ant**-Ab" + rest + " end",
		"italic inside":      "key *sk-ant*-Ab" + rest + " end",
		"code inside":        "key sk-`ant`-Ab" + rest + " end",
		"code entity":        "<code>" + plain + htmlRest + "</code>",
		"entities":           "key " + plain + htmlRest + " end",
		"escapes":            "key " + plain + strings.ReplaceAll(rest, "~", `\~`) + " end",
		"tag":                "key sk-<b>ant</b>-Ab" + rest,
		"link label":         "[sk-**ant**-Ab" + rest + "](https://x.y)",
		"link then text":     "[sk-ant](https://x.y)-Ab" + rest,
		"heading":            "# sk-**ant**-Ab" + rest,
		"bullet":             "- sk-**ant**-Ab" + rest,
		"task":               "- [ ] sk-**ant**-Ab" + rest,
		"quote":              "> > sk-**ant**-Ab" + rest,
		"table":              "| a | b |\n|---|---|\n| sk-**ant**-Ab" + rest + " | y |",
		"narrow table":       "| a | b | c | d |\n|---|---|---|---|\n| sk-**ant**-Ab" + rest + " | y | y | y |",
		"lone table row":     "| sk-**ant**-Ab" + rest + " | y |",
		"summary":            "<details>\n<summary>sk-**ant**-Ab" + rest + "</summary>\n</details>",
		"break":              "x<br>sk-**ant**-Ab" + rest,
		"far into a line":    strings.Repeat("words before it ", 60) + "sk-**ant**-Ab" + rest + strings.Repeat(" words after", 60),
		"in a line of words": strings.Repeat("**bold** words ", 40) + "sk-**ant**-Ab" + rest,
	} {
		t.Run(name, func(t *testing.T) {
			// The case has to spell the secret, or it proves nothing.
			var all strings.Builder
			for _, l := range renderMarkdown(src, unicodeTheme(), 60, false) {
				all.WriteString(strings.TrimSpace(strings.Trim(l.Text(), "│ ")))
			}
			if !strings.Contains(all.String(), secret) {
				t.Fatalf("unscrubbed, this draws %q", all.String())
			}
			for _, step := range []int{len(src), 7, 1} {
				for _, width := range []int{34, 63} {
					r := scrubbedRunner(t, secret)
					for pos := 0; pos < len(src); pos += step {
						r.testText(ui.KindText, src[pos:min(pos+step, len(src))])
						if got := strings.ReplaceAll(r.transcript(width), "│", ""); strings.Contains(got, secret) {
							t.Fatalf("in pieces of %d, width %d, drew the credential: %q", step, width, got)
						}
					}
					if got := r.transcript(width); !strings.Contains(got, "redacted") {
						t.Errorf("in pieces of %d, width %d, nothing marks the cut: %q", step, width, got)
					}
				}
			}
		})
	}
}

func TestDrawnMathIsScrubbed(t *testing.T) {
	const secret = "abcdefgh123"
	for _, src := range []string{`\[{abcd}{efgh}123 + x^2\]`, `$x+{abcd}{efgh}123$`, "```math\n{abcd}{efgh}123 = \\frac{1}{2}\n```"} {
		if got := mathRows(src, unicodeTheme(), 60); !strings.Contains(got, secret) {
			t.Fatalf("unscrubbed, %q draws %q", src, got)
		}
		r := scrubbedRunner(t, secret)
		r.testText(ui.KindText, src)
		if got := r.transcript(60); strings.Contains(got, secret) || !strings.Contains(got, "redacted") {
			t.Errorf("%q drew %q", src, got)
		}
	}
}

// Each piece of a stream is scrubbed as it arrives, and a credential cut between
// two pieces is in neither. The entry has to be scrubbed as it grows: its rows,
// the text a copy or a search reads, and the bytes counted against the bound.
func TestACredentialCutBetweenDeltasIsScrubbed(t *testing.T) {
	const secret = "sk-ant-0123456789abcdef"
	for _, kind := range []ui.Kind{ui.KindText, ui.KindReasoning} {
		for step := 1; step < len(secret); step++ {
			r := scrubbedRunner(t, secret)
			src := "first line\nthe key is " + secret + " and again " + secret + ".\nlast"
			for pos := 0; pos < len(src); pos += step {
				r.testText(kind, src[pos:min(pos+step, len(src))])
			}
			s := r.app.Current().Scroll
			e := s.entries[len(s.entries)-1]
			if want := strings.ReplaceAll(src, secret, credentials.Redacted); e.text() != want {
				t.Fatalf("%s in pieces of %d holds %q", kind, step, e.text())
			}
			held := 0
			for _, e := range s.entries {
				held += entryBytes(e)
			}
			if s.bytes != held {
				t.Errorf("%s in pieces of %d: counts %d bytes, holds %d", kind, step, s.bytes, held)
			}
		}
	}
}

// Neither clearing the transcript, a theme change nor a second session may
// leave a transcript that draws without the scrubber.
func TestEveryTranscriptKeepsTheScrubber(t *testing.T) {
	const secret = "sk-ant-0123456789abcdef"
	const src = "key sk-**ant**-0123456789abcdef"
	r := scrubbedRunner(t, secret)
	check := func(when string) {
		t.Helper()
		r.testText(ui.KindTurnStart, "go")
		r.testText(ui.KindText, src)
		if got := r.transcript(60); strings.Contains(got, secret) || !strings.Contains(got, "redacted") {
			t.Errorf("%s drew %q", when, got)
		}
	}
	check("a new session")
	r.app.Theme = Light()
	check("another theme")
	r.app.runCommand("clear", "")
	if n := len(r.app.Current().Scroll.entries); n != 0 {
		t.Fatalf("/clear left %d entries", n)
	}
	check("a cleared session")
	early := NewApp(unicodeTheme(), &stubHost{})
	early.AddSession("S1", "before the runner")
	r.app = early
	check("a session older than the runner's first action")
}

// Scrubbing the drawn text must not cost the stream cache its parity: the rows
// kept from earlier frames hold the first half of what a later one completes.
func TestScrubbedRepliesStreamAsTheyRender(t *testing.T) {
	const secret = "sk-ant-0123"
	scrubber := credentials.NewScrubber()
	scrubber.Watch(credentials.NewSecret(secret, "TEST_KEY"))
	defer scrubber.Close()
	pieces := []string{"sk", "-", "ant", "-0123", "01", "23", "**", "`", "_", " ", "words ", "$x$", "&#33;", "sk-ant-", "sk-**ant**-0123", "sk-ant-**0123**", "\n", "a<br>b", `\*`}
	hits := 0
	for seed := range 3000 {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(int64(seed)))
		width := 9 + rng.Intn(20)
		e := &Entry{Event: ui.Event{Kind: ui.KindText}, secrets: scrubber}
		e.Body.WriteString([]string{"", "  ", "It:\n\n    "}[seed%3] + "a paragraph that settles ")
		for range 50 {
			e.Body.WriteString(pieces[rng.Intn(len(pieces))])
			e.Invalidate()
			got, want := e.Lines(unicodeTheme(), width), wholeLines(e, unicodeTheme(), width)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d width %d: %q\n got:\n%s\nwant:\n%s", seed, width, e.text(), lineText(got), lineText(want))
			}
			if strings.Contains(lineText(got), secret) {
				t.Fatalf("seed %d width %d: %q drew the credential", seed, width, e.text())
			}
		}
		if strings.Contains(lineText(e.Lines(unicodeTheme(), 4000)), "redacted") {
			hits++
		}
	}
	if hits < 100 {
		t.Errorf("only %d replies held the credential", hits)
	}
}

// Cleaning an event drops carriage returns and leaves joiners, so a credential
// with either inside it was not its own bytes when the scrubber looked, and read
// as whole on screen or in a copy.
func TestACredentialBrokenByUnseenCharactersIsScrubbed(t *testing.T) {
	const secret = "sk-ant-0123456789abcdef"
	for name, gap := range map[string]string{
		"carriage return": "\r", "joiner": "\u200d", "non-joiner": "\u200c", "variation selector": "\ufe0f", "grapheme joiner": "\u034f",
		"supplementary selector": "\U000e0100", "several": "\ufe0f\u034f\r\ufe0f",
	} {
		for at := 1; at < len(secret); at += 3 {
			broken := secret[:at] + gap + secret[at:]
			r := scrubbedRunner(t, secret)
			send := func(ev ui.Event) { r.apply(context.Background(), ActionEvent{SessionID: "S1", Event: ev}) }
			args, err := json.Marshal(map[string]string{"command": "curl " + broken})
			if err != nil {
				t.Fatal(err)
			}
			r.testText(ui.KindText, "the key is "+broken+" and `"+broken+"`\n```sh\n"+broken+"\n```")
			r.testText(ui.KindReasoning, "thinking of "+broken)
			send(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", CallID: "c", Arguments: args})
			send(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", CallID: "c", Text: "out " + broken + "\nmore"})
			send(ui.Event{Kind: ui.KindError, Text: "failed with " + broken})
			r.apply(context.Background(), ActionNotice{SessionID: "S1", Text: "stderr " + broken})
			// The same reply, cut at every byte.
			r.testText(ui.KindTurnStart, "again "+broken)
			for i := range len(broken) {
				r.testText(ui.KindText, broken[i:i+1])
			}
			for _, e := range r.app.Current().Scroll.entries {
				e.Folded = false
				drawn := lineText(e.Lines(r.app.Theme, 200))
				for where, text := range map[string]string{"rows": drawn, "text": e.text(), "arguments": string(e.Event.Arguments), "summary": e.Summary(r.app.Theme, 200).Text()} {
					if strings.Contains(unseen.Replace(text), secret) {
						t.Fatalf("%s at %d: the %s of a %s hold the credential: %q", name, at, where, e.Event.Kind, text)
					}
				}
			}
		}
	}
	// A joiner that builds a character is left where it is.
	r := scrubbedRunner(t, secret)
	const family = "👨\u200d👩\u200d👧 ❤\ufe0f 1\ufe0f\u20e3 می\u200cخواهم " + "sk-\u200dant-0123456789abcdef"
	r.testText(ui.KindText, family)
	if got, want := r.app.Current().Scroll.entries[0].text(), "👨\u200d👩\u200d👧 ❤\ufe0f 1\ufe0f\u20e3 می\u200cخواهم "+credentials.Redacted; got != want {
		t.Errorf("held %q, want %q", got, want)
	}
}

var unseen = strings.NewReplacer("\r", "", "\u200d", "", "\u200c", "", "\ufe0f", "", "\u034f", "", "\U000e0100", "")

// A guard's payload is decoded when it is summarized, after its event was
// scrubbed as text.
func TestADecodedReasonIsScrubbed(t *testing.T) {
	const secret = "sk-ant-0123456789abcdef"
	r := scrubbedRunner(t, secret)
	r.app.Current().Scroll.StackWork = true
	reason := `{"reason":"found sk-\u0061nt-0123456789abcdef \u001b[2J here","operation":"other"}`
	r.apply(context.Background(), ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindPolicy, Rule: "x.y", Severity: "soft", Text: reason}})
	r.apply(context.Background(), ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolStart, Tool: "t", CallID: "c"}})
	r.apply(context.Background(), ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolResult, Tool: "t", CallID: "c", IsError: true, Text: reason}})
	drawn := 0
	for _, e := range r.app.Current().Scroll.entries {
		for _, expanded := range []bool{false, true} {
			e.Folded = !expanded
			got := lineText(e.workLines(r.app.Theme, 200, expanded, workCount{}))
			if strings.Contains(got, secret) || strings.Contains(got, "\x1b") {
				t.Errorf("a %s drew %q", e.Event.Kind, got)
			}
			if strings.Contains(got, credentials.Redacted) {
				drawn++
			}
		}
	}
	if drawn == 0 {
		t.Error("no summary drew the reason")
	}
}

// The mark must not itself be scrubbed, or every piece would wrap the last.
func TestAMarkIsNotScrubbedAgain(t *testing.T) {
	for _, secret := range []string{"redacted", "[redacted", "redacted]", "[redacted]"} {
		r := scrubbedRunner(t, secret)
		for range 400 {
			r.testText(ui.KindText, "a redacted word, [redacted] too. ")
		}
		if n := r.app.Current().Scroll.entries[0].Body.Len(); n > 400*50 {
			t.Errorf("watching %q, 13 KB of reply grew to %d bytes", secret, n)
		}
	}
}

// A live thought is also drawn outside its transcript entry: in the inspector's
// tab and in the strip above the working row.
func TestAThoughtIsScrubbedWhereverItIsDrawn(t *testing.T) {
	const secret = "sk-ant-0123456789"
	for name, src := range map[string]string{
		"open line":     "the key is sk-**ant**-0123456789",
		"finished line": "the key is sk-**ant**-0123456789\nand more",
	} {
		t.Run(name, func(t *testing.T) {
			r := scrubbedRunner(t, secret)
			v := r.app.Current()
			v.Scroll.StackWork = true
			v.Inspector.Open = false
			r.apply(context.Background(), ActionTurnStarted{SessionID: "S1"})
			for _, ev := range []ui.Event{
				{Kind: ui.KindTurnStart, Text: "go"},
				{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file", Detail: "a.go"},
				{Kind: ui.KindToolResult, CallID: "c1", Tool: "read_file", Text: "ok"},
			} {
				r.apply(context.Background(), ActionEvent{SessionID: "S1", Event: ev})
			}
			for i := range len(src) {
				r.testText(ui.KindReasoning, src[i:i+1])
				entries := v.Scroll.Entries()
				var tab strings.Builder
				for _, l := range v.Inspector.cachedThinkLines(entries[len(entries)-1], r.app.Theme, 80) {
					tab.WriteString(l.Text() + "\n")
				}
				strip, _ := v.liveThoughtStrip(r.app.Theme, false, 80, 20)
				for face, got := range map[string]string{"tab": tab.String(), "strip": strip.Text(), "preview": v.liveThoughtPreview(80)} {
					if strings.Contains(got, secret) {
						t.Fatalf("%s after %d bytes: %q", face, i+1, got)
					}
				}
				if i == strings.Index(src, "789")+2 {
					for face, got := range map[string]string{"tab": tab.String(), "strip": strip.Text()} {
						if !strings.Contains(got, credentials.Redacted) {
							t.Errorf("%s does not show the mark: %q", face, got)
						}
					}
				}
			}
		})
	}
}
