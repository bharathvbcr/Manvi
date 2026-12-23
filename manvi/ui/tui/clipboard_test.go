package tui

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func envFromMap(vals map[string]string) func(string) string {
	return func(k string) string {
		return vals[k]
	}
}

// exeFile is the file name a PATH lookup finds for the command name: Windows
// looks a bare name up with the PATHEXT extensions, so there a fixture called
// "pbcopy" is never found and every "resolves"/"rejects" case about it would
// pass or fail for that reason alone.
func exeFile(name string) string {
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		return name + ".exe"
	}
	return name
}

// osAbs is unixPath as an absolute path of this platform: itself on unix, and on
// Windows the same components under C:\, so an "operator-pinned absolute
// path" case is absolute where it runs.
func osAbs(unixPath string) string {
	if runtime.GOOS == "windows" {
		return `C:` + filepath.FromSlash(unixPath)
	}
	return unixPath
}

// writeExecScript writes a fixture executable at path (with exeFile's extension
// on Windows) and returns the path it wrote.
func writeExecScript(t *testing.T, path, body string) string {
	t.Helper()
	path = filepath.Join(filepath.Dir(path), exeFile(filepath.Base(path)))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil { // #nosec G306 -- executable test fixture inside t.TempDir
		t.Fatal(err)
	}
	return path
}

func TestOSC52SequenceModesAndTruncation(t *testing.T) {
	t.Run("raw OSC 52", func(t *testing.T) {
		seq, trunc := osc52Sequence("hello world", envFromMap(nil))
		want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello world")) + "\x07"
		if trunc || seq != want {
			t.Fatalf("got (%q, %v), want (%q, false)", seq, trunc, want)
		}
	})

	t.Run("tmux DCS passthrough", func(t *testing.T) {
		seq, trunc := osc52Sequence("hello", envFromMap(map[string]string{
			"TMUX": "/tmp/tmux-1000/default,1,0",
			"STY":  "ignored-when-tmux-set",
		}))
		want := "\x1bPtmux;\x1b\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello")) + "\x07\x1b\\"
		if trunc || seq != want {
			t.Fatalf("got (%q, %v), want (%q, false)", seq, trunc, want)
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1bPtmux;"), "\x1b\\")
		for i := 0; i < len(inner); i++ {
			if inner[i] != '\x1b' {
				continue
			}
			if i+1 >= len(inner) || inner[i+1] != '\x1b' {
				t.Fatalf("unpaired ESC at index %d inside tmux DCS payload: %q", i, inner)
			}
			i++
		}
	})

	t.Run("screen DCS passthrough", func(t *testing.T) {
		seq, trunc := osc52Sequence("hello", envFromMap(map[string]string{
			"STY": "1234.pts-0.host",
		}))
		want := "\x1bP\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello")) + "\x07\x1b\\"
		if trunc || seq != want {
			t.Fatalf("got (%q, %v), want (%q, false)", seq, trunc, want)
		}
	})

	t.Run("screen DCS splits max payload into bounded chunks within 100KB", func(t *testing.T) {
		screenEnv := envFromMap(map[string]string{
			"STY": "1234.pts-0.host",
		})
		payload := strings.Repeat("S", osc52RawLimit(screenEnv))
		seq, trunc := osc52Sequence(payload, screenEnv)
		if trunc {
			t.Fatal("exact screen raw-limit payload should not report truncated")
		}
		if len(seq) > osc52MaxEncodedBytes {
			t.Fatalf("screen encoded len = %d, want <= %d", len(seq), osc52MaxEncodedBytes)
		}
		var assembled strings.Builder
		rest := seq
		chunks := 0
		for len(rest) > 0 {
			if !strings.HasPrefix(rest, "\x1bP") {
				t.Fatalf("chunk %d missing DCS start: %.20q", chunks, rest)
			}
			rest = rest[2:]
			end := strings.Index(rest, "\x1b\\")
			if end < 0 {
				t.Fatalf("chunk %d missing DCS ST terminator", chunks)
			}
			chunk := rest[:end]
			if len(chunk) == 0 || len(chunk) > screenDCSChunkSize {
				t.Fatalf("chunk %d len = %d, want in [1, %d]", chunks, len(chunk), screenDCSChunkSize)
			}
			assembled.WriteString(chunk)
			rest = rest[end+2:]
			chunks++
		}
		if chunks < 2 {
			t.Fatalf("expected multi-chunk screen DCS output, got %d chunks", chunks)
		}
		raw := assembled.String()
		if !strings.HasPrefix(raw, "\x1b]52;c;") || !strings.HasSuffix(raw, "\x07") {
			t.Fatalf("reassembled screen payload is not valid OSC 52: %.30q", raw)
		}
		b64 := strings.TrimSuffix(strings.TrimPrefix(raw, "\x1b]52;c;"), "\x07")
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("invalid base64 after reassembly: %v", err)
		}
		if string(decoded) != payload {
			t.Fatalf("decoded len = %d, want %d", len(decoded), len(payload))
		}
	})

	t.Run("exact osc52Limit boundary is not truncated and fits 100000 bytes", func(t *testing.T) {
		exact := strings.Repeat("a", osc52Limit)
		seq, trunc := osc52Sequence(exact, envFromMap(nil))
		if trunc {
			t.Fatalf("exact %d byte payload reported truncated", osc52Limit)
		}
		if len(seq) > osc52MaxEncodedBytes {
			t.Fatalf("encoded length = %d, want <= %d", len(seq), osc52MaxEncodedBytes)
		}
		want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(exact)) + "\x07"
		if seq != want {
			t.Fatalf("unexpected OSC 52 encoding length %d, want %d", len(seq), len(want))
		}
	})

	t.Run("oversized payload stays <= 100000 encoded bytes across direct, tmux, and screen", func(t *testing.T) {
		over := "x" + strings.Repeat("🚀", osc52Limit/4+100)
		modes := []struct {
			name string
			env  map[string]string
		}{
			{name: "direct", env: nil},
			{name: "tmux", env: map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0"}},
			{name: "screen", env: map[string]string{"STY": "1234.pts-0.host"}},
		}
		for _, m := range modes {
			t.Run(m.name, func(t *testing.T) {
				seq, trunc := osc52Sequence(over, envFromMap(m.env))
				if !trunc {
					t.Fatal("expected truncated=true for oversized payload")
				}
				if len(seq) > osc52MaxEncodedBytes {
					t.Fatalf("encoded length = %d, want <= %d", len(seq), osc52MaxEncodedBytes)
				}
				var raw string
				switch m.name {
				case "tmux":
					inner := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1bPtmux;"), "\x1b\\")
					raw = strings.ReplaceAll(inner, "\x1b\x1b", "\x1b")
				case "screen":
					var b strings.Builder
					for rest := seq; len(rest) > 0; {
						rest = strings.TrimPrefix(rest, "\x1bP")
						end := strings.Index(rest, "\x1b\\")
						if end < 0 {
							t.Fatal("missing screen DCS terminator")
						}
						b.WriteString(rest[:end])
						rest = rest[end+2:]
					}
					raw = b.String()
				default:
					raw = seq
				}
				b64 := strings.TrimSuffix(strings.TrimPrefix(raw, "\x1b]52;c;"), "\x07")
				decoded, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					t.Fatalf("invalid base64: %v", err)
				}
				if !utf8.Valid(decoded) {
					t.Fatal("truncated payload broke UTF-8 rune boundary")
				}
				if !strings.HasPrefix(over, string(decoded)) {
					t.Fatal("truncated decoded output is not a valid prefix of input")
				}
			})
		}
	})

	t.Run("multibyte UTF-8 truncation does not split rune", func(t *testing.T) {
		payload := "x" + strings.Repeat("🚀", osc52Limit/4+10)
		seq, trunc := osc52Sequence(payload, envFromMap(nil))
		if !trunc {
			t.Fatal("expected truncated=true")
		}
		if len(seq) > osc52MaxEncodedBytes {
			t.Fatalf("encoded length = %d, want <= %d", len(seq), osc52MaxEncodedBytes)
		}
		b64 := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]52;c;"), "\x07")
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("invalid base64: %v", err)
		}
		if len(decoded) > osc52Limit || len(decoded) < osc52Limit-3 {
			t.Fatalf("decoded len = %d, want within [limit-3, limit]", len(decoded))
		}
		if !strings.HasPrefix(payload, string(decoded)) {
			t.Fatal("truncated decoded output is not a valid prefix of input")
		}
	})
}

func TestClipboardSSHRemoteDetection(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "local", env: map[string]string{}, want: false},
		{name: "SSH_TTY", env: map[string]string{"SSH_TTY": "/dev/pts/1"}, want: true},
		{name: "SSH_CONNECTION", env: map[string]string{"SSH_CONNECTION": "10.0.0.1 1234 10.0.0.2 22"}, want: true},
		{name: "SSH_CLIENT", env: map[string]string{"SSH_CLIENT": "10.0.0.1 1234 22"}, want: true},
		{name: "both", env: map[string]string{"SSH_TTY": "/dev/pts/1", "SSH_CONNECTION": "10.0.0.1 1 10.0.0.2 2"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRemoteSession(envFromMap(tc.env)); got != tc.want {
				t.Fatalf("isRemoteSession = %v, want %v", got, tc.want)
			}
			if tc.want {
				if _, err := writeNativeClipboard(context.Background(), "hi", envFromMap(tc.env)); err == nil {
					t.Fatal("writeNativeClipboard succeeded in remote SSH session")
				}
				if _, err := readNativeClipboard(context.Background(), envFromMap(tc.env)); err == nil {
					t.Fatal("readNativeClipboard succeeded in remote SSH session")
				}
			}
		})
	}
}

func TestClipboardResolveHardenedPATH(t *testing.T) {
	allTools := []string{"pbcopy", "pbpaste", "wl-copy", "wl-paste", "xclip", "xsel"}

	t.Run("disallowed binary names are rejected", func(t *testing.T) {
		safeBin := t.TempDir()
		writeExecScript(t, filepath.Join(safeBin, "sh"), "#!/bin/sh\nexit 0\n")
		for _, bad := range []string{"", "sh", "git", "/usr/bin/pbcopy", "../pbcopy", "pbcopy/sub"} {
			if got, err := resolveClipboardBinary(bad, envFromMap(map[string]string{"PATH": safeBin})); err == nil {
				t.Fatalf("resolveClipboardBinary(%q) unexpectedly succeeded: %q", bad, got)
			}
		}
	})

	t.Run("relative and empty PATH entries are rejected", func(t *testing.T) {
		workDir := t.TempDir()
		for _, sub := range []string{"", "bin"} {
			writeExecScript(t, filepath.Join(workDir, sub, "pbcopy"), "#!/bin/sh\nexit 0\n")
		}
		parentX := filepath.Join(filepath.Dir(workDir), "clip-rel-x")
		t.Cleanup(func() { _ = os.RemoveAll(parentX) })
		writeExecScript(t, filepath.Join(parentX, "pbcopy"), "#!/bin/sh\nexit 0\n")

		t.Chdir(workDir)
		for _, entry := range []string{".", "bin", "./bin", "../clip-rel-x", ""} {
			if got, err := resolveClipboardBinary("pbcopy", envFromMap(map[string]string{"PATH": entry})); err == nil {
				t.Fatalf("PATH=%q resolved %q, want rejection", entry, got)
			}
		}
	})

	t.Run("CWD and workspace PATH entries are rejected", func(t *testing.T) {
		repoRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o750); err != nil {
			t.Fatal(err)
		}
		subCwd := filepath.Join(repoRoot, "nested", "cwd")
		if err := os.MkdirAll(subCwd, 0o750); err != nil {
			t.Fatal(err)
		}
		repoBin := filepath.Join(repoRoot, "bin")
		cwdBin := filepath.Join(subCwd, "bin")
		projectOverride := t.TempDir()
		overrideBin := filepath.Join(projectOverride, "tools")

		for _, dir := range []string{subCwd, cwdBin, repoBin, overrideBin} {
			writeExecScript(t, filepath.Join(dir, "pbcopy"), "#!/bin/sh\nexit 0\n")
		}
		t.Chdir(subCwd)

		for _, untrusted := range []string{subCwd, cwdBin, repoBin} {
			if got, err := resolveClipboardBinary("pbcopy", envFromMap(map[string]string{"PATH": untrusted})); err == nil {
				t.Fatalf("untrusted PATH %q resolved %q, want rejection", untrusted, got)
			}
		}
		if got, err := resolveClipboardBinary("pbcopy", envFromMap(map[string]string{
			"PATH":               overrideBin,
			"MANVI_PROJECT_ROOT": projectOverride,
		})); err == nil {
			t.Fatalf("MANVI_PROJECT_ROOT PATH %q resolved %q, want rejection", overrideBin, got)
		}
	})

	t.Run("symlink from safe PATH dir into CWD is rejected", func(t *testing.T) {
		workDir := t.TempDir()
		planted := writeExecScript(t, filepath.Join(workDir, "xclip"), "#!/bin/sh\nexit 0\n")
		safeBin := t.TempDir()
		link := filepath.Join(safeBin, exeFile("xclip"))
		if err := os.Symlink(planted, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Chdir(workDir)
		if got, err := resolveClipboardBinary("xclip", envFromMap(map[string]string{"PATH": safeBin})); err == nil {
			t.Fatalf("symlink into CWD resolved %q, want rejection", got)
		}
	})

	t.Run("non-executable and directory candidates are skipped", func(t *testing.T) {
		workDir := t.TempDir()
		badDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(badDir, "xsel"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badDir, "wl-copy"), []byte("not-exec"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(workDir)
		if got, err := resolveClipboardBinary("xsel", envFromMap(map[string]string{"PATH": badDir})); err == nil {
			t.Fatalf("directory candidate resolved %q", got)
		}
		if got, err := resolveClipboardBinary("wl-copy", envFromMap(map[string]string{"PATH": badDir})); err == nil {
			t.Fatalf("non-executable candidate resolved %q", got)
		}
	})

	t.Run("skips untrusted prefix and resolves safe outside binary", func(t *testing.T) {
		workDir := t.TempDir()
		safeBin := t.TempDir()
		t.Chdir(workDir)

		for _, tool := range allTools {
			writeExecScript(t, filepath.Join(workDir, tool), "#!/bin/sh\nexit 1\n")
			safeTool := writeExecScript(t, filepath.Join(safeBin, tool), "#!/bin/sh\nexit 0\n")

			pathEnv := strings.Join([]string{".", workDir, safeBin}, string(os.PathListSeparator))
			got, err := resolveClipboardBinary(tool, envFromMap(map[string]string{"PATH": pathEnv}))
			if err != nil {
				t.Fatalf("resolveClipboardBinary(%q) failed: %v", tool, err)
			}
			want, _ := filepath.EvalSymlinks(safeTool)
			if got != want {
				t.Fatalf("resolveClipboardBinary(%q) = %q, want %q", tool, got, want)
			}
		}
	})
}

func TestClipboardNativeExecutionIgnoresPlantedCWDAndWithholdsProviderEnv(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("no native clipboard backend defined for GOOS=%s", runtime.GOOS)
	}

	workDir := t.TempDir()
	safeBin := t.TempDir()
	t.Chdir(workDir)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret-must-not-leak")

	writeTool := "pbcopy"
	readTool := "pbpaste"
	if runtime.GOOS == "linux" {
		writeTool = "xclip"
		readTool = "xclip"
	}

	plantedMarker := filepath.Join(workDir, "planted-ran")
	writeExecScript(t, filepath.Join(workDir, writeTool), "#!/bin/sh\ntouch '"+plantedMarker+"'\nexit 0\n")
	if readTool != writeTool {
		writeExecScript(t, filepath.Join(workDir, readTool), "#!/bin/sh\ntouch '"+plantedMarker+"'\nexit 0\n")
	}

	// Verify planted CWD-only PATH is never executed.
	if _, err := writeNativeClipboard(context.Background(), "hello", envFromMap(map[string]string{"PATH": "."})); err == nil {
		t.Fatal("writeNativeClipboard succeeded with PATH=.")
	}
	if _, err := os.Stat(plantedMarker); err == nil {
		t.Fatal("planted CWD binary executed via PATH=.")
	}

	// Install a safe mock in safeBin that records stdin and checks ANTHROPIC_API_KEY is absent.
	captured := filepath.Join(safeBin, "captured.txt")
	leaked := filepath.Join(safeBin, "leaked.txt")
	script := "#!/bin/sh\n" +
		"if [ -n \"$ANTHROPIC_API_KEY\" ]; then echo \"$ANTHROPIC_API_KEY\" > '" + leaked + "'; fi\n" +
		"if [ \"$1\" = \"-o\" ]; then printf 'from-clipboard'; else cat > '" + captured + "'; fi\n"
	writeExecScript(t, filepath.Join(safeBin, writeTool), script)
	if readTool != writeTool {
		writeExecScript(t, filepath.Join(safeBin, readTool), "#!/bin/sh\n"+
			"if [ -n \"$ANTHROPIC_API_KEY\" ]; then echo \"$ANTHROPIC_API_KEY\" > '"+leaked+"'; fi\n"+
			"printf 'from-clipboard'\n")
	}

	pathEnv := strings.Join([]string{".", workDir, safeBin}, string(os.PathListSeparator))
	envMap := map[string]string{"PATH": pathEnv}
	if runtime.GOOS == "linux" {
		envMap["DISPLAY"] = ":0"
	}
	backend, err := writeNativeClipboard(context.Background(), "copied text", envFromMap(envMap))
	if err != nil {
		t.Fatalf("writeNativeClipboard failed: %v", err)
	}
	if backend != writeTool {
		t.Fatalf("backend = %q, want %q", backend, writeTool)
	}
	gotBytes, err := os.ReadFile(captured) // #nosec G304 -- captured is a file this test's stub backend wrote under t.TempDir
	if err != nil || string(gotBytes) != "copied text" {
		t.Fatalf("captured = %q (err=%v), want %q", string(gotBytes), err, "copied text")
	}

	gotRead, err := readNativeClipboard(context.Background(), envFromMap(envMap))
	if err != nil || gotRead != "from-clipboard" {
		t.Fatalf("readNativeClipboard = (%q, %v), want (%q, nil)", gotRead, err, "from-clipboard")
	}
	if _, err := os.Stat(plantedMarker); err == nil {
		t.Fatal("planted CWD binary was executed")
	}
	if _, err := os.Stat(leaked); err == nil {
		t.Fatal("provider credential ANTHROPIC_API_KEY leaked to clipboard subprocess")
	}
}

func TestClipboardNativeReadSanitizesAndCapsSize(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("no native clipboard backend defined for GOOS=%s", runtime.GOOS)
	}

	workDir := t.TempDir()
	safeBin := t.TempDir()
	t.Chdir(workDir)

	readTool := "pbpaste"
	if runtime.GOOS == "linux" {
		readTool = "xclip"
	}

	fixture := filepath.Join(safeBin, "clipboard.raw")
	rawBytes := append(
		[]byte("a\r\nb\rc\t\x00\x1b[31mred\x7f\xc2\x80\xc2\x9bZ\n"),
		bytesRepeat('x', maxPasteBytes+512)...,
	)
	if err := os.WriteFile(fixture, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	writeExecScript(t, filepath.Join(safeBin, readTool), "#!/bin/sh\ncat '"+fixture+"'\n")

	readEnv := map[string]string{"PATH": safeBin}
	if runtime.GOOS == "linux" {
		readEnv["DISPLAY"] = ":0"
	}
	got, err := readNativeClipboard(context.Background(), envFromMap(readEnv))
	if err != nil {
		t.Fatalf("readNativeClipboard failed: %v", err)
	}
	if len(got) > maxPasteBytes {
		t.Fatalf("readNativeClipboard returned %d bytes, want <= %d", len(got), maxPasteBytes)
	}
	wantPrefix := "a\nb\nc\t[31mredZ\n"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("sanitized prefix = %q, want %q", got[:min(len(got), len(wantPrefix)+10)], wantPrefix)
	}
	if strings.ContainsAny(got, "\r\x00\x1b\x7f") {
		t.Fatal("control characters survived native clipboard sanitization")
	}
	if !strings.HasSuffix(got, clipboardTruncatedNotice) {
		t.Fatalf("oversized native clipboard read did not signal truncation: tail=%q", got[max(0, len(got)-40):])
	}

	// Verify runClipboardRead directly reports truncated=true when limitedBuffer caps output
	// and truncated=false when within limit.
	binPath := filepath.Join(safeBin, readTool)
	_, truncOver, err := runClipboardRead(context.Background(), binPath)
	if err != nil || !truncOver {
		t.Fatalf("runClipboardRead over limit = (_, %v, %v), want (_, true, nil)", truncOver, err)
	}
	if err := os.WriteFile(fixture, []byte("small\r\nclip"), 0o600); err != nil {
		t.Fatal(err)
	}
	smallGot, truncSmall, err := runClipboardRead(context.Background(), binPath)
	if err != nil || truncSmall || smallGot != "small\nclip" {
		t.Fatalf("runClipboardRead small = (%q, %v, %v), want (%q, false, nil)", smallGot, truncSmall, err, "small\nclip")
	}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func TestClipboardHeadlessLinuxSkipsX11AndWayland(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("headless Linux display guard test is Linux-specific")
	}
	workDir := t.TempDir()
	safeBin := t.TempDir()
	t.Chdir(workDir)

	marker := filepath.Join(safeBin, "spawned")
	for _, tool := range []string{"wl-copy", "wl-paste", "xclip", "xsel"} {
		writeExecScript(t, filepath.Join(safeBin, tool), "#!/bin/sh\ntouch '"+marker+"'\nexit 0\n")
	}

	headlessEnv := envFromMap(map[string]string{"PATH": safeBin})
	if _, err := writeNativeClipboard(context.Background(), "hello", headlessEnv); err == nil {
		t.Fatal("writeNativeClipboard succeeded on headless Linux without display")
	}
	if _, err := readNativeClipboard(context.Background(), headlessEnv); err == nil {
		t.Fatal("readNativeClipboard succeeded on headless Linux without display")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("headless Linux spawned a clipboard subprocess despite missing display env")
	}
}

// Windows and WSL without a display have no native backend, so a copy there is
// an OSC 52 write. clip.exe is the obvious candidate and must stay out: its
// documentation names no input encoding, UTF-8 arrives as the console code page,
// and a UTF-16 byte-order mark is reported to land on the clipboard as U+FEFF.
// Either way the copy is damaged while the notice says it worked.
func TestClipboardWindowsAndWSLHaveNoNativeBackend(t *testing.T) {
	for _, tc := range []struct {
		name, goos string
		env        map[string]string
	}{
		{"windows", "windows", nil},
		{"wsl distro", "linux", map[string]string{"WSL_DISTRO_NAME": "Ubuntu"}},
		{"wsl interop", "linux", map[string]string{"WSL_INTEROP": "/run/WSL/8_interop"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, write := range []bool{true, false} {
				for _, b := range clipboardBackendsForOS(tc.goos, write) {
					if backendEligible(b, envFromMap(tc.env)) {
						t.Errorf("write=%v uses %q, want no native backend", write, b.name)
					}
				}
			}
		})
	}
	if isAllowedClipboardTool("clip.exe") {
		t.Error("clip.exe is allowlisted; its input encoding is undocumented")
	}
	// WSLg provides a display, and its tools take UTF-8.
	wslg := envFromMap(map[string]string{"WSL_DISTRO_NAME": "Ubuntu", "WAYLAND_DISPLAY": "wayland-0", "DISPLAY": ":0"})
	var names []string
	for _, b := range clipboardBackendsForOS("linux", true) {
		if backendEligible(b, wslg) {
			names = append(names, b.name)
		}
	}
	if got := strings.Join(names, " "); got != "wl-copy xclip xsel" {
		t.Errorf("WSLg write backends = %q, want the Linux tools", got)
	}
}

// The bytes a copy sends, on both routes, are the UTF-8 of the text and nothing
// more: no byte-order mark, no code page.
func TestClipboardSendsExactUTF8(t *testing.T) {
	const text = "caf\u00e9 \u2192 \u2713 \u65e5\u672c \U0001F600 na\u00efve\n"

	seq, copied, truncated, _ := osc52Encode(text, envFromMap(map[string]string{"WSL_DISTRO_NAME": "Ubuntu"}))
	payload := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]52;c;"), "\x07")
	got, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || string(got) != text || copied != len(text) || truncated {
		t.Errorf("OSC 52 carries %q (%d bytes, truncated=%v, err=%v), want %q", got, copied, truncated, err, text)
	}

	if runtime.GOOS == "windows" {
		return // no native backend there, and no /bin/sh for the fixture
	}
	dir := t.TempDir()
	captured := filepath.Join(dir, "captured")
	tool := writeExecScript(t, filepath.Join(dir, "tool"), "#!/bin/sh\ncat > '"+captured+"'\n")
	if err := runClipboardWrite(context.Background(), tool, text); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(captured) // #nosec G304 -- written by the fixture under t.TempDir
	if err != nil || string(raw) != text {
		t.Errorf("native tool received %q (err=%v), want %q", raw, err, text)
	}
}

func TestAppActionCopyResultNoticesAndNoOptimisticCopyNotice(t *testing.T) {
	t.Run("ActionCopyResult formats info, warn, and error without polluting transcript", func(t *testing.T) {
		a, _ := newTestApp()
		beforeEntries := len(a.Current().Scroll.Entries())

		a.Dispatch(ActionCopyResult{Label: "selection", Bytes: 42, Backend: "pbcopy"})
		if msg, kind := a.Notice(); kind != StatusInfo || msg != "copied selection (42 B)" {
			t.Fatalf("clean copy notice = (%q, %v), want (%q, StatusInfo)", msg, kind, "copied selection (42 B)")
		}
		if got := len(a.Current().Scroll.Entries()); got != beforeEntries {
			t.Fatalf("ActionCopyResult polluted transcript: entries %d -> %d", beforeEntries, got)
		}

		a.Dispatch(ActionCopyResult{Label: "selection", Bytes: osc52Limit, Backend: "osc52", Truncated: true})
		if msg, kind := a.Notice(); kind != StatusWarn || !strings.Contains(msg, "truncated") {
			t.Fatalf("truncated notice = (%q, %v), want StatusWarn mentioning truncated", msg, kind)
		}

		a.Dispatch(ActionCopyResult{Label: "command", Bytes: 12, Backend: "osc52", TmuxPassthrough: true})
		if msg, kind := a.Notice(); kind != StatusWarn || !strings.Contains(msg, "allow-passthrough on") {
			t.Fatalf("tmux notice = (%q, %v), want StatusWarn mentioning allow-passthrough on", msg, kind)
		}

		a.Dispatch(ActionCopyResult{Label: "command", Backend: "osc52", Err: errors.New("broken pipe")})
		if msg, kind := a.Notice(); kind != StatusWarn || !strings.Contains(msg, "broken pipe") {
			t.Fatalf("error notice = (%q, %v), want StatusWarn with error text", msg, kind)
		}
	})

	t.Run("copy triggers emit EffectCopy with label and no pre-execution notice", func(t *testing.T) {
		// Drag release
		a, _ := newTestApp()
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "line one\nline two"}})
		drawAt(a, 80, 20)
		sb := a.Current().Scroll
		lastY := sb.view.Bottom() - 1
		a.Dispatch(ActionClick{X: sb.view.X + 1, Y: lastY - 1, Button: 1})
		a.Dispatch(ActionMotion{X: sb.view.X + 10, Y: lastY, Button: 1})
		fx := a.Dispatch(ActionRelease{X: sb.view.X + 10, Y: lastY, Button: 1})
		if len(fx) != 1 {
			t.Fatalf("drag release effects = %#v, want 1 EffectCopy", fx)
		}
		if cp, ok := fx[0].(EffectCopy); !ok || cp.Label == "" {
			t.Fatalf("drag release EffectCopy = %#v, want non-empty Label", fx[0])
		}
		if msg, _ := a.Notice(); msg != "" {
			t.Fatalf("drag release set pre-execution notice %q", msg)
		}

		// Right-click on scrollback entry
		a2, _ := newTestApp()
		a2.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "copy me"}})
		drawAt(a2, 80, 20)
		sb2 := a2.Current().Scroll
		fx = a2.Dispatch(ActionClick{X: sb2.view.X + 2, Y: sb2.view.Bottom() - 1, Button: 3})
		if len(fx) != 1 {
			t.Fatalf("right-click effects = %#v, want 1 EffectCopy", fx)
		}
		if _, ok := fx[0].(EffectCopy); !ok {
			t.Fatalf("right-click effect = %T, want EffectCopy", fx[0])
		}
		if msg, _ := a2.Notice(); msg != "" {
			t.Fatalf("right-click set pre-execution notice %q", msg)
		}

		// OverlayCopy
		a3, _ := newTestApp()
		a3.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "```sh\necho hi\n```"}})
		a3.overlay = CopyOverlay(a3.Current())
		fx = key(a3, "enter")
		if len(fx) != 1 {
			t.Fatalf("OverlayCopy effects = %#v, want 1 EffectCopy", fx)
		}
		if cp, ok := fx[0].(EffectCopy); !ok || cp.Label == "" {
			t.Fatalf("OverlayCopy EffectCopy = %#v, want non-empty Label", fx[0])
		}
		if msg, _ := a3.Notice(); msg != "" {
			t.Fatalf("OverlayCopy set pre-execution notice %q", msg)
		}

		// OverlaySuggestions copy (Tab)
		a4, _ := newTestApp()
		a4.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "```sh\necho hi\n```"}})
		key(a4, "alt+r")
		fx = key(a4, "tab")
		if len(fx) != 1 {
			t.Fatalf("OverlaySuggestions Tab effects = %#v, want 1 EffectCopy", fx)
		}
		if cp, ok := fx[0].(EffectCopy); !ok || cp.Label != "command" {
			t.Fatalf("OverlaySuggestions EffectCopy = %#v, want Label=command", fx[0])
		}
		if msg, _ := a4.Notice(); msg != "" {
			t.Fatalf("OverlaySuggestions set pre-execution notice %q", msg)
		}
	})
}
