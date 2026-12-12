//go:build unix

package term

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// probeEnv puts the environment in the state where a probe is allowed: a
// colour terminal, no named theme, no COLORFGBG, colour not disabled.
func probeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("COLORFGBG", "")
	t.Setenv("MANVI_TUI_THEME", "")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}
}

func TestParseOSC11Reply(t *testing.T) {
	cases := []struct {
		name  string
		raw   string
		want  render.Color
		ok    bool
		light bool
	}{
		{"white BEL 16-bit", "\x1b]11;rgb:ffff/ffff/ffff\x07", render.RGB(255, 255, 255), true, true},
		{"dark ST 16-bit", "\x1b]11;rgb:0d0d/1111/1717\x1b\\", render.RGB(0x0d, 0x11, 0x17), true, false},
		{"solarized light 8-bit", "\x1b]11;rgb:fd/f6/e3\x07", render.RGB(0xfd, 0xf6, 0xe3), true, true},
		{"4-bit channels", "\x1b]11;rgb:f/f/f\x07", render.RGB(0xff, 0xff, 0xff), true, true},
		{"12-bit channels", "\x1b]11;rgb:fff/fff/fff\x07", render.RGB(0xff, 0xff, 0xff), true, true},
		{"rgba accepted", "\x1b]11;rgba:ffff/ffff/ffff/ffff\x07", render.RGB(0xff, 0xff, 0xff), true, true},
		{"unterminated", "\x1b]11;rgb:ffff/ffff/ffff", render.Default, false, false},
		{"malformed", "\x1b]11;notacolor\x07", render.Default, false, false},
		{"too many channels", "\x1b]11;rgb:1/2/3/4/5\x07", render.Default, false, false},
		{"five hex digits", "\x1b]11;rgb:fffff/ffff/ffff\x07", render.Default, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseOSC11Reply([]byte(tc.raw))
			if ok != tc.ok {
				t.Fatalf("parseOSC11Reply(%q) ok=%v, want %v", tc.raw, ok, tc.ok)
			}
			if !ok {
				return
			}
			if got != tc.want {
				t.Fatalf("parseOSC11Reply(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
			if light, lok := isLightColor(got); !lok || light != tc.light {
				t.Fatalf("isLightColor(%+v) = (%v, %v), want (%v, true)", got, light, lok, tc.light)
			}
		})
	}
}

func TestOSC11ProbeDetectsLightAndDarkPTY(t *testing.T) {
	cases := []struct {
		name      string
		reply     string
		wantLight bool
	}{
		{"light white BEL", "\x1b]11;rgb:ffff/ffff/ffff\x07", true},
		{"dark github ST", "\x1b]11;rgb:0d0d/1111/1717\x1b\\", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probeEnv(t)
			master, slave := openPTY(t)

			// Emulate a terminal that answers the query as soon as it sees it.
			go func() {
				var seen []byte
				buf := make([]byte, 512)
				replied := false
				for {
					n, err := master.Read(buf)
					if n > 0 {
						seen = append(seen, buf[:n]...)
						if !replied && bytes.Contains(seen, []byte(osc11Query)) {
							replied = true
							_, _ = io.WriteString(master, tc.reply)
						}
					}
					if err != nil {
						return
					}
				}
			}()

			tr := New(slave, slave)
			if err := tr.Start(Options{AltScreen: true}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = tr.Stop() }()

			light, known := tr.MeasuredLightBackground()
			if !known || light != tc.wantLight {
				t.Fatalf("MeasuredLightBackground() = (%v, %v), want (%v, true)", light, known, tc.wantLight)
			}
		})
	}
}

func TestOSC11ProbeTimesOutAndLateReplyIsDrained(t *testing.T) {
	probeEnv(t)
	orig := probeTimeout
	probeTimeout = 30 * time.Millisecond
	t.Cleanup(func() { probeTimeout = orig })

	master, slave := openPTY(t)
	go func() {
		buf := make([]byte, 512)
		for {
			if _, err := master.Read(buf); err != nil {
				return
			}
		}
	}()

	tr := New(slave, slave)
	start := time.Now()
	if err := tr.Start(Options{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	elapsed := time.Since(start)
	defer func() { _ = tr.Stop() }()

	if elapsed > 500*time.Millisecond {
		t.Fatalf("Start blocked for %v on a terminal that never answers, want a bounded wait", elapsed)
	}
	if light, known := tr.MeasuredLightBackground(); known {
		t.Fatalf("silent terminal produced a measured polarity (light=%v)", light)
	}

	// The reply arrives after the deadline, followed by a real keystroke. The
	// reader must deliver the keystroke and nothing of the reply.
	reader := input.NewReader(slave)
	reader.SetEscapeDelay(15 * time.Millisecond)
	go reader.Run()
	defer reader.Close()

	if _, err := io.WriteString(master, "\x1b]11;rgb:ffff/ffff/ffff\x07x"); err != nil {
		t.Fatalf("writing late reply: %v", err)
	}
	select {
	case ev := <-reader.Events():
		k, ok := ev.(input.Key)
		if !ok || k.Type != input.KeyRunes || string(k.Runes) != "x" {
			t.Fatalf("expected only key 'x' after a late OSC 11 reply, got %#v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the keystroke after a late OSC 11 reply")
	}
}

func TestOSC11ProbeSkippedWhenAnotherSourceAnswers(t *testing.T) {
	cases := []struct{ name, key, val string }{
		{"NO_COLOR set", "NO_COLOR", "1"},
		{"MANVI_TUI_THEME explicit", "MANVI_TUI_THEME", "dark"},
		{"COLORFGBG set", "COLORFGBG", "0;15"},
		{"TERM dumb", "TERM", "dumb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probeEnv(t)
			t.Setenv(tc.key, tc.val)

			master, slave := openPTY(t)
			written := make(chan []byte, 32)
			go func() {
				buf := make([]byte, 512)
				for {
					n, err := master.Read(buf)
					if n > 0 {
						written <- append([]byte(nil), buf[:n]...)
					}
					if err != nil {
						close(written)
						return
					}
				}
			}()

			tr := New(slave, slave)
			if err := tr.Start(Options{}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := tr.Stop(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if contains(collect(t, written), osc11Query) {
				t.Fatalf("OSC 11 query was written although %s", tc.name)
			}
		})
	}
}
