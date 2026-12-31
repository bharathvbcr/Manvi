package treefile

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func TestSingleLinkFileSystemAllowedOnlyWhereTheConfirmationHolds(t *testing.T) {
	for _, c := range []struct {
		goos, name string
		want       bool
	}{
		{"darwin", "apfs", true},
		{"ios", "apfs", true},
		{"darwin", "hfs", false},
		{"darwin", "msdos", false},
		{"darwin", "exfat", false},
		{"darwin", "smbfs", false},
		{"darwin", "nfs", false},
		{"darwin", "macfuse", false},
		{"darwin", "", false},
		{"darwin", "APFS", false},
		{"darwin", "ext2/ext3/ext4", false},
		{"linux", "ext2/ext3/ext4", true},
		{"linux", "xfs", true},
		{"linux", "btrfs", true},
		{"linux", "tmpfs", true},
		{"linux", "f2fs", true},
		{"android", "ext2/ext3/ext4", true},
		{"android", "f2fs", true},
		{"linux", "nfs", false},
		{"linux", "cifs", false},
		{"linux", "smb", false},
		{"linux", "smb2", false},
		{"linux", "fuse", false},
		{"linux", "9p", false},
		{"linux", "overlay", false},
		{"linux", "apfs", false},
		{"linux", linuxFileSystemName(0x12345678), false},
		{"linux", "", false},
		{"freebsd", "ufs", false},
		{"freebsd", "zfs", false},
		{"netbsd", "ffs", false},
		{"openbsd", "ffs", false},
		{"dragonfly", "hammer2", false},
		{"illumos", "zfs", false},
		{"solaris", "zfs", false},
		{"aix", "jfs2", false},
		{"windows", "NTFS", false},
		{"freebsd", "", false},
	} {
		if got := singleLinkFileSystemAllowed(c.goos, c.name); got != c.want {
			t.Errorf("singleLinkFileSystemAllowed(%q, %q) = %v, want %v", c.goos, c.name, got, c.want)
		}
	}
}

func TestLinuxFileSystemsAreNamedFromTheirMagic(t *testing.T) {
	for magic, want := range map[uint32]string{
		0xef53:     "ext2/ext3/ext4",
		0x58465342: "xfs",
		0x9123683e: "btrfs",
		0x01021994: "tmpfs",
		0xf2f52010: "f2fs",
		0x6969:     "nfs",
		0x517b:     "smb",
		0xff534d42: "cifs",
		0xfe534d42: "smb2",
		0x65735546: "fuse",
		0x01021997: "9p",
		0x794c7630: "overlay",
	} {
		if got := linuxFileSystemName(magic); got != want {
			t.Errorf("linuxFileSystemName(%#x) = %q, want %q", magic, got, want)
		}
	}
	if got := linuxFileSystemName(0x2fc12fc1); !strings.Contains(got, "0x2fc12fc1") || singleLinkFileSystemAllowed("linux", got) {
		t.Errorf("an unknown magic is named %q; want it named by its number and refused", got)
	}
}

func TestARefusedFileSystemIsUnsupportedAndNamed(t *testing.T) {
	err := error(&UnsupportedFileSystemError{Path: "/store/plan.md", FileSystem: "nfs", Platform: "linux"})
	if !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupportedFileSystem) {
		t.Fatalf("%v: want ErrUnsupportedFileSystem and errors.ErrUnsupported", err)
	}
	if errors.Is(err, ErrRefused) || errors.Is(err, ErrUnstable) {
		t.Fatalf("%v: want neither a refusal of the file nor a race", err)
	}
	for _, want := range []string{"/store/plan.md", "nfs", "linux", "safety refusal", "not a bad or corrupt file",
		"Move the artifact store or checkout", "ext2/ext3/ext4, xfs, btrfs, tmpfs or f2fs"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%v: want %q in it", err, want)
		}
	}
	// On a platform where no file system is asked about, the platform is named
	// instead, and the remedy says where single-link reads are offered.
	other := &UnsupportedFileSystemError{Path: "/store/plan.md", Platform: "freebsd"}
	if !errors.Is(other, ErrUnsupportedFileSystem) || !strings.Contains(other.Error(), "freebsd") || !strings.Contains(other.Error(), "APFS on macOS") {
		t.Fatalf("%v: want it unsupported, naming the platform and where reads are offered", other)
	}
	// What the platform answered stays matchable.
	cause := errors.New("the volume did not list the file's names")
	win := &UnsupportedFileSystemError{Path: "C:\\store\\plan.md", FileSystem: "FAT32", Platform: "windows", Cause: cause}
	if !errors.Is(win, cause) || !errors.Is(win, ErrUnsupportedFileSystem) || !strings.Contains(win.Error(), "NTFS") {
		t.Fatalf("%v: want its cause kept and the Windows remedy given", win)
	}
	// A volume that is not a local drive is said to be one, whatever it reports.
	remote := &UnsupportedFileSystemError{Path: "S:\\plan.md", FileSystem: "NTFS", Platform: "windows", NotLocal: true}
	if m := remote.Error(); !strings.Contains(m, "not a local drive") || strings.Contains(m, "on a NTFS file system") {
		t.Fatalf("%v: want the volume called not local, not an NTFS file system", m)
	}
	// A Windows path is named as a Windows user reads it, separators undoubled;
	// a unix path is quoted as %q quotes it.
	winPath := &UnsupportedFileSystemError{Path: `C:\Users\RUNNER~1\store\plan.md`, FileSystem: "FAT32", Platform: "windows"}
	if m := winPath.Error(); !strings.Contains(m, `treefile: "C:\Users\RUNNER~1\store\plan.md" was not read.`) || strings.Contains(m, `C:\\`) {
		t.Fatalf("%v: want the Windows path quoted with its separators as they are", m)
	}
	unixPath := &UnsupportedFileSystemError{Path: "/store/a\\b.md", FileSystem: "nfs", Platform: "linux"}
	if m := unixPath.Error(); !strings.Contains(m, "treefile: "+strconv.Quote("/store/a\\b.md")+" was not read.") {
		t.Fatalf("%v: want the unix path quoted as strconv.Quote quotes it", m)
	}
	// No refusal renders an empty file-system name, whatever was left unset.
	for _, notLocal := range []bool{false, true} {
		for _, platform := range []string{"windows", "linux", "freebsd"} {
			m := (&UnsupportedFileSystemError{Path: "p", Platform: platform, NotLocal: notLocal}).Error()
			if strings.Contains(m, "reports  ") || strings.Contains(m, "reports (") || strings.Contains(m, "a  file") || strings.Contains(m, "on a  ") {
				t.Fatalf("NotLocal=%v on %s: %q renders an empty file-system name", notLocal, platform, m)
			}
		}
	}
	// A refused write says it was not written, a refused read that it was not read.
	if w := (&UnsupportedFileSystemError{Path: "/s/p", FileSystem: "nfs", Platform: "linux", OnWrite: true}).Error(); !strings.Contains(w, "was not written") || strings.Contains(w, "was not read.") {
		t.Fatalf("%v: want it worded as a write", w)
	}
	var typed *UnsupportedFileSystemError
	if wrapped := fmt.Errorf("artifacts: %w", err); !errors.As(wrapped, &typed) || typed.FileSystem != "nfs" {
		t.Fatalf("errors.As through a wrap = %v, %+v", wrapped, typed)
	}
}

// QuotePath leaves a Windows path's separators as they are, and falls back to
// "escaped:" + strconv.Quote, which never collides with raw-backslash outputs,
// whenever anything else in the path would need escaping; on a slash platform
// it is strconv.Quote.
func TestQuotePathReadsAsThePlatformsOwnPath(t *testing.T) {
	for _, c := range []struct {
		path string
		sep  rune
		want string
	}{
		{`C:\Users\x\artifacts`, '\\', `"C:\Users\x\artifacts"`},
		{`\\server\share\a b`, '\\', `"\\server\share\a b"`},
		{"C:\\a\nb", '\\', "escaped:" + strconv.Quote("C:\\a\nb")},
		{"C:\\a\"b", '\\', "escaped:" + strconv.Quote("C:\\a\"b")},
		{"C:\\a\u202eb", '\\', "escaped:" + strconv.Quote("C:\\a\u202eb")},
		{"/home/u/a\\b", '/', strconv.Quote("/home/u/a\\b")},
		{"/home/u/a\nb", '/', strconv.Quote("/home/u/a\nb")},
	} {
		if got := quotePath(c.path, c.sep); got != c.want {
			t.Errorf("quotePath(%q, %q) = %s; want %s", c.path, c.sep, got, c.want)
		}
	}
	if got, want := QuotePath("x"), `"x"`; got != want {
		t.Errorf("QuotePath(x) = %s; want %s", got, want)
	}
}

// The allow-list is given out by value: a caller that edits what it was given
// does not change what is allowed.
func TestSingleLinkFileSystemsCannotBeEditedByACaller(t *testing.T) {
	given := singleLinkFileSystems("linux")
	if len(given) == 0 {
		t.Fatal("linux has no allowed file systems, so this proves nothing")
	}
	given[0] = "nfs"
	_ = append(given, "fuse")
	if singleLinkFileSystemAllowed("linux", "nfs") || singleLinkFileSystemAllowed("linux", "fuse") || !singleLinkFileSystemAllowed("linux", "ext2/ext3/ext4") {
		t.Fatalf("a caller's edit changed the allow-list: %q", singleLinkFileSystems("linux"))
	}
}

func TestQuotePathWindowsDoesNotCollideAcrossBranches(t *testing.T) {
	for _, pair := range []struct {
		name    string
		raw     string
		escaped string
	}{
		{"newline", `a\nb`, "a\nb"},
		{"drive_newline", `C:\\a\nb`, "C:\\a\nb"},
		{"escape_named_folder", `C:\u202e`, "C:\u202e"},
		{"share_bell", `\\server\a`, "\\\\server\a"},
		{"drive_bidi", `C:\\a\u202eb`, "C:\\a\u202eb"},
		{"invalid_utf8", `a\xffb`, "a\xffb"},
		{"drive_invalid_utf8", `C:\\a\xffb`, "C:\\a\xffb"},
	} {
		t.Run(pair.name, func(t *testing.T) {
			if pair.raw == pair.escaped {
				t.Fatalf("test inputs must be distinct: %q", pair.raw)
			}
			gotRaw := quotePath(pair.raw, '\\')
			gotEscaped := quotePath(pair.escaped, '\\')
			if wantRaw := `"` + pair.raw + `"`; gotRaw != wantRaw {
				t.Errorf("quotePath(%q, '\\\\') = %s; want %s", pair.raw, gotRaw, wantRaw)
			}
			if wantEscaped := "escaped:" + strconv.Quote(pair.escaped); gotEscaped != wantEscaped {
				t.Errorf("quotePath(%q, '\\\\') = %s; want %s", pair.escaped, gotEscaped, wantEscaped)
			}
			if gotRaw == gotEscaped {
				t.Errorf("quotePath(%q, '\\\\') and quotePath(%q, '\\\\') collided at %s", pair.raw, pair.escaped, gotRaw)
			}
		})
	}
}
