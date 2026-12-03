//go:build windows

package treefile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// linksBufferWords sizes the answer buffer, 4 KiB: the longest single name (255
// UTF-16 units, 542 bytes with the header and the larger fixed part) several
// times over.
const (
	linksBufferWords = 512
	linksBufferBytes = linksBufferWords * 8
)

// fileIDInfoSize is sizeof(FILE_ID_INFO): VolumeSerialNumber (ULONGLONG, offset
// 0) and FileId (FILE_ID_128, offset 8)
// (https://learn.microsoft.com/en-us/windows/win32/api/winbase/ns-winbase-file_id_info).
// x/sys/windows v0.50.0 has the class (FileIdInfo) but not the structure.
const fileIDInfoSize = 24

// countNameLinks counts the file's names from the file's own list of them, read
// from the handle in one query. The Windows lookup (os.Root.Lstat) reports the
// name's identity but no count, and the handle's count is a fact about another
// moment, at which the in-tree name of a file linked outside the tree can have
// been unlinked. The list is one instant: if it shows one name, and that name's
// parent is the directory name was looked up in (same volume serial, same 128-bit
// ID), the file had no name outside the tree at that instant. A file with one
// name elsewhere is not the name (errNotThisName). named is unused: its identity
// was compared with the handle already.
//
// How the list is asked for depends on the volume (linkPolicyFor): a local FAT,
// FAT32 or exFAT drive is answered with one link and no list, because its format
// has no second names; a local NTFS drive is asked in the 128-bit class and then
// the 64-bit one; every other volume, a share named NTFS included, only in the
// 128-bit class. A volume that answers
// neither fails closed with ErrLinkListUnsupported.
//
// Residuals, accepted:
//   - Two volumes with one serial number, as a cloned virtual disk has, can hold
//     a directory with the same ID as the tree's. A file whose one name is in
//     that directory on the clone would pass the parent comparison. The clone
//     has to be mounted, which needs an administrator.
//   - Mount points and junctions inside the tree are not followed to another
//     volume: Go 1.27's os.Root opens each component with O_NOFOLLOW_ANY and
//     rejects a link whose target is absolute (os/root.go splitPathInRoot,
//     errPathEscapes), which a junction's or mount point's target always is, and
//     Child refuses an entry Lstat does not report as a directory (os
//     types_windows.go gives name-surrogate reparse points no ModeDir). That is
//     read from Go's source, not run on Windows. The anchor itself may be on a
//     mounted volume; the comparison is then within that volume.
//   - A user-mode file system (WinFsp, Dokan) installed as a fixed drive that
//     names itself FAT, FAT32 or exFAT and leaves out FILE_SUPPORTS_HARD_LINKS
//     gets the no-hard-links shortcut while its storage may have hard links. One
//     that names itself NTFS gets the 64-bit list, whose IDs it reports itself.
//     Installing either needs an administrator.
//
// Cost: one directory open and close with its ID, volume, path, volume-path and
// drive-type queries, and two to four queries on the file's handle, per
// confirmation; a SingleLink ReadFile confirms twice.
func countNameLinks(root *os.Root, f *os.File, _ fs.FileInfo, name string) (uint64, bool, error) {
	// The volume is asked about through the directory the name was looked up in,
	// not through the file: a file that was just replaced or unlinked has no path
	// left to ask GetFinalPathNameByHandleW about, and that must read as the name
	// having moved on (a retry), not as an unknown volume. The file is tied to the
	// directory's volume by its serial number.
	dir, facts, err := directoryFacts(root, filepath.Dir(filepath.FromSlash(name)))
	if err != nil {
		return 0, false, err
	}
	var (
		serial  uint32
		file    fileID
		links   uint64
		parent  fileID128
		queries error
	)
	policy := linkPolicyFor(facts.volumeFacts)
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, false, err
	}
	if err := raw.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		if queries = windows.GetVolumeInformationByHandle(h, nil, 0, &serial, nil, nil, nil, 0); queries != nil {
			queries = fmt.Errorf("asking the file's volume for its serial number: %w", queries)
			return
		}
		if serial != facts.serial || policy == policyNoHardLinks {
			return
		}
		if file, queries = handleFileID(h); queries != nil {
			return
		}
		links, parent, _, _, queries = queryLinks(h, policy)
	}); err != nil {
		return 0, false, err
	}
	switch {
	case queries != nil:
		return 0, false, queries
	case serial != facts.serial:
		// The file is not on the volume of the directory its name is in.
		return 0, true, errNotThisName
	case policy == policyNoHardLinks:
		return 1, true, nil
	case links != 1:
		return links, true, nil
	case dir.volume != file.volume || dir.id != parent:
		return 0, true, errNotThisName
	}
	return 1, true, nil
}

// fileSystemNameUnits is the size of the file system name buffer
// GetVolumeInformationByHandleW fills, MAX_PATH+1 as its documentation gives.
const fileSystemNameUnits = windows.MAX_PATH + 1

// windowsVolume is volumeFacts with the volume's 32-bit serial number, which ties
// a file to the volume a directory's facts were read from.
type windowsVolume struct {
	volumeFacts
	serial uint32
}

// volumeOf reads the facts linkPolicyFor decides on for the volume h is on. h
// should be a handle with a path (a directory the caller holds): localDrive asks
// for it.
func volumeOf(h windows.Handle) (windowsVolume, error) {
	var flags, serial uint32
	var name [fileSystemNameUnits]uint16
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, &serial, nil, &flags, &name[0], fileSystemNameUnits); err != nil {
		return windowsVolume{}, fmt.Errorf("asking the volume what it is: %w", err)
	}
	return windowsVolume{
		volumeFacts: volumeFacts{
			fileSystem: windows.UTF16ToString(name[:]),
			hardLinks:  flags&windows.FILE_SUPPORTS_HARD_LINKS != 0,
			local:      localDrive(h),
		},
		serial: serial,
	}, nil
}

// Flags for GetFinalPathNameByHandleW
// (https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-getfinalpathnamebyhandlew):
// FILE_NAME_NORMALIZED (0) with VOLUME_NAME_DOS (0), the path with its drive
// letter or UNC share. x/sys/windows v0.50.0 has neither constant.
const finalPathDOS = 0

// localDrive reports whether h is on a local drive: GetDriveTypeW, on the volume
// root GetVolumePathNameW finds for h's final path, says DRIVE_FIXED or
// DRIVE_REMOVABLE. A share (\\server\share, \\wsl.localhost\...) is
// DRIVE_REMOTE. Anything that cannot be answered is not local, which only takes
// away the FAT shortcut and the 64-bit list: the 128-bit list is asked for
// instead.
func localDrive(h windows.Handle) bool {
	path, ok := finalPath(h)
	if !ok {
		return false
	}
	// The volume path is a prefix of the path, with at most a backslash added, so
	// the path's own length and two more units always hold it.
	volume := make([]uint16, len(path)+2)
	if err := windows.GetVolumePathName(&path[0], &volume[0], uint32(len(volume))); err != nil { // #nosec G115 -- len(path) is at most MAX_LONG_PATH units (finalPath)
		return false
	}
	switch windows.GetDriveType(&volume[0]) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
		return true
	default:
		return false
	}
}

// finalPath is h's final path, NUL-terminated, from GetFinalPathNameByHandleW. It
// starts with a MAX_PATH+1 buffer and grows to the size the call asks for, which
// it reports as a return value at least the buffer's length (or as
// ERROR_INSUFFICIENT_BUFFER), up to MAX_LONG_PATH units and a few attempts, since
// the path can change between calls.
func finalPath(h windows.Handle) ([]uint16, bool) {
	size := uint32(windows.MAX_PATH + 1)
	for range 4 {
		buf := make([]uint16, size)
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], size, finalPathDOS)
		switch {
		case errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER):
			size *= 2
		case err != nil || n == 0:
			return nil, false
		case n < size:
			return buf[:n+1], true
		default:
			size = n + 1
		}
		if size > windows.MAX_LONG_PATH {
			return nil, false
		}
	}
	return nil, false
}

// fileID is a file's FILE_ID_INFO: its volume's serial number and its 128-bit ID.
type fileID struct {
	volume uint64
	id     fileID128
}

// handleFileID reads FILE_ID_INFO for h.
func handleFileID(h windows.Handle) (fileID, error) {
	// [3]uint64 for FILE_ID_INFO's 8-byte alignment, which the call checks.
	var words [fileIDInfoSize / 8]uint64
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), fileIDInfoSize) // #nosec G103 -- a byte view of words, which outlives the call
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, &buf[0], fileIDInfoSize); err != nil {
		return fileID{}, fmt.Errorf("reading the file ID: %w", err)
	}
	var id fileID
	id.volume = binary.LittleEndian.Uint64(buf[0:8])
	copy(id.id[:], buf[8:24])
	return id, nil
}

// directoryFacts is the FILE_ID_INFO of the directory dir below root and the
// facts of the volume it is on. os.Root opens it sharing read, write and delete
// (Go's internal/syscall/windows Openat), so this brief open blocks no rename or
// removal of the directory. A directory that is not there is a failure to look
// the name up, not the file's absence: it must not read as fs.ErrNotExist for the
// file.
func directoryFacts(root *os.Root, dir string) (fileID, windowsVolume, error) {
	d, err := root.Open(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Not wrapped: the directory's absence is a failed lookup of the name, and
			// wrapping it would let it read as fs.ErrNotExist for the file.
			return fileID{}, windowsVolume{}, fmt.Errorf("looking up the directory %q of the name: %s", dir, err.Error())
		}
		return fileID{}, windowsVolume{}, fmt.Errorf("looking up the directory %q of the name: %w", dir, err)
	}
	var (
		id      fileID
		volume  windowsVolume
		idErr   error
		infoErr error
	)
	raw, err := d.SyscallConn()
	if err == nil {
		err = raw.Control(func(fd uintptr) {
			h := windows.Handle(fd)
			if id, idErr = handleFileID(h); idErr == nil {
				volume, infoErr = volumeOf(h)
			}
		})
	}
	if err = errors.Join(err, idErr, infoErr, d.Close()); err != nil {
		return fileID{}, windowsVolume{}, fmt.Errorf("identifying the directory %q: %w", dir, err)
	}
	return id, volume, nil
}

// queryLinks lists the names of the file h in one query (see linkList), in the
// classes policy allows, in order: FileHardLinkFullIdInformation first and, for
// a local NTFS drive only, FileHardLinkInformation where the file system rejects
// the first as a class it does not answer. x/sys/windows v0.50.0 has
// neither class constant; they are linkLayout.class. layout is the answer that
// was read and overflow whether it did not fit, for a test to see both.
func queryLinks(h windows.Handle, policy linkPolicy) (n uint64, parent fileID128, layout linkLayout, overflow bool, err error) {
	// []uint64 for the 8-byte alignment the answer needs: the I/O manager refuses a
	// buffer misaligned for the class.
	words := make([]uint64, linksBufferWords)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), linksBufferBytes) // #nosec G103 -- a byte view of words, which outlives the call
	layouts := policy.layouts()
	if len(layouts) == 0 {
		return 0, parent, layout, false, fmt.Errorf("treefile: no way to list a file's names under link policy %d", policy)
	}
	var rejected []error
	for _, layout = range layouts {
		var iosb windows.IO_STATUS_BLOCK
		status := windows.NtQueryInformationFile(h, &iosb, &buf[0], linksBufferBytes, layout.class)
		switch {
		case errors.Is(status, windows.STATUS_BUFFER_OVERFLOW):
			overflow = true
		case unanswered(status):
			rejected = append(rejected, fmt.Errorf("class %d: %w", layout.class, status))
			continue
		case status != nil:
			return 0, parent, layout, false, fmt.Errorf("listing the file's names (class %d): %w", layout.class, status)
		}
		n, parent, err = linkList(layout, buf, uint64(iosb.Information), overflow)
		return n, parent, layout, overflow, err
	}
	return 0, parent, layout, false, fmt.Errorf("%w (%w)", ErrLinkListUnsupported, errors.Join(rejected...))
}

// unanswered is a status by which a file system says it does not answer an
// information class, rather than that the query failed.
func unanswered(status error) bool {
	return errors.Is(status, windows.STATUS_INVALID_INFO_CLASS) ||
		errors.Is(status, windows.STATUS_NOT_IMPLEMENTED) ||
		errors.Is(status, windows.STATUS_NOT_SUPPORTED) ||
		errors.Is(status, windows.STATUS_INVALID_PARAMETER)
}
