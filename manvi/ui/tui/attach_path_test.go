package tui

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// A terminal that is dropped a file types its path as a shell would need it.
func TestAttachReadsPathsAsAShellWouldWriteThem(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	data := makeMultimodalTestPNG(t, 8, 8)
	for _, p := range []string{filepath.Join(home, "s.png"), filepath.Join(root, "Screen Shot (1).png"), filepath.Join(root, "~", "t.png")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	slashed := filepath.ToSlash(root)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	paths := []string{
		"~/s.png", "~/t.png", "Screen Shot (1).png", `"Screen Shot (1).png"`,
		"file://" + slashed + "/Screen%20Shot%20(1).png", "file://localhost" + slashed + "/Screen%20Shot%20(1).png",
	}
	if runtime.GOOS != "windows" {
		paths = append(paths, `Screen\ Shot\ \(1\).png`, strings.ReplaceAll(root, " ", `\ `)+`/Screen\ Shot\ \(1\).png`)
	}
	for _, arg := range paths {
		a := NewApp(Dark(), &stubHost{})
		a.Theme.WorkspaceRoot = root
		v := a.AddSession("S1", "main")
		if v == nil {
			t.Fatal("no session")
		}
		a.runAttachCommand(v, arg)
		if n := len(v.Prompt.InspectImages()); n != 1 {
			t.Errorf("/attach %s attached %d images: %s", arg, n, a.notice)
		}
	}
	for _, arg := range []string{"file://elsewhere" + slashed + "/Screen%20Shot%20(1).png", "~/none.png", `no\ ne.png`} {
		a := NewApp(Dark(), &stubHost{})
		a.Theme.WorkspaceRoot = root
		v := a.AddSession("S1", "main")
		if v == nil {
			t.Fatal("no session")
		}
		a.runAttachCommand(v, arg)
		if len(v.Prompt.InspectImages()) != 0 || !strings.Contains(a.notice, "cannot attach image") {
			t.Errorf("/attach %s said %q", arg, a.notice)
		}
	}
}

func TestAttachAndShellPathRejectUNCDeviceAndFourSlashFileURLs(t *testing.T) {
	root := t.TempDir()
	hazardous := []string{
		"//attacker.example/share/img.png",
		`\\attacker.example\share\img.png`,
		`/\attacker.example/share/img.png`,
		`\/attacker.example\share\img.png`,
		`\\?\UNC\attacker.example\share\img.png`,
		`\\.\pipe\img.png`,
		`\??\C:\img.png`,
		"file:////attacker.example/share/img.png",
		"file://localhost//attacker.example/share/img.png",
		`file:///\\attacker.example\share\img.png`,
		"file:///%5c%5cattacker.example/share/img.png",
		"file:///?/UNC/attacker.example/share/img.png",
	}
	// A Windows device name is an ordinary file name on every other host.
	if runtime.GOOS == "windows" {
		hazardous = append(hazardous, "CON.png")
	} else {
		if err := os.WriteFile(filepath.Join(root, "CON.png"), makeMultimodalTestPNG(t, 8, 8), 0o600); err != nil {
			t.Fatal(err)
		}
		a := NewApp(Dark(), &stubHost{})
		a.Theme.WorkspaceRoot = root
		v := a.AddSession("S1", "main")
		if v == nil {
			t.Fatal("no session")
		}
		a.runAttachCommand(v, "CON.png")
		if n := len(v.Prompt.InspectImages()); n != 1 {
			t.Errorf("/attach CON.png attached %d images: %s", n, a.notice)
		}
	}
	for _, raw := range hazardous {
		if got := shellPath(raw); got != raw {
			t.Errorf("shellPath(%q) = %q, want unchanged (refused)", raw, got)
		}
		a := NewApp(Dark(), &stubHost{})
		a.Theme.WorkspaceRoot = root
		probed := false
		a.openImage = func(path string) (ui.ImageAttachment, error) {
			probed = true
			return ui.ImageAttachment{}, os.ErrNotExist
		}
		v := a.AddSession("S1", "main")
		if v == nil {
			t.Fatal("no session")
		}
		a.runAttachCommand(v, raw)
		if probed {
			t.Errorf("/attach %q called openImage before lexical refusal", raw)
		}
		if len(v.Prompt.InspectImages()) != 0 || !strings.Contains(a.notice, "cannot attach image") {
			t.Errorf("/attach %q said %q", raw, a.notice)
		}
	}
}
