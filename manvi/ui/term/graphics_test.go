package term

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestDetectGraphicsEnv(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want render.GraphicsProtocol
	}{
		{
			name: "kitty window id",
			env:  map[string]string{"KITTY_WINDOW_ID": "1", "TERM": "xterm-256color"},
			want: render.GraphicsKitty,
		},
		{
			name: "xterm-kitty",
			env:  map[string]string{"TERM": "xterm-kitty"},
			want: render.GraphicsKitty,
		},
		{
			name: "ghostty",
			env:  map[string]string{"TERM_PROGRAM": "ghostty"},
			want: render.GraphicsKitty,
		},
		{
			name: "wezterm",
			env:  map[string]string{"TERM_PROGRAM": "WezTerm"},
			want: render.GraphicsKitty,
		},
		{
			name: "iterm2",
			env:  map[string]string{"TERM_PROGRAM": "iTerm.app"},
			want: render.GraphicsITerm2,
		},
		{
			name: "tmux blocks native graphics by default",
			env:  map[string]string{"TMUX": "/tmp/tmux-1000/default,123,0", "KITTY_WINDOW_ID": "1"},
			want: render.GraphicsNone,
		},
		{
			name: "tmux allows native graphics with passthrough",
			env:  map[string]string{"TMUX": "/tmp/tmux-1000/default,123,0", "KITTY_WINDOW_ID": "1", "MANVI_GRAPHICS_PASSTHROUGH": "1"},
			want: render.GraphicsKitty,
		},
		{
			name: "NO_COLOR disables native graphics",
			env:  map[string]string{"NO_COLOR": "1", "KITTY_WINDOW_ID": "1"},
			want: render.GraphicsNone,
		},
		{
			name: "plain ansi terminal falls back to none",
			env:  map[string]string{"TERM": "xterm-256color"},
			want: render.GraphicsNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectGraphicsEnv(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("detectGraphicsEnv() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLeaveTTYClearsKittyGraphics(t *testing.T) {
	var out bytes.Buffer
	// nil saved state makes setState a no-op or error on invalid fd, while out
	// still receives the exact teardown escape sequence.
	_ = leaveTTY(&out, 0, ttyModeSnapshot{kittyGraphics: true, kitty: true}, "")
	got := out.String()
	if !strings.Contains(got, render.KittyClearAll) {
		t.Fatalf("leaveTTY did not emit KittyClearAll: %q", got)
	}
	if !strings.Contains(got, "\x1b[0m\x1b[?25h\x1b[?1049l") {
		t.Fatalf("leaveTTY missing SGR/cursor/alt-screen reset: %q", got)
	}
}
