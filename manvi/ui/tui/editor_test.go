package tui

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

func drainRunnerActions(ctx context.Context, r *Runner) {
	for {
		r.drainLocal(ctx)
		select {
		case act := <-r.actions:
			r.apply(ctx, act)
		default:
			if r.localQueued() == 0 {
				return
			}
		}
	}
}

func makeFakeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, exeFile(name))
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test fixture executable
		t.Fatal(err)
	}
	return p
}

func TestResolveExternalEditor(t *testing.T) {
	trustedDir := t.TempDir()
	trustedNvim := makeFakeExecutable(t, trustedDir, "nvim-test")
	trustedEval, err := filepath.EvalSymlinks(trustedNvim)
	if err != nil {
		t.Fatal(err)
	}

	// Untrusted binary planted inside cwd must never be resolved from PATH.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	plantedDir, err := os.MkdirTemp(cwd, "editor-planted-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(plantedDir) })
	makeFakeExecutable(t, plantedDir, "planted-ed")

	// Symlink in trustedDir pointing into plantedDir must also be rejected after EvalSymlinks.
	if err := os.Symlink(filepath.Join(plantedDir, exeFile("planted-ed")), filepath.Join(trustedDir, exeFile("sym-ed"))); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		env      map[string]string
		wantName string
		wantArgs []string
		wantErr  bool
	}{
		{
			name:     "prefers VISUAL over EDITOR and resolves trusted PATH",
			env:      map[string]string{"VISUAL": "nvim-test -u NONE", "EDITOR": "nano", "PATH": trustedDir},
			wantName: trustedEval,
			wantArgs: []string{"-u", "NONE"},
		},
		{
			name:     "falls back to EDITOR when VISUAL is whitespace",
			env:      map[string]string{"VISUAL": "   \t ", "EDITOR": osAbs("/usr/bin/vi") + " --clean"},
			wantName: osAbs("/usr/bin/vi"),
			wantArgs: []string{"--clean"},
		},
		{
			name:     "accepts absolute path as operator-pinned",
			env:      map[string]string{"EDITOR": osAbs("/opt/custom/editor") + " --wait"},
			wantName: osAbs("/opt/custom/editor"),
			wantArgs: []string{"--wait"},
		},
		{
			name:    "refuses relative editor path",
			env:     map[string]string{"EDITOR": "./planted-ed"},
			wantErr: true,
		},
		{
			name:    "skips relative PATH entry",
			env:     map[string]string{"EDITOR": "planted-ed", "PATH": "."},
			wantErr: true,
		},
		{
			name:    "rejects binary inside cwd even on absolute PATH",
			env:     map[string]string{"EDITOR": "planted-ed", "PATH": plantedDir},
			wantErr: true,
		},
		{
			name:    "rejects symlink pointing inside cwd",
			env:     map[string]string{"EDITOR": "sym-ed", "PATH": trustedDir},
			wantErr: true,
		},
		{
			name:    "missing both VISUAL and EDITOR",
			env:     map[string]string{},
			wantErr: true,
		},
		{
			name:    "whitespace-only both",
			env:     map[string]string{"VISUAL": "  ", "EDITOR": "\t"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := func(k string) string { return tt.env[k] }
			name, args, err := resolveExternalEditor(getenv)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got name=%q args=%v", name, args)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if name != tt.wantName {
				t.Fatalf("name = %q, want %q", name, tt.wantName)
			}
			if !slices.Equal(args, tt.wantArgs) {
				t.Fatalf("args = %v, want %v", args, tt.wantArgs)
			}
		})
	}
}

func TestEditInExternalEditorRoundTripSanitizeAndCleanup(t *testing.T) {
	trustedDir := t.TempDir()
	trustedNvim := makeFakeExecutable(t, trustedDir, "nvim")
	trustedEval, err := filepath.EvalSymlinks(trustedNvim)
	if err != nil {
		t.Fatal(err)
	}

	var seenName string
	var seenArgs []string
	var tmpPath string
	var seenInitial string
	var seenPerm os.FileMode

	getenv := func(k string) string {
		switch k {
		case "VISUAL":
			return "nvim -u NONE --clean"
		case "PATH":
			return trustedDir
		default:
			return ""
		}
	}
	run := func(name string, args ...string) error {
		seenName = name
		seenArgs = append([]string(nil), args...)
		tmpPath = args[len(args)-1]

		info, err := os.Stat(tmpPath)
		if err != nil {
			return err
		}
		seenPerm = info.Mode().Perm()

		raw, err := os.ReadFile(tmpPath) // #nosec G304 -- tmpPath is the temp file the editor stub was handed, under this test's own directory
		if err != nil {
			return err
		}
		seenInitial = string(raw)

		// Include CRLF, C0/C1 controls, DEL, tab, and an intentional blank line + trailing POSIX newline.
		return os.WriteFile(tmpPath, []byte("first\tline\x1b[31m\x07\r\nsecond\u009bline\x7f\n\n"), 0o600)
	}

	got, err := editInExternalEditor("draft text", getenv, run)
	if err != nil {
		t.Fatalf("editInExternalEditor failed: %v", err)
	}
	if seenName != trustedEval {
		t.Fatalf("command name = %q, want %q", seenName, trustedEval)
	}
	if len(seenArgs) != 4 || seenArgs[0] != "-u" || seenArgs[1] != "NONE" || seenArgs[2] != "--clean" {
		t.Fatalf("args = %v, want [-u NONE --clean <tmp>]", seenArgs)
	}
	if !strings.HasPrefix(filepath.Base(tmpPath), "manvi-prompt-") || !strings.HasSuffix(tmpPath, ".md") {
		t.Fatalf("unexpected temp path %q", tmpPath)
	}
	// Windows has no group/other mode bits to read: every writable file
	// reports 0666 there, and the temp file's privacy is the ACL it inherits
	// from the user's own temp directory.
	if runtime.GOOS != "windows" && seenPerm&0o077 != 0 {
		t.Fatalf("temp file permissions %o are accessible to group/other", seenPerm)
	}
	if seenInitial != "draft text" {
		t.Fatalf("temp file initial content = %q, want %q", seenInitial, "draft text")
	}
	// C0/C1/DEL stripped; \t and intentional blank line kept; single trailing \n trimmed.
	if got != "first\tline[31m\nsecondline\n" {
		t.Fatalf("returned text = %q, want %q", got, "first\tline[31m\nsecondline\n")
	}
	if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("temp file %q was not cleaned up (stat err=%v)", tmpPath, statErr)
	}
}

func TestEditInExternalEditorEmptyCancelAndSizeCap(t *testing.T) {
	t.Run("empty file clears draft and removes temp file", func(t *testing.T) {
		var tmpPath string
		got, err := editInExternalEditor(
			"old draft",
			func(k string) string {
				if k == "EDITOR" {
					return osAbs("/usr/bin/nano")
				}
				return ""
			},
			func(_ string, args ...string) error {
				tmpPath = args[len(args)-1]
				return os.WriteFile(tmpPath, []byte("\n"), 0o600)
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Fatalf("got %q, want empty string", got)
		}
		if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("temp file %q survived", tmpPath)
		}
	})

	t.Run("editor error cancels without returning partial content and cleans up temp file", func(t *testing.T) {
		var tmpPath string
		sentinel := errors.New("exit status 1")
		got, err := editInExternalEditor(
			"old draft",
			func(k string) string {
				if k == "EDITOR" {
					return osAbs("/usr/bin/vim")
				}
				return ""
			},
			func(_ string, args ...string) error {
				tmpPath = args[len(args)-1]
				_ = os.WriteFile(tmpPath, []byte("aborted"), 0o600)
				return sentinel
			},
		)
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want wrapped %v", err, sentinel)
		}
		if got != "" {
			t.Fatalf("got %q on cancel, want empty", got)
		}
		if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("temp file %q survived after error", tmpPath)
		}
	})

	t.Run("oversized output is rejected and temp file removed", func(t *testing.T) {
		var tmpPath string
		_, err := editInExternalEditor(
			"",
			func(k string) string {
				if k == "EDITOR" {
					return osAbs("/usr/bin/vi")
				}
				return ""
			},
			func(_ string, args ...string) error {
				tmpPath = args[len(args)-1]
				return os.WriteFile(tmpPath, bytes.Repeat([]byte("a"), maxExternalEditorBytes+1), 0o600)
			},
		)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected size cap error, got %v", err)
		}
		if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("temp file %q survived after size error", tmpPath)
		}
	})

	t.Run("missing runner returns clear error", func(t *testing.T) {
		_, err := editInExternalEditor("hi", func(string) string { return "/usr/bin/vi" }, nil)
		if err == nil {
			t.Fatal("expected error for nil runner")
		}
	})
}

func TestExternalEditorKeybinding(t *testing.T) {
	for _, key := range []string{"alt+e", "f4"} {
		if got := resolve(key, CtxPrompt); got != CmdExternalEditor {
			t.Fatalf("resolve(%q, CtxPrompt) = %v, want CmdExternalEditor", key, got)
		}
		if got := resolve(key, CtxScrollback); got != CmdNone {
			t.Fatalf("resolve(%q, CtxScrollback) = %v, want CmdNone", key, got)
		}
	}
	if got := resolve("ctrl+e", CtxPrompt, CtxTextEdit); got != CmdLineEnd {
		t.Fatalf("resolve(ctrl+e, CtxPrompt, CtxTextEdit) = %v, want CmdLineEnd", got)
	}

	app, _ := newTestApp()
	v := app.AddSession("s1", "session 1")
	longPaste := strings.Repeat("x", 220)
	v.Prompt.SetValue("prefix ")
	v.Prompt.InsertPaste(longPaste)

	effects := app.Dispatch(ActionKey{Binding: "alt+e"})
	if len(effects) != 1 {
		t.Fatalf("got %d effects, want 1 (%#v)", len(effects), effects)
	}
	eff, ok := effects[0].(EffectExternalEditor)
	if !ok {
		t.Fatalf("effect = %T, want EffectExternalEditor", effects[0])
	}
	if eff.SessionID != "s1" {
		t.Fatalf("SessionID = %q, want %q", eff.SessionID, "s1")
	}
	wantInitial := "prefix " + longPaste
	if eff.Initial != wantInitial {
		t.Fatalf("Initial len = %d, want %d (paste chip should expand)", len(eff.Initial), len(wantInitial))
	}

	// Non-prompt context must not launch external editor.
	v.Focus = CtxScrollback
	if effects := app.Dispatch(ActionKey{Binding: "alt+e"}); len(effects) != 0 {
		t.Fatalf("alt+e in scrollback emitted %#v, want none", effects)
	}
}

func TestRunnerApplyActionSetDraftUndoAndNonBlockingEditor(t *testing.T) {
	ctx := context.Background()
	app, _ := newTestApp()
	v1 := app.AddSession("s1", "session 1")
	v2 := app.AddSession("s2", "session 2")
	v1.Prompt.SetValue("keep s1")
	v1.Focus = CtxScrollback
	v2.Prompt.SetValue("keep s2")

	r := &Runner{
		app:     app,
		actions: make(chan Action, 16),
		done:    make(chan struct{}),
	}

	// ActionSetDraft targets its SessionID even when s2 is active, and stays undoable.
	r.apply(ctx, ActionSetDraft{SessionID: "s1", Text: "updated in editor\nsecond line"})
	if v1.Prompt.Value() != "updated in editor\nsecond line" {
		t.Fatalf("v1.Prompt.Value() = %q, want updated draft", v1.Prompt.Value())
	}
	if v1.Focus != CtxPrompt {
		t.Fatalf("v1.Focus = %v, want CtxPrompt", v1.Focus)
	}
	if v2.Prompt.Value() != "keep s2" {
		t.Fatalf("v2.Prompt.Value() = %q, want %q", v2.Prompt.Value(), "keep s2")
	}
	if !v1.Prompt.Undo() {
		t.Fatal("Undo() returned false after ActionSetDraft")
	}
	if v1.Prompt.Value() != "keep s1" {
		t.Fatalf("after Undo, v1.Prompt.Value() = %q, want %q", v1.Prompt.Value(), "keep s1")
	}

	// While ttyPaused is true, turning events keep applying without blocking and
	// actionEditorDone resumes ttyPaused and sanitizes the returned draft.
	r.ttyPaused = true
	r.apply(ctx, ActionEvent{SessionID: "s1", Event: ui.Event{Kind: ui.KindNotice, Text: "background turn alive"}})
	if len(v1.Scroll.Entries()) == 0 {
		t.Fatal("background event was not applied while ttyPaused=true")
	}
	r.apply(ctx, actionEditorDone{
		SessionID: "s1",
		Initial:   "keep s1",
		Edited:    "sanitized\x1b[31m draft",
	})
	drainRunnerActions(ctx, r)
	if r.ttyPaused {
		t.Fatal("ttyPaused remained true after actionEditorDone")
	}
	if v1.Prompt.Value() != "sanitized[31m draft" {
		t.Fatalf("v1.Prompt.Value() = %q, want sanitized draft", v1.Prompt.Value())
	}

	// Non-zero exit in actionEditorDone preserves the draft and posts a warning.
	r.apply(ctx, actionEditorDone{
		SessionID: "s1",
		Initial:   "sanitized[31m draft",
		Err:       errors.New("aborted"),
	})
	drainRunnerActions(ctx, r)
	if v1.Prompt.Value() != "sanitized[31m draft" {
		t.Fatalf("draft changed on editor error: %q", v1.Prompt.Value())
	}
	notice, kind := app.Notice()
	if kind != StatusWarn || !strings.Contains(notice, "external editor failed") {
		t.Fatalf("notice = (%q, %v), want StatusWarn mentioning external editor failed", notice, kind)
	}

	// Missing $VISUAL/$EDITOR fails gracefully, preserves the draft, and warns.
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	r.runEffect(ctx, EffectExternalEditor{SessionID: "s1", Initial: "sanitized[31m draft"})
	drainRunnerActions(ctx, r)

	if v1.Prompt.Value() != "sanitized[31m draft" {
		t.Fatalf("draft changed on missing editor: %q", v1.Prompt.Value())
	}
	notice, kind = app.Notice()
	if kind != StatusWarn || !strings.Contains(notice, "external editor") {
		t.Fatalf("notice = (%q, %v), want StatusWarn mentioning external editor", notice, kind)
	}
}

func TestCopyToClipboardAvoidsTruncatingLocalAndFallsBack(t *testing.T) {
	ctx := context.Background()
	largeText := strings.Repeat("a", osc52Limit+100)

	t.Run("remote session emits OSC 52 and warns when truncated", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "notatty")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()

		app, _ := newTestApp()
		r := &Runner{
			app:     app,
			term:    term.New(f, f),
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}
		r.copyToClipboardWith(ctx, largeText, "selection", func(k string) string {
			if k == "SSH_TTY" {
				return "/dev/pts/0"
			}
			return ""
		}, func(context.Context, string, func(string) string) (string, error) {
			t.Fatal("native clipboard must not run over SSH")
			return "", nil
		})
		drainRunnerActions(ctx, r)
		notice, kind := app.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "truncated") {
			t.Fatalf("notice = (%q, %v), want StatusWarn truncation notice", notice, kind)
		}
	})

	t.Run("ttyPaused suppresses OSC 52 writes and reports warning", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()

		app, _ := newTestApp()
		r := &Runner{
			app:       app,
			term:      term.New(f, f),
			actions:   make(chan Action, 16),
			done:      make(chan struct{}),
			ttyPaused: true,
		}
		r.emitOSC52("secret", "selection", func(string) string { return "" })
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 0 {
			t.Fatalf("emitOSC52 wrote %d bytes while ttyPaused=true", info.Size())
		}
		drainRunnerActions(ctx, r)
		notice, kind := app.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "paused") {
			t.Fatalf("notice = (%q, %v), want StatusWarn mentioning paused", notice, kind)
		}
	})

	t.Run("nil terminal or output reports warning via ActionCopyResult", func(t *testing.T) {
		app, _ := newTestApp()
		r := &Runner{
			app:     app,
			term:    nil,
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}
		r.copyToClipboardWith(ctx, "hello", "selection", func(string) string { return "" }, nil)
		drainRunnerActions(ctx, r)
		notice, kind := app.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "failed") {
			t.Fatalf("nil term notice = (%q, %v), want StatusWarn failure", notice, kind)
		}

		app2, _ := newTestApp()
		r2 := &Runner{
			app:     app2,
			term:    term.New(nil, nil),
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}
		r2.emitOSC52("hello", "selection", func(string) string { return "" })
		drainRunnerActions(ctx, r2)
		notice2, kind2 := app2.Notice()
		if kind2 != StatusWarn || !strings.Contains(notice2, "failed") {
			t.Fatalf("nil out notice = (%q, %v), want StatusWarn failure", notice2, kind2)
		}
	})

	t.Run("write error on OSC 52 output reports StatusWarn", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "closed")
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		app, _ := newTestApp()
		r := &Runner{
			app:     app,
			term:    term.New(f, f),
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}
		r.emitOSC52("hello", "command", func(string) string { return "" })
		drainRunnerActions(ctx, r)
		notice, kind := app.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "copy command failed:") {
			t.Fatalf("notice = (%q, %v), want StatusWarn with write error", notice, kind)
		}
	})

	t.Run("tmux OSC 52 reports allow-passthrough hint without invalidating painter", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()

		var paintBuf bytes.Buffer
		painter := render.NewPainter(10, 2, render.NoColor)
		if err := painter.Flush(&paintBuf, render.Cursor{}); err != nil {
			t.Fatal(err)
		}
		paintBuf.Reset()

		app, _ := newTestApp()
		r := &Runner{
			app:     app,
			term:    term.New(f, f),
			painter: painter,
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}
		r.emitOSC52("hello", "command", func(k string) string {
			if k == "TMUX" {
				return "/tmp/tmux-1000/default,1,0"
			}
			return ""
		})
		drainRunnerActions(ctx, r)
		notice, kind := app.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "allow-passthrough on") {
			t.Fatalf("notice = (%q, %v), want StatusWarn mentioning allow-passthrough on", notice, kind)
		}

		// Flushing an unchanged buffer must emit nothing if emitOSC52 did not invalidate the painter.
		if err := painter.Flush(&paintBuf, render.Cursor{}); err != nil {
			t.Fatal(err)
		}
		if paintBuf.Len() != 0 {
			t.Fatalf("emitOSC52 invalidated painter: identical flush emitted %d bytes", paintBuf.Len())
		}
	})

	t.Run("fallback action posts warning when truncated and unpaused", func(t *testing.T) {
		// The fallback reads the process environment, as it does in a real
		// session, and inside tmux or GNU screen it wraps the sequence in a DCS
		// passthrough envelope. The suite run from a tmux pane therefore failed
		// here every time; this case is about the bare sequence, so neither
		// multiplexer is present for it.
		t.Setenv("TMUX", "")
		t.Setenv("STY", "")
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()

		app, _ := newTestApp()
		r := &Runner{
			app:     app,
			term:    term.New(f, f),
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}
		go func() {
			r.post(actionClipboardFallback{Text: largeText, Label: "selection"})
		}()
		select {
		case act := <-r.actions:
			r.apply(ctx, act)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for fallback action")
		}
		drainRunnerActions(ctx, r)
		data, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), "\x1b]52;c;") {
			t.Fatalf("expected OSC 52 write on fallback, got %q", string(data))
		}
		if len(data) > osc52MaxEncodedBytes {
			t.Fatalf("fallback OSC 52 sequence length = %d, want <= %d", len(data), osc52MaxEncodedBytes)
		}
		notice, kind := app.Notice()
		if kind != StatusWarn || !strings.Contains(notice, "truncated") {
			t.Fatalf("notice = (%q, %v), want StatusWarn truncation warning", notice, kind)
		}
	})
}

func TestTermRunExternalSafetyOnUnstartedAndNil(t *testing.T) {
	var nilTerm *term.Terminal
	called := false
	if err := nilTerm.RunExternal(func() error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("nil Terminal RunExternal returned %v", err)
	}
	if !called {
		t.Fatal("nil Terminal RunExternal did not run fn")
	}
	if err := nilTerm.RunExternal(nil); err != nil {
		t.Fatalf("nil fn returned %v", err)
	}

	f, err := os.CreateTemp(t.TempDir(), "notatty")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	tr := term.New(f, f)
	sentinel := errors.New("editor aborted")
	if got := tr.RunExternal(func() error { return sentinel }); !errors.Is(got, sentinel) {
		t.Fatalf("unstarted Terminal RunExternal err = %v, want %v", got, sentinel)
	}
}

func TestEffectExternalEditorPauseInterruptLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script editor stand-in requires a Unix shell")
	}

	runCase := func(t *testing.T, exitCode string) (events []string, done actionEditorDone) {
		t.Helper()
		dir := t.TempDir()
		marker := filepath.Join(dir, "ran")
		script := filepath.Join(dir, "editor.sh")
		body := "#!/bin/sh\necho ran > " + marker + "\nprintf 'new draft\\n' > \"$1\"\nexit " + exitCode + "\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil { // #nosec G306 -- test editor stand-in
			t.Fatal(err)
		}
		t.Setenv("VISUAL", script)
		t.Setenv("EDITOR", "")

		f, err := os.CreateTemp(dir, "notatty")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()

		app, _ := newTestApp()
		if app.AddSession("s1", "session 1") == nil {
			t.Fatal("AddSession returned nil")
		}
		var r *Runner
		r = &Runner{
			cfg: Config{
				In:  f,
				Out: f,
				PauseInterrupt: func() func() {
					// Editor must not have run yet when PauseInterrupt is invoked.
					if _, statErr := os.Stat(marker); statErr == nil {
						events = append(events, "editor-before-pause")
					}
					events = append(events, "pause")
					return func() {
						if _, statErr := os.Stat(marker); statErr == nil {
							events = append(events, "editor-ran")
						}
						// Interrupt cancellation must be re-armed before the
						// completion is posted: once the loop sees
						// actionEditorDone the user may press Ctrl-C again.
						if len(r.actions) > 0 {
							events = append(events, "done-posted-before-resume")
						}
						events = append(events, "resume")
					}
				},
			},
			app:     app,
			term:    term.New(f, f),
			actions: make(chan Action, 16),
			done:    make(chan struct{}),
		}

		r.runEffect(context.Background(), EffectExternalEditor{SessionID: "s1", Initial: "old draft"})
		r.editors.Wait()

		select {
		case act := <-r.actions:
			ed, ok := act.(actionEditorDone)
			if !ok {
				t.Fatalf("got action %T, want actionEditorDone", act)
			}
			return events, ed
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for actionEditorDone")
			return nil, actionEditorDone{}
		}
	}

	t.Run("pauses before editor and resumes after success", func(t *testing.T) {
		events, done := runCase(t, "0")
		if done.Err != nil {
			t.Fatalf("actionEditorDone.Err = %v, want nil", done.Err)
		}
		if done.Edited != "new draft" {
			t.Fatalf("actionEditorDone.Edited = %q, want %q", done.Edited, "new draft")
		}
		want := []string{"pause", "editor-ran", "resume"}
		if !slices.Equal(events, want) {
			t.Fatalf("lifecycle events = %v, want %v", events, want)
		}
	})

	t.Run("resumes even when editor exits non-zero", func(t *testing.T) {
		events, done := runCase(t, "1")
		if done.Err == nil {
			t.Fatal("actionEditorDone.Err = nil, want non-zero exit error")
		}
		want := []string{"pause", "editor-ran", "resume"}
		if !slices.Equal(events, want) {
			t.Fatalf("lifecycle events = %v, want %v", events, want)
		}
	})
}
