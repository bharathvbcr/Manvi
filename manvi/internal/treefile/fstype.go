package treefile

import (
	"errors"
	"fmt"
	"slices"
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
	return slices.Contains(singleLinkFileSystems(goos), name)
}

// singleLinkFileSystems is the allow-list singleLinkFileSystemAllowed decides
// by, for goos, in the names handleFileSystem gives; a GOOS that is not here
// allows none. Each call gives a slice of its own, so no caller can add to what
// the decision allows.
func singleLinkFileSystems(goos string) []string {
	switch goos {
	case "darwin", "ios":
		return []string{"apfs"}
	case "linux", "android":
		return []string{"ext2/ext3/ext4", "xfs", "btrfs", "tmpfs", "f2fs"}
	}
	return nil
}

// ErrUnsupportedFileSystem marks a single-link read that was not made because
// the file system holding the file cannot confirm that the file's one link is
// its in-tree name (singleLinkFileSystemAllowed, and on Windows a volume that
// does not list a file's names). It is neither a verified read nor a link
// detected (ErrRefused): nothing was found wrong with the file, its single link
// could not be proven there. It wraps errors.ErrUnsupported. The error a read
// returns for it is an *UnsupportedFileSystemError.
var ErrUnsupportedFileSystem = fmt.Errorf("treefile: the file system cannot confirm a single-link read: %w", errors.ErrUnsupported)

// ErrFileSystemUnknown marks a single-link read or publish that could not ask
// which file system holds the file (fstatfs failed): its single link could not
// be verified, which is neither a link detected nor a file system known to be
// unsupported. The platform's error is wrapped beside it.
var ErrFileSystemUnknown = errors.New("could not ask which file system holds it")

// UnsupportedFileSystemError is a single-link read refused, for safety, on a
// file system that cannot confirm it. errors.Is matches it to
// ErrUnsupportedFileSystem and errors.ErrUnsupported, never to ErrRefused.
type UnsupportedFileSystemError struct {
	// Path is the file that was not read.
	Path string
	// FileSystem names the file system, as the platform reports it; empty where
	// it was not asked, because no file system on Platform is supported.
	FileSystem string
	// Platform is the GOOS the read ran on.
	Platform string
	// NotLocal is a Windows volume known not to be a local drive, which is
	// refused whatever file system it reports (see linkPolicyFor).
	NotLocal bool
	// OnWrite is a refusal that happened on a write (PublishOptions.SingleLink):
	// nothing was published. Without it the refusal was of a read.
	OnWrite bool
	// Cause is what the platform answered, where there was more than the name of
	// the file system (on Windows, ErrLinkListUnsupported); nil otherwise.
	Cause error
}

func (e *UnsupportedFileSystemError) Error() string {
	where := fmt.Sprintf("on a %s file system (%s)", e.FileSystem, e.Platform)
	switch {
	case e.NotLocal && e.FileSystem == "":
		where = fmt.Sprintf("on a volume that is not a local drive, which did not name its file system (%s)", e.Platform)
	case e.NotLocal:
		where = fmt.Sprintf("on a volume that is not a local drive, which reports %s (%s)", e.FileSystem, e.Platform)
	case e.FileSystem == "":
		where = "on " + e.Platform + ", where no file system is supported"
	}
	did := "was not read"
	if e.OnWrite {
		did = "was not written, because it could not be read back"
	}
	msg := fmt.Sprintf("treefile: %s %s. This is a safety refusal, not a bad or corrupt file: it is %s, "+
		"where it cannot be confirmed that the file's only link is its name in the tree, so a hard link to a file "+
		"outside the tree cannot be ruled out. Move the artifact store or checkout to a supported file system: %s",
		quotePath(e.Path, separatorOn(e.Platform)), did, where, supportedFileSystems(e.Platform))
	if e.Cause != nil {
		msg += " (" + e.Cause.Error() + ")"
	}
	return msg
}

// separatorOn is the path separator of the platform goos, whose path a refusal
// names (Path is a path on Platform, the GOOS the read ran on).
func separatorOn(goos string) rune {
	if goos == "windows" {
		return '\\'
	}
	return '/'
}

// Unwrap gives ErrUnsupportedFileSystem, and the platform's own answer where
// there is one.
func (e *UnsupportedFileSystemError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrUnsupportedFileSystem}
	}
	return []error{ErrUnsupportedFileSystem, e.Cause}
}

// supportedFileSystems lists, for a refusal's remedy, the file systems a
// single-link read is offered on.
func supportedFileSystems(goos string) string {
	const unix = "APFS on macOS; ext2/ext3/ext4, xfs, btrfs, tmpfs or f2fs on Linux"
	switch goos {
	case "darwin", "ios":
		return "APFS"
	case "linux", "android":
		return "ext2/ext3/ext4, xfs, btrfs, tmpfs or f2fs"
	case "windows":
		return "a local NTFS drive, or a local FAT, FAT32 or exFAT drive"
	}
	return "none on " + goos + " yet (" + unix + ")"
}
