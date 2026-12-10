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

func TestParseOSC11ReplyAndCOLORFGBG(t *testing.T) {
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
			light, lok := IsLightColor(got)
			if !lok || light != tc.light {
				t.Fatalf("IsLightColor(%+v) = (%v, %v), want (%v, true)", got, light, lok, tc.light)
			}
		})
	}

	fgbgCases := []struct {
		env   string
		light bool
		ok    bool
	}{
		{"0;15", true, true},
		{"0;default;15", true, true},
		{"0;7", true, true},
		{"15;0", false, true},
		{"7;8", false, true},
		{"15;default", false, false},
		{"", false, false},
	}
	for _, tc := range fgbgCases {
		light, ok := parseCOLORFGBG(tc.env)
		if light != tc.light || ok != tc.ok {
			t.Fatalf("parseCOLORFGBG(%q) = (%v, %v), want (%v, %v)", tc.env, light, ok, tc.light, tc.ok)
		}
	}
}

func TestOSC11ProbeDetectsLightAndDarkPTY(t *testing.T) {
	cases := []struct {
		name      string
		reply     string
		wantColor render.Color
		wantLight bool
	}{
		{"light white BEL", "\x1b]11;rgb:ffff/ffff/ffff\x07", render.RGB(255, 255, 255), true},
		{"dark github ST", "\x1b]11;rgb:0d0d/1111/1717\x1b\\", render.RGB(0x0d, 0x11, 0x17), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("COLORTERM", "truecolor")
			t.Setenv("COLORFGBG", "")
			t.Setenv("MANVI_TUI_THEME", "")
			if err := os.Unsetenv("NO_COLOR"); err != nil {
				t.Fatal(err)
			}

			master, slave := openPTY(t)

			// Emulate a terminal answering the OSC 11 query as soon as it sees it.
			done := make(chan struct{})
			go func() {
				defer close(done)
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

			bg, ok := tr.Background()
			if !ok || bg != tc.wantColor {
				t.Fatalf("Background() = (%+v, %v), want (%+v, true)", bg, ok, tc.wantColor)
			}
			light, known := tr.LightBackground()
			if !known || light != tc.wantLight {
				t.Fatalf("LightBackground() = (%v, %v), want (%v, true)", light, known, tc.wantLight)
			}
		})
	}
}

func TestOSC11ProbeTimeoutFallsBackToCOLORFGBGAndDrainsLateReply(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("COLORFGBG", "0;15")
	t.Setenv("MANVI_TUI_THEME", "")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}

	origTimeout := probeTimeout
	probeTimeout = 30 * time.Millisecond
	t.Cleanup(func() { probeTimeout = origTimeout })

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
		t.Fatalf("Start blocked for %v on silent PTY, expected bounded timeout", elapsed)
	}
	if bg, ok := tr.Background(); ok {
		t.Fatalf("expected no measured Background on silent PTY, got %+v", bg)
	}
	light, known := tr.LightBackground()
	if !known || !light {
		t.Fatalf("expected COLORFGBG=0;15 fallback to light=true, got (%v, %v)", light, known)
	}

	// Now simulate a late OSC 11 reply followed by a real keystroke 'x'.
	// input.Reader must drain the late OSC 11 reply and deliver only 'x'.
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
			t.Fatalf("expected only key 'x' after late OSC 11 reply, got %#v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for keystroke after late OSC 11 reply")
	}
}

func TestOSC11ProbeSkippedWhenNoColorOrThemeExplicit(t *testing.T) {
	cases := []struct {
		name  string
		noCol bool
		theme string
	}{
		{"NO_COLOR set", true, ""},
		{"MANVI_TUI_THEME explicit", false, "dark"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("COLORTERM", "truecolor")
			t.Setenv("MANVI_TUI_THEME", tc.theme)
			if tc.noCol {
				t.Setenv("NO_COLOR", "1")
			} else if err := os.Unsetenv("NO_COLOR"); err != nil {
				t.Fatal(err)
			}

			master, slave := openPTY(t)
			written := make(chan []byte, 32)
			go func() {
				buf := make([]byte, 512)
				for {
					n, err := master.Read(buf)
					if n > 0 {
						cp := make([]byte, n)
						copy(cp, buf[:n])
						written <- cp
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
			all := collect(t, written)
			if contains(all, osc11Query) {
				t.Fatalf("expected OSC 11 query to be skipped for %s, but it was written", tc.name)
			}
		})
	}
}
