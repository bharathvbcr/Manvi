package treefile

import (
	"errors"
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
	err := unsupportedFileSystem("linux", "nfs")
	if !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, ErrRefused) || errors.Is(err, ErrUnstable) {
		t.Fatalf("%v: want unsupported, neither a refusal of the file nor a race", err)
	}
	if !strings.Contains(err.Error(), "nfs") || !strings.Contains(err.Error(), "linux") {
		t.Fatalf("%v: want the file system and the platform named", err)
	}
	if err := unsupportedFileSystem("freebsd", ""); !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "freebsd") {
		t.Fatalf("%v: want unsupported, naming the platform", err)
	}
}
