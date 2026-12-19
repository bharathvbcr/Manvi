package execfile

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fakeInfo struct {
	mode fs.FileMode
}

func (f fakeInfo) Name() string       { return "f" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

// What Go's os.Stat reports for every file on Windows is 0666 or 0444: a test
// of the execute bits alone refused git.exe there, which is the failure this
// package replaced in serve's PR review and manvibench's --devmap-bin.
func TestRunnableByPlatform(t *testing.T) {
	cases := []struct {
		name    string
		goos    string
		pathext string
		path    string
		mode    fs.FileMode
		want    bool
	}{
		{"windows exe without execute bits", "windows", "", `C:\\Git\\bin\\git.exe`, 0o666, true},
		{"windows upper-case extension", "windows", "", `C:\\tools\\DCGREP.EXE`, 0o444, true},
		{"windows extension from PATHEXT", "windows", ".EXE;.PS1", `C:\\x\\run.ps1`, 0o666, true},
		{"windows default PATHEXT has no ps1", "windows", "", `C:\\x\\run.ps1`, 0o666, false},
		{"windows file with no extension", "windows", "", `C:\\x\\devmap`, 0o777, false},
		{"windows directory named like a binary", "windows", "", `C:\\x\\git.exe`, fs.ModeDir | 0o777, false},
		{"unix execute bit", "linux", "", "/usr/bin/git", 0o755, true},
		{"unix owner-only execute bit", "darwin", "", "/opt/x/tool", 0o700, true},
		{"unix no execute bit", "linux", "", "/usr/bin/git", 0o644, false},
		{"unix exe extension is not enough", "linux", ".EXE", "/tmp/git.exe", 0o644, false},
		{"unix directory", "linux", "", "/usr/bin", fs.ModeDir | 0o755, false},
		{"unix symlink mode", "linux", "", "/usr/bin/x", fs.ModeSymlink | 0o777, false},
		{"unix named pipe", "linux", "", "/tmp/fifo", fs.ModeNamedPipe | 0o777, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runnableOn(tc.goos, tc.pathext, tc.path, fakeInfo{mode: tc.mode}); got != tc.want {
				t.Fatalf("runnableOn(%s, %q, %q, %v) = %v, want %v", tc.goos, tc.pathext, tc.path, tc.mode, got, tc.want)
			}
		})
	}
	if runnableOn("linux", "", "/x", nil) || runnableOn("windows", "", "x.exe", nil) {
		t.Fatal("a nil FileInfo was runnable")
	}
}

func TestExtensionsOffWindowsIsEmpty(t *testing.T) {
	if got := extensionsOn("linux", ".EXE"); got != nil {
		t.Fatalf("extensionsOn(linux) = %v, want nil", got)
	}
	got := extensionsOn("windows", " .Exe ;;.CMD")
	if len(got) != 2 || got[0] != ".exe" || got[1] != ".cmd" {
		t.Fatalf("extensionsOn(windows) = %v, want [.exe .cmd]", got)
	}
}

// The real file on this host, through os.Stat: a runnable file the platform
// made is runnable, and a plain data file is not.
func TestRunnableOnThisHost(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	if !Runnable(self, info) {
		t.Fatalf("the running test binary %s is not runnable", self)
	}
	data := filepath.Join(t.TempDir(), "data.txt")
	if err := os.WriteFile(data, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dinfo, err := os.Stat(data)
	if err != nil {
		t.Fatal(err)
	}
	if Runnable(data, dinfo) {
		t.Fatalf("a 0600 .txt file %s is runnable", data)
	}
}
