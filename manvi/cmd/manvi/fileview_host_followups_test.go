package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// pngOf is n bytes that begin as a PNG does, which is all the host looks at.
func pngOf(n int) []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, n-8)...)
}

func TestHarnessHostHandsOverImagesWhole(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	h := &harnessHost{workspaceRootOverride: ws}
	files := map[string][]byte{
		"small.png": pngOf(100), "a.png#b": pngOf(200), "big.png": pngOf(9000),
		"huge.png": pngOf(ui.MaxImageBytes + 1), "fake.png": {'E', 'L', 'F', 0},
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(ws, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		shown bool
	}{{"small.png", true}, {"a.png#b", true}, {"big.png", true}, {"huge.png", false}, {"fake.png", false}} {
		res, err := h.ReadWorkspaceFile(tc.name, 4096)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !res.Binary || res.Content != "" || res.Size != int64(len(files[tc.name])) {
			t.Errorf("%s: binary %v, %d bytes of text, size %d", tc.name, res.Binary, len(res.Content), res.Size)
		}
		if tc.shown != bytes.Equal(res.Image, files[tc.name]) || !tc.shown && res.Image != nil {
			t.Errorf("%s: %d image bytes, shown wanted %v", tc.name, len(res.Image), tc.shown)
		}
	}
	// What is refused as a file is refused as a picture.
	secret := filepath.Join(outside, "s.png")
	if err := os.WriteFile(secret, pngOf(100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(ws, "link.png")); err != nil {
		t.Fatal(err)
	}
	if res, err := h.ReadWorkspaceFile("link.png", 4096); !errors.Is(err, treefile.ErrRefused) || res.Image != nil {
		t.Errorf("a linked picture gave %d bytes, %v", len(res.Image), err)
	}
}

func TestHarnessHostReadsLatin1Text(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "menu.txt"), []byte("caf\xe9 cr\xe8me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &harnessHost{workspaceRootOverride: ws}
	res, err := h.ReadWorkspaceFile("menu.txt", 4096)
	if err != nil {
		t.Fatal(err)
	}
	if res.Binary || res.Content != "café crème\n" || res.Encoding != "Latin-1" || res.Size != 11 {
		t.Fatalf("a Latin-1 file reads as %+v", res)
	}
}

// How much was read is counted in the file's own bytes, of which a converted
// text has more.
func TestHarnessHostCountsBytesReadOfLatin1(t *testing.T) {
	ws := t.TempDir()
	h := &harnessHost{workspaceRootOverride: ws}
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(strings.Repeat("caf\xe9 cr\xe8me\n", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := h.ReadWorkspaceFile("big.txt", 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.Read != 4096 || res.Size != 11000 || res.Encoding != "Latin-1" {
		t.Fatalf("truncated %v, read %d of %d as %q", res.Truncated, res.Read, res.Size, res.Encoding)
	}
}

// The first accent may come after the part the binary check looks at.
func TestHarnessHostReadsLateLatin1Accents(t *testing.T) {
	ws := t.TempDir()
	h := &harnessHost{workspaceRootOverride: ws}
	pad := strings.Repeat("plain line\n", 1000)
	for name, tc := range map[string]struct {
		data, tail, encoding string
		limit                int64
	}{
		"latin1.txt": {pad + "caf\xe9 cr\xe8me\n", "café crème\n", "Latin-1", 1 << 20},
		"utf8.txt":   {pad + "café crème\n", "café crème\n", "", 1 << 20},
		// Cut inside a character, which is no sign of another encoding.
		"cut.txt": {pad + "café crème\n", "caf\xc3", "", int64(len(pad)) + 4},
	} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(tc.data), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := h.ReadWorkspaceFile(name, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		if res.Binary || res.Encoding != tc.encoding || !strings.HasSuffix(res.Content, "\n"+tc.tail) {
			t.Errorf("%s: binary %v, encoding %q, ends %q", name, res.Binary, res.Encoding, res.Content[max(0, len(res.Content)-14):])
		}
	}
}

// An absolute path may name the workspace through its canonical path when the
// workspace root itself (or a trusted parent directory) is a symlink. Untrusted
// external symlink aliases and UNC/device paths are never probed with os.Stat.
func TestHarnessHostReadsThroughAnAliasOfTheWorkspace(t *testing.T) {
	base := t.TempDir()
	ws, other := filepath.Join(base, "real", "ws"), filepath.Join(base, "real", "other")
	for name, content := range map[string]string{
		filepath.Join(ws, "pkg", "a.go"): "package pkg\n",
		filepath.Join(other, "s.txt"):    "secret\n",
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		filepath.Join(base, "alias"):  ws,
		filepath.Join(base, "parent"): filepath.Join(base, "real"),
		filepath.Join(base, "sub"):    filepath.Join(ws, "pkg"),
		filepath.Join(ws, "out"):      other,
		filepath.Join(ws, "in"):       filepath.Join(ws, "pkg"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	evalWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		evalWS = ws
	}
	for _, root := range []string{ws, filepath.Join(base, "alias"), filepath.Join(base, "parent", "ws")} {
		h := &harnessHost{workspaceRootOverride: root}
		for _, p := range []string{
			filepath.Join(root, "pkg", "a.go"),
			filepath.Join(ws, "pkg", "a.go"),
			filepath.Join(evalWS, "pkg", "a.go"),
		} {
			if res, err := h.ReadWorkspaceFile(p, 4096); err != nil || res.Path != "pkg/a.go" {
				t.Errorf("root %s: %s reads as %q, %v", root, p, res.Path, err)
			}
		}
		for _, p := range []string{
			filepath.Join(base, "alias"),
			filepath.Join(other, "s.txt"),
			filepath.Join(base, "parent", "other", "s.txt"),
			filepath.Join(base, "alias", "out", "s.txt"),
			filepath.Join(base, "alias", "in", "a.go"),
			filepath.Join(base, "sub", "a.go"),
			base + "/alias/../real/other/s.txt",
		} {
			if res, err := h.ReadWorkspaceFile(p, 4096); !errors.Is(err, treefile.ErrRefused) {
				t.Errorf("root %s: %s reads %q, %v; want it refused", root, p, strings.TrimSpace(res.Content), err)
			}
		}
	}
}

func TestHarnessHostReadWorkspaceFileAndBelowAliasRefuseUNCAndDevicePaths(t *testing.T) {
	ws := t.TempDir()
	h := &harnessHost{workspaceRootOverride: ws}
	hazardous := []string{
		"//attacker.example/share/a.go",
		`\\attacker.example\share\a.go`,
		`/\attacker.example/share/a.go`,
		`\/attacker.example\share\a.go`,
		`\\?\UNC\attacker.example\share\a.go`,
		`\\.\pipe\a.go`,
		`\??\C:\a.go`,
	}
	if runtime.GOOS == "windows" {
		hazardous = append(hazardous, "CON", "pkg/NUL.go")
	}
	for _, bad := range hazardous {
		if got := belowAlias(ws, bad); got != "" {
			t.Errorf("belowAlias(%q, %q) = %q, want empty", ws, bad, got)
		}
		if _, err := h.ReadWorkspaceFile(bad, 4096); !errors.Is(err, treefile.ErrRefused) {
			t.Errorf("ReadWorkspaceFile(%q) err = %v, want treefile.ErrRefused", bad, err)
		}
	}
}

// Windows device names are ordinary names on every other host, in a workspace
// that itself lies under a folder so named and below it.
func TestHarnessHostReadsDeviceNamesOffWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reserves these names")
	}
	base := t.TempDir()
	ws, alias := filepath.Join(base, "src", "aux", "ws"), filepath.Join(base, "alias")
	names := []string{"CON", "pkg/NUL.go", "src/aux/a.go"}
	for _, name := range names {
		full := filepath.Join(ws, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("package aux\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(ws, alias); err != nil {
		t.Fatal(err)
	}
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	h := &harnessHost{workspaceRootOverride: ws}
	for _, name := range names {
		native := filepath.FromSlash(name)
		for _, p := range []string{name, filepath.Join(ws, native)} {
			if res, err := h.ReadWorkspaceFile(p, 4096); err != nil || res.Path != name || res.Content != "package aux\n" {
				t.Errorf("ReadWorkspaceFile(%q) = %q %q, %v", p, res.Path, res.Content, err)
			}
		}
		if got := belowAlias(alias, filepath.Join(realWS, native)); got != native {
			t.Errorf("belowAlias of %q through the alias = %q", name, got)
		}
	}
}
