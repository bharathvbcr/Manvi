package treefile

import (
	"errors"
	"fmt"
)

// Linux file-system magic numbers, the f_type statfs(2) reports, as
// include/uapi/linux/magic.h defines them and golang.org/x/sys/unix names them
// (EXT4_SUPER_MAGIC, XFS_SUPER_MAGIC, ...); fstype_linux_test.go holds the two
// equal. They are here rather than taken from x/sys/unix so that the decision
// below, and its table test, build on every platform.
const (
	magicExt     = 0xef53 // ext2, ext3 and ext4 share one
	magicXFS     = 0x58465342
	magicBtrfs   = 0x9123683e
	magicTmpfs   = 0x01021994
	magicF2FS    = 0xf2f52010
	magicNFS     = 0x6969
	magicSMB     = 0x517b
	magicCIFS    = 0xff534d42
	magicSMB2    = 0xfe534d42
	magicFUSE    = 0x65735546
	magicV9FS    = 0x01021997 // 9p, which WSL 2 mounts Windows drives (/mnt/c) through
	magicOverlay = 0x794c7630
)

// linuxFileSystemNames names the Linux file systems a single-link read is asked
// about, the ones it allows and the common ones it refuses, so a refusal can say
// which it met.
var linuxFileSystemNames = map[uint32]string{
	magicExt:     "ext2/ext3/ext4",
	magicXFS:     "xfs",
	magicBtrfs:   "btrfs",
	magicTmpfs:   "tmpfs",
	magicF2FS:    "f2fs",
	magicNFS:     "nfs",
	magicSMB:     "smb",
	magicCIFS:    "cifs",
	magicSMB2:    "smb2",
	magicFUSE:    "fuse",
	magicV9FS:    "9p",
	magicOverlay: "overlay",
}

// linuxFileSystemName names the Linux file system whose statfs f_type is magic.
func linuxFileSystemName(magic uint32) string {
	if name, ok := linuxFileSystemNames[magic]; ok {
		return name
	}
	return fmt.Sprintf("unrecognised (statfs type %#x)", magic)
}

// singleLinkFileSystemAllowed reports whether a single-link read can be
// confirmed on the file system named name (as handleFileSystem names it) on
// goos. It allows only file systems on which the name's confirmation is known
// to see an unlink between the lookup and its count, and refuses every other,
// the way Windows refuses a volume whose list of names it cannot trust
// (linkPolicyFor):
//
//   - darwin (and ios): apfs only. The guarantee there is the change-time
//     bracket in confirmNamed, and APFS keeps change times in nanoseconds; HFS+
//     keeps whole seconds, and FAT, exFAT, SMB, NFS and FUSE volumes give no
//     assurance either way, so the bracket is blind on them.
//   - linux (and android): the local file systems ext2/ext3/ext4, xfs, btrfs,
//     tmpfs and f2fs. The guarantee there is handleStillNamed, which asks the
//     kernel's own directory entry the handle was opened through, through the
//     dentry cache those file systems use; the change-time bracket is only a
//     backstop, because a Linux change time can be as coarse as a scheduler tick.
//     Network and user-space file systems (nfs, cifs, smb2, fuse), 9p (WSL 2's
//     /mnt/c) and overlay are refused: their lookups can be answered by a server,
//     a daemon or another layer, and nothing here has verified that an unlinked
//     entry is never found again through them.
//   - every other unix: none, since neither guarantee has been verified there.
func singleLinkFileSystemAllowed(goos, name string) bool {
	switch goos {
	case "darwin", "ios":
		return name == "apfs"
	case "linux", "android":
		switch name {
		case "ext2/ext3/ext4", "xfs", "btrfs", "tmpfs", "f2fs":
			return true
		}
	}
	return false
}

// unsupportedFileSystem is the refusal of a single-link read on a file system
// singleLinkFileSystemAllowed does not allow. It wraps errors.ErrUnsupported, as
// errNoNameLinkCount does: the file is not refused for what it is, the platform
// cannot confirm it.
func unsupportedFileSystem(goos, name string) error {
	if name == "" {
		return fmt.Errorf("treefile: a single-link read is not offered on %s, where no file system is known to let a name's links be confirmed with its lookup: %w", goos, errors.ErrUnsupported)
	}
	return fmt.Errorf("treefile: a single-link read is not offered on a %s file system on %s, where a name's links cannot be confirmed with its lookup: %w", name, goos, errors.ErrUnsupported)
}
