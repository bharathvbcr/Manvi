package shell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

var manvi string

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "manvi-shell-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	manvi = filepath.Join(dir, exeName("manvi"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// #nosec G204 -- the literal go tool, building this module into a temporary directory.
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", manvi, "github.com/bharathvbcr/Manvi/manvi/cmd/manvi").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building manvi: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

// onPath stands in for the host's finder. manvi's own is stricter.
func onPath(name string) (string, bool) {
	path, err := exec.LookPath(name)
	return path, err == nil && filepath.IsAbs(path)
}

func workspace(t *testing.T, binary string) *Workspace {
	t.Helper()
	w, err := NewWorkspace(t.Context(), binary, onPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	return w
}

func TestEveryCLICommandIsCoveredOrExplained(t *testing.T) {
	covered := map[string]bool{}
	ids := map[string]bool{}
	for _, c := range Commands() {
		if ids[c.ID] || !strings.HasPrefix(c.ID, "cli:") || c.Title == "" || c.Summary == "" || len(c.Argv) == 0 || len(c.WantExit) == 0 {
			t.Errorf("malformed or repeated segment %+v", c)
		}
		ids[c.ID] = true
		covered[c.Covers] = true
		if c.Argv[0] != c.Covers {
			t.Errorf("%s says it covers %q and runs %q", c.ID, c.Covers, c.Argv[0])
		}
	}
	known := map[string]bool{}
	for _, spec := range clidocs.Commands() {
		known[spec.Name] = true
		_, excused := Uncovered()[spec.Name]
		if covered[spec.Name] == excused {
			t.Errorf("command %q: covered=%v, excused=%v; want exactly one", spec.Name, covered[spec.Name], excused)
		}
	}
	for name, why := range Uncovered() {
		if !known[name] || why == "" {
			t.Errorf("Uncovered names %q (%q), which is unknown or has no reason", name, why)
		}
	}
	for name := range covered {
		if !known[name] {
			t.Errorf("a segment covers unknown command %q", name)
		}
	}
}

func TestEveryCommandRunsForReal(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-planted-secret")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	w := workspace(t, manvi)
	root, err := filepath.EvalSymlinks(w.root)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{w.root, root, filepath.Base(w.root), home, "sk-ant-planted-secret"}
	for _, c := range Commands() {
		t.Run(strings.TrimPrefix(c.ID, "cli:"), func(t *testing.T) {
			res, err := w.Run(t.Context(), c)
			if errors.Is(err, ErrNoCompanion) {
				t.Skipf("this host has no %s: %v", c.companion, err)
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, res.Output)
			}
			if !slices.Contains(c.WantExit, res.Exit) {
				t.Errorf("exit %d, want one of %v\n%s", res.Exit, c.WantExit, res.Output)
			}
			if len(res.Output) == 0 || res.Truncated {
				t.Errorf("output is %d bytes, truncated=%v", len(res.Output), res.Truncated)
			}
			for _, bad := range forbidden {
				if strings.Contains(string(res.Output), bad) {
					t.Errorf("output names %q:\n%s", bad, res.Output)
				}
			}
			if got := spec.PlainText(Render(res, 100, 40, tui.Dark())); !strings.Contains(got, "$ manvi "+c.Argv[0]) && !strings.Contains(got, "lines above") {
				t.Errorf("no prompt line:\n%s", got)
			}
		})
	}
}

func TestSegmentsShowWhatTheySay(t *testing.T) {
	w := workspace(t, manvi)
	for id, want := range map[string][]string{
		"cli:check":         {"ALLOW    git status"},
		"cli:check-blocked": {"DENY     git reset --hard", "overridable: manvi allow"},
		"cli:check-hard":    {"no grant clears this"},
		"cli:check-granted": {"ALLOW    go.mod", "granted  GRANT-"},
		"cli:allow-hard":    {"hard rules are never grantable"},
		"cli:doctor":        {"~/lantern/.devcouncil/config.yaml", "file gate       enforce"},
		"cli:providers":     {"0 of 6 ready", "nothing answered http://127.0.0.1:9/v1"},
		"cli:tool-git":      {`"subject":"Light the lantern"`, "README.md"},
	} {
		c, found := Lookup(id)
		if !found {
			t.Fatalf("no segment %s", id)
		}
		res, err := w.Run(t.Context(), c)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		for _, s := range want {
			if !strings.Contains(string(res.Output), s) {
				t.Errorf("%s lacks %q:\n%s", id, s, res.Output)
			}
		}
	}
}

// script stands a shell script in for manvi.
func script(t *testing.T, body string) *Workspace {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in binary is a POSIX shell script")
	}
	path := filepath.Join(t.TempDir(), "fake")
	// #nosec G306 -- the stand-in program must be executable; it is written under t.TempDir().
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return workspace(t, path)
}

var anyCommand = Command{ID: "cli:test", Argv: []string{"x"}}

func TestChildEnvironmentIsBuiltFromNothing(t *testing.T) {
	planted := []string{"ANTHROPIC_API_KEY", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK", "MANVI_ROOT", "DEVCOUNCIL_ROOT", "GIT_DIR", "SOME_FUTURE_TOKEN"}
	for _, name := range planted {
		t.Setenv(name, filepath.Join(t.TempDir(), "planted"))
	}
	w := script(t, "env")
	// GIT_DIR would have sent the seed commit elsewhere.
	if _, err := os.Stat(filepath.Join(w.repo, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	res, err := w.Run(t.Context(), anyCommand)
	if err != nil {
		t.Fatal(err)
	}
	// What the shell adds for itself, plus what the workspace says.
	allowed := []string{"HOME", "TMPDIR", "TERM", "LANG", "TZ", "PATH", "PWD", "OLDPWD", "SHLVL", "_",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "MANVI_KEYCHAIN", "MANVI_LLM_LOCAL_BASE_URL",
		"MANVI_POLICY_FILE_MODE", "MANVI_POLICY_COMMAND_MODE", "MANVI_STORE_BINARY", "MANVI_MAP_BINARY"}
	for line := range strings.Lines(string(res.Output)) {
		name, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !slices.Contains(allowed, name) {
			t.Errorf("child received %q", name)
		}
	}
	if !strings.Contains(string(res.Output), "HOME=~\n") || !strings.Contains(string(res.Output), "MANVI_KEYCHAIN=off") {
		t.Errorf("unexpected environment:\n%s", res.Output)
	}
}

func TestPathsAreRewritten(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL", home)
	w := script(t, `pwd; pwd -P; echo "$HOME/a" "$TMPDIR/b"; echo "$1"`)
	resolved, err := filepath.EvalSymlinks(w.root)
	if err != nil {
		t.Fatal(err)
	}
	c := Command{ID: "cli:test", Argv: []string{home + "/secret-project " + resolved + "/lantern/x /private" + strings.TrimPrefix(w.root, "/private") + "/lantern"}}
	res, err := w.Run(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	want := "~/lantern\n~/lantern\n~/a ~/.demo/tmp/b\n~/secret-project ~/lantern/x "
	if got := string(res.Output); !strings.HasPrefix(got, want) || strings.Contains(got, "manvi-demo-") || strings.Contains(got, home) {
		t.Errorf("got %q, want prefix %q", got, want)
	}
}

func TestOutputIsCapped(t *testing.T) {
	w := script(t, `i=0; while [ $i -lt 2000 ]; do echo "$PWD/line-$i-xxxxxxxxxxxxxxxxxxxxxxxx"; i=$((i+1)); done; exit 3`)
	w.maxOutput = 4000
	res, err := w.Run(t.Context(), anyCommand)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.Exit != 3 || len(res.Output) > 4000 || !strings.HasSuffix(string(res.Output), "\n") {
		t.Fatalf("truncated=%v exit=%d len=%d tail=%q", res.Truncated, res.Exit, len(res.Output), res.Output[max(len(res.Output)-60, 0):])
	}
	if strings.Contains(string(res.Output), "manvi-demo-") {
		t.Error("a cut answer still names the workspace")
	}
	if got := spec.PlainText(Render(res, 80, 20, tui.Dark())); !strings.Contains(got, "output cut") {
		t.Errorf("the cut is not shown:\n%s", got)
	}
}

func TestTimeoutKillsTheWholeGroup(t *testing.T) {
	w := script(t, `sleep 60 & echo $! > child.pid; echo started; wait`)
	w.timeout = 2 * time.Second
	start := time.Now()
	res, err := w.Run(t.Context(), anyCommand)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 15*time.Second || !strings.Contains(string(res.Output), "started") {
		t.Fatalf("took %s, output %q", time.Since(start), res.Output)
	}
	raw, err := os.ReadFile(filepath.Join(w.repo, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); process.Signal(syscall.Signal(0)) == nil; {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d outlived the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRefusals(t *testing.T) {
	if _, err := NewWorkspace(t.Context(), filepath.Join(t.TempDir(), "absent"), onPath); err == nil {
		t.Error("a missing binary was accepted")
	}
	if _, err := NewWorkspace(t.Context(), t.TempDir(), onPath); err == nil {
		t.Error("a directory was accepted as a binary")
	}
	nothing := func(string) (string, bool) { return "", false }
	if _, err := NewWorkspace(t.Context(), os.Args[0], nothing); err == nil || !strings.Contains(err.Error(), "git") {
		t.Errorf("a workspace without git: %v", err)
	}
	if got := Missing(needing(anyCommand, companionStore), nothing); got != companionStore {
		t.Errorf("Missing = %q", got)
	}
	w := script(t, "true")
	if _, err := w.Run(t.Context(), Command{ID: "cli:empty"}); err == nil {
		t.Error("a command with no arguments ran")
	}
	w.found = map[string]bool{}
	if _, err := w.Run(t.Context(), needing(anyCommand, companionStore)); !errors.Is(err, ErrNoCompanion) {
		t.Errorf("err = %v", err)
	}
	root := w.root
	if err := errors.Join(w.Close(), w.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("workspace still there: %v", err)
	}
	if _, err := w.Run(t.Context(), anyCommand); err == nil {
		t.Error("a closed workspace ran a command")
	}
}

func draw(output string) (*render.Buffer, string) {
	b := Render(Result{Argv: []string{"x"}, Output: []byte(output)}, 40, 12, tui.Dark())
	return b, spec.PlainText(b)
}

func TestSGRSetsStyle(t *testing.T) {
	theme := tui.Dark()
	b, _ := draw("\x1b[1;31mR\x1b[0mP\x1b[38;5;200mI\x1b[48;2;1;2;3mT\x1b[39;49;4mU\x1b[mZ")
	base := render.Style{Fg: theme.Fg, Bg: theme.Bg}
	for x, want := range []render.Style{
		base.Foreground(render.ANSI(1)).With(render.Bold),
		base,
		base.Foreground(render.Indexed(200)),
		base.Foreground(render.Indexed(200)).Background(render.RGB(1, 2, 3)),
		base.With(render.Underline),
		base,
	} {
		if got := b.Cell(x, 1).Style; !got.Equal(want) {
			t.Errorf("cell %d %q: style %+v, want %+v", x, b.Cell(x, 1).R, got, want)
		}
	}
}

// An empty parameter means 0 wherever it stands, and an empty colon part does
// not.
func TestSGRReadsAnEmptyParameterAsZero(t *testing.T) {
	theme := tui.Dark()
	base := render.Style{Fg: theme.Fg, Bg: theme.Bg}
	for in, want := range map[string]render.Style{
		"\x1b[1mA\x1b[;31mB":   base.Foreground(render.ANSI(1)),
		"\x1b[1;mAB":           base,
		"\x1b[31mA\x1b[1;;4mB": base.With(render.Underline),
		"\x1b[38;2;;;5mAB":     base.Foreground(render.RGB(0, 0, 5)),
		"\x1b[38:2::1:2:3mAB":  base.Foreground(render.RGB(1, 2, 3)),
	} {
		b, _ := draw(in)
		if got := b.Cell(1, 1).Style; b.Cell(1, 1).R != 'B' || !got.Equal(want) {
			t.Errorf("%q: %q has style %+v, want %+v", in, b.Cell(1, 1).R, got, want)
		}
	}
}

func TestACopiedProgramRunsAndNeverReplacesAFile(t *testing.T) {
	at := filepath.Join(t.TempDir(), exeName("copy"))
	if err := copyProgram(manvi, at); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), at, "version").CombinedOutput(); err != nil { // #nosec G204 -- the copy this test made
		t.Fatalf("the copy does not run: %v\n%s", err, out)
	}
	if err := copyProgram(manvi, at); !errors.Is(err, os.ErrExist) {
		t.Fatalf("copying over an existing file: %v", err)
	}
}

func TestHostileSequencesAreDropped(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"cursor and clear": {"a\x1b[2J\x1b[10;10Hb\x1b[?1049hc", "abc"},
		"title":            {"a\x1b]0;pwned\x07b", "ab"},
		"clipboard":        {"a\x1b]52;c;cHduZWQ=\x1b\\b", "ab"},
		"unterminated osc": {"a\x1b]8;;http://x\nnext", "a\nnext"},
		"unterminated csi": {"a\x1b[31\nnext", "a\nnext"},
		"lone escape":      {"a\x1b", "a"},
		"dcs":              {"a\x1bPqjunk\x1b\\b", "ab"},
		"c1 csi":           {"a\u009b31mb", "a31mb"},
		// ui.Sanitize spells a reordering character out rather than obeying it.
		"bidi override":       {"a\u202eb", `a\u202eb`},
		"bell and nul":        {"a\x07\x00b\x7f", "ab"},
		"invalid utf-8":       {"a\xffb", "a\uFFFDb"},
		"carriage return":     {"progress 10%\rprogress 99%\r\n", "progress 99%"},
		"backspace at start":  {"\b\b\bab\bc", "ac"},
		"tab":                 {"a\tb", "a       b"},
		"absurd parameters":   {"\x1b[99999999999999999999mok\x1b[38;5mok", "okok"},
		"too many parameters": {"\x1b[" + strings.Repeat("1;", 500) + "mok", "ok"},
		"two-byte escape":     {"a\x1b(Bb\x1b=c", "abc"},
	} {
		_, got := draw(c.in)
		if want := "$ manvi x\n" + c.want; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestLongOutputScrollsAndSaysSo(t *testing.T) {
	var out strings.Builder
	for i := range 100 {
		fmt.Fprintf(&out, "line %d\n", i)
	}
	res := Result{Argv: []string{"tool", "a b", "it's\nnot"}, Output: []byte(out.String()), Exit: 6}
	got := strings.Split(spec.PlainText(Render(res, 60, 12, tui.Dark())), "\n")
	want := []string{`$ manvi tool 'a b' 'it'\''s not'`, "… 91 lines above", "line 91"}
	if len(got) != 12 || !slices.Equal(got[:3], want) || got[10] != "line 99" || got[11] != "[exit 6]" {
		t.Errorf("rows = %d:\n%s", len(got), strings.Join(got, "\n"))
	}
}

func TestWrappingAndSizeBounds(t *testing.T) {
	b, got := draw(strings.Repeat("a", 39) + "界end")
	if want := "$ manvi x\n" + strings.Repeat("a", 39) + "\n界end"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if b.W != 40 || b.H != 12 {
		t.Errorf("size %dx%d", b.W, b.H)
	}
	huge := Render(Result{Argv: []string{strings.Repeat("y", 10000)}, Output: []byte(strings.Repeat("z", 3<<20))}, -1, 1<<30, tui.Dark())
	if huge.W != spec.MinCols || huge.H != spec.MaxRows {
		t.Errorf("size %dx%d was not clamped", huge.W, huge.H)
	}
}
