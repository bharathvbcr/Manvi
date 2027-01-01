//go:build windows

package treefile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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
//   - The anchor itself may be on a mounted volume; the comparison is then
//     within that volume. Junctions (and mount points, which are the same kind of
//     reparse point) inside the tree are not followed, which is no longer a
//     residual but a tested guarantee: TestAJunctionInTheTreeIsNeverADirectory
//     makes one on Windows CI and requires ReadFile, Check, Child and os.Root
//     itself to refuse a name through it.
//   - A user-mode file system (WinFsp, Dokan) installed as a fixed drive that
//     names itself FAT, FAT32 or exFAT and leaves out FILE_SUPPORTS_HARD_LINKS
//     gets the no-hard-links shortcut while its storage may have hard links. One
//     that names itself NTFS gets the 64-bit list, whose IDs it reports itself.
//     Installing either needs an administrator.
//
// Cost: one directory open and close with its ID, volume, path, volume-path and
// drive-type queries, and three to five queries on the file's handle, per
// confirmation; a SingleLink ReadFile confirms twice.
func countNameLinks(root *os.Root, f *os.File, _ fs.FileInfo, name string) (uint64, bool, error) {
	// Only whether the volume is local is borrowed from the directory the name was
	// looked up in, because only that needs a path, and a file that was just
	// replaced or unlinked has no path left to ask about (which must read as the
	// name having moved on, a retry, not as an unknown volume). Everything else is
	// the file's own volume's answer, and the file is tied to the directory's
	// volume by both serial numbers before the borrowed fact is used.
	dir, err := directoryFacts(root, filepath.Dir(filepath.FromSlash(name)))
	if err != nil {
		return 0, false, err
	}
	var (
		facts   volumeFacts
		serial  uint32
		file    fileID
		policy  linkPolicy
		links   uint64
		parent  fileID128
		queries error
	)
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, false, err
	}
	if err := raw.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		if facts, serial, queries = fileVolume(h); queries != nil {
			return
		}
		if file, queries = handleFileID(h); queries != nil {
			return
		}
		if serial != dir.serial || file.volume != dir.id.volume {
			return
		}
		if policy, queries = policyFor(facts, dir.local, dir.localErr); queries != nil || policy == policyNoHardLinks {
			return
		}
		links, parent, _, _, queries = queryLinks(h, policy)
	}); err != nil {
		return 0, false, err
	}
	switch {
	case errors.Is(queries, ErrLinkListUnsupported):
		return 0, false, &UnsupportedFileSystemError{
			Path:       filepath.Join(root.Name(), filepath.FromSlash(name)),
			FileSystem: facts.fileSystem,
			Platform:   "windows",
			NotLocal:   dir.localErr == nil && !dir.local,
			Cause:      queries,
		}
	case queries != nil:
		return 0, false, queries
	case serial != dir.serial || file.volume != dir.id.volume:
		// The file is not on the volume of the directory its name is in.
		return 0, true, errNotThisName
	case policy == policyNoHardLinks:
		return 1, true, nil
	case links != 1:
		return links, true, nil
	case dir.id.id != parent:
		return 0, true, errNotThisName
	}
	return 1, true, nil
}

// fileSystemNameUnits is the size of the file system name buffer
// GetVolumeInformationByHandleW fills, MAX_PATH+1 as its documentation gives.
const fileSystemNameUnits = windows.MAX_PATH + 1

// fileVolume is what the volume h is on says about itself, from h alone (no path
// is asked for): its file system's name, its FILE_SUPPORTS_HARD_LINKS flag and
// its 32-bit serial number. local is left unset; see policyFor.
func fileVolume(h windows.Handle) (volumeFacts, uint32, error) {
	var flags, serial uint32
	var name [fileSystemNameUnits]uint16
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, &serial, nil, &flags, &name[0], fileSystemNameUnits); err != nil {
		return volumeFacts{}, 0, fmt.Errorf("asking the volume what it is: %w", err)
	}
	return volumeFacts{
		fileSystem: windows.UTF16ToString(name[:]),
		hardLinks:  flags&windows.FILE_SUPPORTS_HARD_LINKS != 0,
	}, serial, nil
}

// dirFacts is what countNameLinks learns from the directory a name is in:
// its FILE_ID_INFO, its volume's 32-bit serial number, and whether that volume is
// a local drive (or why that could not be told).
type dirFacts struct {
	id       fileID
	serial   uint32
	local    bool
	localErr error
}

// Flags for GetFinalPathNameByHandleW
// (https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-getfinalpathnamebyhandlew):
// FILE_NAME_NORMALIZED (0) with VOLUME_NAME_DOS (0), the path with its drive
// letter or UNC share. x/sys/windows v0.50.0 has neither constant.
const finalPathDOS = 0

// localDrive reports whether h is on a local drive: GetDriveTypeW, on the volume
// root GetVolumePathNameW finds for h's final path, says DRIVE_FIXED or
// DRIVE_REMOVABLE. A share (\\server\share, \\wsl.localhost\...) is
// DRIVE_REMOTE. A path or volume path that cannot be had is an error, which
// policyFor turns into ErrVolumeLocalityUnknown where the answer matters.
func localDrive(h windows.Handle) (bool, error) {
	path, err := finalPath(h)
	if err != nil {
		return false, err
	}
	// The volume path is a prefix of the path, with at most a backslash added, so
	// the path's own length and two more units always hold it.
	volume := make([]uint16, len(path)+2)
	if err := windows.GetVolumePathName(&path[0], &volume[0], uint32(len(volume))); err != nil { // #nosec G115 -- len(path) is at most MAX_LONG_PATH units (finalPath)
		return false, fmt.Errorf("finding the volume of %s: %w", QuotePath(windows.UTF16ToString(path)), err)
	}
	switch windows.GetDriveType(&volume[0]) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
		return true, nil
	default:
		return false, nil
	}
}

// finalPath is h's final path, NUL-terminated, from GetFinalPathNameByHandleW. It
// starts with a MAX_PATH+1 buffer and grows to the size the call asks for, which
// it reports as a return value at least the buffer's length (or as
// ERROR_INSUFFICIENT_BUFFER), up to MAX_LONG_PATH units and a few attempts, since
// the path can change between calls.
func finalPath(h windows.Handle) ([]uint16, error) {
	size := uint32(windows.MAX_PATH + 1)
	for range 4 {
		buf := make([]uint16, size)
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], size, finalPathDOS)
		switch {
		case errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER):
			size *= 2
		case err != nil:
			return nil, fmt.Errorf("reading the final path: %w", err)
		case n == 0:
			return nil, errors.New("reading the final path: an empty path")
		case n < size:
			return buf[:n+1], nil
		default:
			size = n + 1
		}
		if size > windows.MAX_LONG_PATH {
			return nil, fmt.Errorf("reading the final path: it needs %d units, over MAX_LONG_PATH", size)
		}
	}
	return nil, errors.New("reading the final path: it kept growing")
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

// directoryFacts reads dirFacts for the directory dir below root. os.Root opens it
// sharing read, write and delete (Go's internal/syscall/windows Openat), so this
// brief open blocks no rename or removal of the directory. A directory that is
// not there is a failure to look the name up, not the file's absence: it must not
// read as fs.ErrNotExist for the file. dir is the parent of a name in the tree, so
// its spelling is the repository's and is quoted as such names are.
func directoryFacts(root *os.Root, dir string) (dirFacts, error) {
	d, err := root.Open(dir)
	named := strconv.Quote(filepath.ToSlash(dir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Not wrapped: the directory's absence is a failed lookup of the name, and
			// wrapping it would let it read as fs.ErrNotExist for the file.
			return dirFacts{}, fmt.Errorf("looking up the directory %s of the name: %s", named, err.Error())
		}
		return dirFacts{}, fmt.Errorf("looking up the directory %s of the name: %w", named, err)
	}
	var (
		facts dirFacts
		qErr  error
	)
	raw, err := d.SyscallConn()
	if err == nil {
		err = raw.Control(func(fd uintptr) {
			h := windows.Handle(fd)
			if facts.id, qErr = handleFileID(h); qErr != nil {
				return
			}
			if _, facts.serial, qErr = fileVolume(h); qErr != nil {
				return
			}
			facts.local, facts.localErr = localDrive(h)
		})
	}
	if err = errors.Join(err, qErr, d.Close()); err != nil {
		return dirFacts{}, fmt.Errorf("identifying the directory %s: %w", named, err)
	}
	return facts, nil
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

// unchangedAcross has nothing to add on Windows: the count is the file's own list
// of its names, read from the handle in one query (countNameLinks), not a lookup
// whose name and attributes could come from two moments.
func unchangedAcross(_, _, _ fs.FileInfo) (bool, error) { return true, nil }

// errStageNotNamed is a file just created in a directory whose own list of
// names does not show it there: what a read of it would decide cannot be told.
var errStageNotNamed = errors.New("the file just created is not listed under its name in its directory")

// singleLinkFileSystem asks f's volume, as a read would (nameLinkCount, which is
// countNameLinks), whether a single-link read of f, whose name below root is
// name, can be confirmed there. f was just created, so it has one name, in
// root: an answer that its one name is elsewhere (errNotThisName) is not that,
// and fails closed rather than passing.
func singleLinkFileSystem(root *os.Root, f *os.File, name string) error {
	_, _, err := nameLinkCount(root, f, nil, name)
	if errors.Is(err, errNotThisName) {
		return fmt.Errorf("%w: %w", errStageNotNamed, err)
	}
	return cannotConfirm(err)
}

// errLinkListUnproven is a volume on which a single-link read would ask for the
// file's names with the 128-bit class only (linkPolicyFor: a volume that is not
// a local NTFS or FAT-family drive). Whether it answers is known only when a
// file is read, so a probe of a directory cannot say it is supported.
var errLinkListUnproven = errors.New("whether this volume lists a file's names is known only when a file on it is read")

// probeDirectory asks the volume that holds the directory root what a
// single-link read there would do, from what a read asks first: the file
// system's own report and whether the drive is local (policyFor). A local
// FAT-family drive (no hard links) or a local NTFS drive is supported; a
// volume whose locality could not be told, or one that would be asked for the
// 128-bit list alone, cannot be determined without a file to read.
func probeDirectory(root *os.Root) (string, error) {
	d, err := root.Open(".")
	if err != nil {
		return "", fmt.Errorf("%w: opening %s: %w", ErrFileSystemUnknown, QuotePath(root.Name()), err)
	}
	defer func() { _ = d.Close() }()
	raw, err := d.SyscallConn()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrFileSystemUnknown, err)
	}
	var (
		facts    volumeFacts
		local    bool
		localErr error
		queries  error
	)
	if err := raw.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		if facts, _, queries = fileVolume(h); queries != nil {
			return
		}
		local, localErr = localDrive(h)
	}); err != nil {
		return "", fmt.Errorf("%w: %w", ErrFileSystemUnknown, err)
	}
	if queries != nil {
		return "", fmt.Errorf("%w: %w", ErrFileSystemUnknown, queries)
	}
	policy, err := policyFor(facts, local, localErr)
	switch {
	case err != nil:
		return facts.fileSystem, err
	case policy == policyNoHardLinks || policy == policyFullIDThen64:
		return facts.fileSystem, nil
	}
	return facts.fileSystem, fmt.Errorf("a %s volume that is not a local NTFS or FAT drive: %w", facts.fileSystem, errLinkListUnproven)
}
