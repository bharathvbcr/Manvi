//go:build linux

package treefile

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The magic numbers fstype.go spells out are x/sys/unix's.
func TestTheLinuxMagicNumbersAreTheKernels(t *testing.T) {
	for name, pair := range map[string][2]uint64{
		"EXT4_SUPER_MAGIC":      {magicExt, unix.EXT4_SUPER_MAGIC},
		"EXT2_SUPER_MAGIC":      {magicExt, unix.EXT2_SUPER_MAGIC},
		"XFS_SUPER_MAGIC":       {magicXFS, unix.XFS_SUPER_MAGIC},
		"BTRFS_SUPER_MAGIC":     {magicBtrfs, unix.BTRFS_SUPER_MAGIC},
		"TMPFS_MAGIC":           {magicTmpfs, unix.TMPFS_MAGIC},
		"F2FS_SUPER_MAGIC":      {magicF2FS, unix.F2FS_SUPER_MAGIC},
		"NFS_SUPER_MAGIC":       {magicNFS, unix.NFS_SUPER_MAGIC},
		"SMB_SUPER_MAGIC":       {magicSMB, unix.SMB_SUPER_MAGIC},
		"CIFS_SUPER_MAGIC":      {magicCIFS, unix.CIFS_SUPER_MAGIC},
		"SMB2_SUPER_MAGIC":      {magicSMB2, unix.SMB2_SUPER_MAGIC},
		"FUSE_SUPER_MAGIC":      {magicFUSE, unix.FUSE_SUPER_MAGIC},
		"V9FS_MAGIC":            {magicV9FS, unix.V9FS_MAGIC},
		"OVERLAYFS_SUPER_MAGIC": {magicOverlay, unix.OVERLAYFS_SUPER_MAGIC},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: fstype.go has %#x, x/sys/unix %#x", name, pair[0], pair[1])
		}
	}
}
