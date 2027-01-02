package winpath

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unicode/utf16"
)

type fakeIrregularInfo struct {
	name string
}

func (f fakeIrregularInfo) Name() string       { return f.name }
func (f fakeIrregularInfo) Size() int64        { return 0 }
func (f fakeIrregularInfo) Mode() fs.FileMode  { return os.ModeIrregular | 0o755 }
func (f fakeIrregularInfo) ModTime() time.Time { return time.Time{} }
func (f fakeIrregularInfo) IsDir() bool        { return false }
func (f fakeIrregularInfo) Sys() any           { return nil }

func TestIsDriveRelative(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"C:foo", true},
		{"c:bar\\baz", true},
		{"C:", true},
		{"C:/foo", false},
		{"C:\\foo", false},
		{"/abs/path", false},
		{"rel/path", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := IsDriveRelative(tc.in); got != tc.want {
			t.Errorf("IsDriveRelative(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestIsReservedDeviceName(t *testing.T) {
	for _, reserved := range []string{
		"CON", "con", "Con.txt", "PRN", "AUX", "NUL", "nul.meta.json",
		"CONIN$", "conin$", "CONIN$.txt", "CONOUT$", "conout$::$DATA", "CLOCK$", "clock$.log",
		"COM0", "com0", "LPT0", "lpt0.txt",
		"COM\u00b9", "com\u00b2.txt", "COM\u00b3", "LPT\u00b9", "lpt\u00b2", "LPT\u00b3::$DATA",
		"COM1", "com9", "COM3.log", "LPT1", "lpt9", "LPT2.", "CON ", "AUX::$DATA",
	} {
		if !IsReservedDeviceName(reserved) {
			t.Errorf("IsReservedDeviceName(%q) = false, want true", reserved)
		}
	}
	for _, ok := range []string{
		"COM10", "LPT10", "CONSOLE", "NULL", "context.go", "aux_file.txt", "",
	} {
		if IsReservedDeviceName(ok) {
			t.Errorf("IsReservedDeviceName(%q) = true, want false", ok)
		}
	}
}

func TestHasUnsafePath(t *testing.T) {
	for _, unsafe := range []string{
		`"id_rsa."/`,
		`".git."/`,
		`".devcouncil."/`,
		`.env.`,
		`C:.env`,
		`.env::$DATA`,
		`sub/file. `,
		`sub/CON`,
		`sub/NUL.txt`,
		`"sub/file."/`,
		`""id_rsa.""/`,
	} {
		if !HasUnsafePath(unsafe) {
			t.Errorf("HasUnsafePath(%q) = false, want true", unsafe)
		}
	}
	for _, safe := range []string{
		"",
		"pkg/foo.go",
		".gitignore",
		".github/workflows/verify.yml",
		"a..b/c.txt",
		"/tmp/repo/main.go",
		`C:\Users\alice\repo\main.go`,
	} {
		if HasUnsafePath(safe) {
			t.Errorf("HasUnsafePath(%q) = true, want false", safe)
		}
	}
}

func TestNormalizeSecretMatchPath(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{".", "."},
		{"..", ".."},
		{"./.env", "./.env"},
		{"../.env::$DATA", "../.env"},
		{"/.env::$DATA", "/.env"},
		{".env::$DATA", ".env"},
		{"id_rsa:stream", "id_rsa"},
		{"server.pem.", "server.pem"},
		{"server.pem. ", "server.pem"},
		{"secrets./token", "secrets/token"},
		{`secrets.\token`, "secrets/token"},
		{`sub\dir.\.env::$DATA`, "sub/dir/.env"},
		{"notes/meeting:2026.txt", "notes/meeting"},
		{"logs/2026:01:01.txt", "logs/2026"},
		{"src/main.go", "src/main.go"},
		{"a..b/c.txt", "a..b/c.txt"},
		{"a/", "a/"},
		{"/", "/"},
	}
	for _, tc := range tests {
		if got := NormalizeSecretMatchPath(tc.in); got != tc.want {
			t.Errorf("NormalizeSecretMatchPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = NormalizeSecretMatchPath("src/internal/pkg/service.go")
	}); allocs != 0 {
		t.Errorf("NormalizeSecretMatchPath on clean path allocated %.1f times, want 0", allocs)
	}
}

func TestStripExtendedLengthPrefix(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`\\?\C:\Users\alice\.ssh`, `C:\Users\alice\.ssh`},
		{`//?/c:/Users/alice/.ssh`, `c:/Users/alice/.ssh`},
		{`\??\D:\repo\sub`, `D:\repo\sub`},
		{`\\.\C:\Users\alice\.ssh`, `C:\Users\alice\.ssh`},
		{`//./C:/Users/alice/.ssh`, `C:/Users/alice/.ssh`},
		{`\\?/C:/Users/alice/.ssh`, `C:/Users/alice/.ssh`},
		{`\??/C:/Users/alice/.ssh`, `C:/Users/alice/.ssh`},
		{`/??\C:\Users\alice\.ssh`, `C:\Users\alice\.ssh`},
		{`\\?\UNC\server\share\.ssh`, `\\server\share\.ssh`},
		{`//?/UNC/server/share/.ssh`, `//server/share/.ssh`},
		{`\\.\UNC\server\share\.ssh`, `\\server\share\.ssh`},
		{`//./UNC/server/share/.ssh`, `//server/share/.ssh`},
		{`\\?/UNC/server/share/.ssh`, `\\server/share/.ssh`},
		{`\??/UNC/server/share/.ssh`, `\\server/share/.ssh`},
		{`C:\Users\alice\.ssh`, `C:\Users\alice\.ssh`},
		{`/Users/alice/.ssh`, `/Users/alice/.ssh`},
	}
	for _, tc := range tests {
		if got := StripExtendedLengthPrefix(tc.in); got != tc.want {
			t.Errorf("StripExtendedLengthPrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := StripNamespacePrefix(tc.in); got != tc.want {
			t.Errorf("StripNamespacePrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCleanRelative(t *testing.T) {
	valid := []struct {
		in       string
		allowDot bool
		want     string
	}{
		{"pkg/a.go", false, "pkg/a.go"},
		{"pkg/a.go", true, "pkg/a.go"},
		{`pkg\sub\a.go`, false, "pkg/sub/a.go"},
		{"./pkg/a.go", false, "pkg/a.go"},
		{"pkg/sub/../a.go", false, "pkg/a.go"},
		{".", true, "."},
		{"./", true, "."},
		{"a/..", true, "."},
		{"a/b/", false, "a/b"},
	}
	for _, tc := range valid {
		got, err := CleanRelative(tc.in, tc.allowDot)
		if err != nil {
			t.Errorf("CleanRelative(%q, %v) returned error %v, want %q", tc.in, tc.allowDot, err, tc.want)
			continue
		}
		if got != tc.want {
			t.Errorf("CleanRelative(%q, %v) = %q, want %q", tc.in, tc.allowDot, got, tc.want)
		}
	}

	invalid := []struct {
		in       string
		allowDot bool
	}{
		{"", false},
		{"", true},
		{".", false},
		{"./", false},
		{"a/..", false},
		{"..", true},
		{"../escape", true},
		{`a\..\..\etc\passwd`, true},
		{`a\..\..\etc\passwd`, false},
		{"/abs/path", true},
		{`\abs\path`, true},
		{"C:foo", true},
		{"C:/foo", true},
		{`C:\foo`, true},
		{"./C:foo", true},
		{"foo.txt.", true},
		{"foo.txt:stream", true},
		{"foo.txt ", true},
		{"CONIN$", false},
		{"CONOUT$", true},
		{"CLOCK$", true},
		{"COM0", true},
		{"LPT0", true},
		{"COM\u00b9", true},
		{"sub/COM\u00b2.txt", true},
		{"sub/LPT\u00b3", false},
		{"sub/CON/../safe.txt", true},
	}
	for _, tc := range invalid {
		if got, err := CleanRelative(tc.in, tc.allowDot); err == nil {
			t.Errorf("CleanRelative(%q, %v) = (%q, nil), want error", tc.in, tc.allowDot, got)
		}
	}
}

func TestFoldPathOverlap(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"Foo.go", "foo.go", true},
		{"PKG", "pkg/a.go", true},
		{"pkg/A.go", "PKG/a.go", true},
		{"pkg", "pkg2/a.go", false},
		{"pkg/a.go", "pkg/b.go", false},
		{".", "pkg/a.go", true},
	}
	for _, tc := range tests {
		if got := FoldPathOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("FoldPathOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseReparseDataBuffer(t *testing.T) {
	buildMountPoint := func(tag uint32, target string) []byte {
		u16 := utf16.Encode([]rune(target))
		subLen := len(u16) * 2
		headerLen := 16
		if tag == ioReparseTagSymlink {
			headerLen = 20
		}
		buf := make([]byte, headerLen+subLen)
		binary.LittleEndian.PutUint32(buf[0:4], tag)
		binary.LittleEndian.PutUint16(buf[4:6], uint16(len(buf)-8))
		binary.LittleEndian.PutUint16(buf[8:10], 0)
		binary.LittleEndian.PutUint16(buf[10:12], uint16(subLen))
		for i, c := range u16 {
			binary.LittleEndian.PutUint16(buf[headerLen+i*2:headerLen+i*2+2], c)
		}
		return buf
	}

	got, err := parseReparseDataBuffer(buildMountPoint(ioReparseTagMountPoint, `\??\C:\Users\alice\outside`))
	if err != nil {
		t.Fatalf("mount point parse failed: %v", err)
	}
	if got != `C:\Users\alice\outside` {
		t.Fatalf("mount point target = %q, want %q", got, `C:\Users\alice\outside`)
	}

	gotSym, err := parseReparseDataBuffer(buildMountPoint(ioReparseTagSymlink, `\??\UNC\server\share\dir`))
	if err != nil {
		t.Fatalf("symlink parse failed: %v", err)
	}
	if gotSym != `\\server\share\dir` {
		t.Fatalf("symlink target = %q, want %q", gotSym, `\\server\share\dir`)
	}

	if _, err := parseReparseDataBuffer(buildMountPoint(0x80000017, `\??\C:\foo`)); !errors.Is(err, ErrUnresolvableReparsePoint) {
		t.Fatalf("unknown reparse tag err = %v, want ErrUnresolvableReparsePoint", err)
	}
}

func TestResolvePathHandlesIrregularJunctionAndFailsClosed(t *testing.T) {
	origLstat := lstatFunc
	origResolve := reparseResolverFunc
	t.Cleanup(func() {
		lstatFunc = origLstat
		reparseResolverFunc = origResolve
	})

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(repo, "junc")
	if err := os.Mkdir(junction, 0o750); err != nil {
		t.Fatal(err)
	}

	lstatFunc = func(p string) (os.FileInfo, error) {
		if filepath.Clean(p) == filepath.Clean(junction) {
			return fakeIrregularInfo{name: "junc"}, nil
		}
		return os.Lstat(p)
	}

	t.Run("resolves junction to target", func(t *testing.T) {
		reparseResolverFunc = func(p string) (string, error) {
			if filepath.Clean(p) == filepath.Clean(junction) {
				return outside, nil
			}
			return "", ErrUnresolvableReparsePoint
		}
		got, err := ResolvePath(junction)
		if err != nil {
			t.Fatalf("ResolvePath(%q): %v", junction, err)
		}
		if got != outside {
			t.Fatalf("ResolvePath(%q) = %q, want %q", junction, got, outside)
		}
	})

	t.Run("fails closed when irregular entry cannot be resolved", func(t *testing.T) {
		reparseResolverFunc = func(string) (string, error) {
			return "", ErrUnresolvableReparsePoint
		}
		if got, err := ResolvePath(junction); !errors.Is(err, ErrUnresolvableReparsePoint) {
			t.Fatalf("ResolvePath(%q) = (%q, %v), want ErrUnresolvableReparsePoint", junction, got, err)
		}
	})
}

func TestIsUNCOrDevicePath(t *testing.T) {
	blocked := []string{
		"//attacker.example/share/img.png",
		`\\attacker.example\share\img.png`,
		`/\attacker.example/share/img.png`,
		`\/attacker.example\share\img.png`,
		"  //attacker.example/share/img.png  ",
		`\\?\UNC\attacker.example\share\img.png`,
		`//?/UNC/attacker.example/share/img.png`,
		`\\.\UNC\attacker.example\share\img.png`,
		`\\?\C:\Windows\win.ini`,
		`\\.\PhysicalDrive0`,
		`//./pipe/secret`,
		`\??\C:\Users\alice\shot.png`,
		`/??\UNC\attacker\share\img.png`,
		`\??/C:/shot.png`,
		`///attacker/share/img.png`,
		"docs/shot\x00.png",
	}
	for _, p := range blocked {
		if !IsUNCOrDevicePath(p) {
			t.Errorf("IsUNCOrDevicePath(%q) = false, want true", p)
		}
		for _, deviceNames := range []bool{true, false} {
			if !isUNCOrDevicePath(p, deviceNames) {
				t.Errorf("isUNCOrDevicePath(%q, %v) = false, want true", p, deviceNames)
			}
		}
	}

	// Device names are refused on Windows and are ordinary names elsewhere.
	deviceNamed := []string{
		"CON",
		"NUL.png",
		`C:\dir\AUX.png`,
		"docs/COM1.jpg",
		"docs/LPT\u00b9.png",
		"src/aux",
		"src/aux/a.go",
		"/Users/alice/src/aux/shot.png",
	}
	for _, p := range deviceNamed {
		if !isUNCOrDevicePath(p, true) {
			t.Errorf("Windows rule: isUNCOrDevicePath(%q) = false, want true", p)
		}
		if isUNCOrDevicePath(p, false) {
			t.Errorf("other hosts' rule: isUNCOrDevicePath(%q) = true, want false", p)
		}
		if got, want := IsUNCOrDevicePath(p), runtime.GOOS == "windows"; got != want {
			t.Errorf("IsUNCOrDevicePath(%q) = %v on %s, want %v", p, got, runtime.GOOS, want)
		}
	}

	allowed := []string{
		"",
		"shot.png",
		"docs/screenshot.png",
		"/tmp/repo/shot.png",
		"/Users/alice/Screenshot 2026-01-01 at 12:34:56.png",
		`C:\Users\alice\Pictures\shot.png`,
		"C:/Users/alice/Pictures/shot.png",
		"console.png",
		"null_check.png",
	}
	for _, p := range allowed {
		if IsUNCOrDevicePath(p) {
			t.Errorf("IsUNCOrDevicePath(%q) = true, want false", p)
		}
	}
}

func TestStripPathADSAndTrailing(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"id_rsa.", "id_rsa"},
		{"server.pem.", "server.pem"},
		{"secrets./token", "secrets/token"},
		{".aws /credentials", ".aws/credentials"},
		{"id_rsa.::$DATA", "id_rsa"},
		{`secrets.\token.`, "secrets/token"},
		{`.aws \credentials `, ".aws/credentials"},
		{"a/id_rsa.::$DATA", "a/id_rsa"},
		{"b/.aws /credentials", "b/.aws/credentials"},
		{"./.env.", "./.env"},
		{"../id_rsa.", "../id_rsa"},
		{`C:\Users\alice\.ssh.\id_rsa.`, "C:/Users/alice/.ssh/id_rsa"},
		{"pkg/foo.go", "pkg/foo.go"},
		{".github/workflows/verify.yml", ".github/workflows/verify.yml"},
	}
	for _, tc := range tests {
		if got := StripPathADSAndTrailing(tc.in); got != tc.want {
			t.Errorf("StripPathADSAndTrailing(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
