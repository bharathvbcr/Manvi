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
// parent is the directory name was looked up in (same volume, same 128-bit ID),
// the file had no name outside the tree at that instant. A file with one name
// elsewhere is not the name (errNotThisName). named is unused: its identity was
// compared with the handle already.
//
// A volume that does not support hard links (FAT, exFAT) is answered with one
// link without a list: there one name per file is a property of the volume. A
// volume that supports them but will not list them fails closed with
// ErrLinkListUnsupported.
//
// Cost: one directory open and close, and three or four queries on the handle
// (the name list is asked in a second class where the first is not answered), per
// confirmation; a SingleLink ReadFile confirms twice.
func countNameLinks(root *os.Root, f *os.File, _ fs.FileInfo, name string) (uint64, bool, error) {
	var (
		flags   uint32
		file    fileID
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
		if queries = windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, nil, 0); queries != nil {
			queries = fmt.Errorf("asking the volume what it supports: %w", queries)
			return
		}
		if flags&windows.FILE_SUPPORTS_HARD_LINKS == 0 {
			return
		}
		if file, queries = handleFileID(h); queries != nil {
			return
		}
		links, parent, _, _, queries = queryLinks(h)
	}); err != nil {
		return 0, false, err
	}
	if queries != nil {
		return 0, false, queries
	}
	if flags&windows.FILE_SUPPORTS_HARD_LINKS == 0 {
		return 1, true, nil
	}
	if links != 1 {
		return links, true, nil
	}
	dir, err := directoryFileID(root, filepath.Dir(filepath.FromSlash(name)))
	if err != nil {
		return 0, false, err
	}
	if dir.volume != file.volume || dir.id != parent {
		return 0, true, errNotThisName
	}
	return 1, true, nil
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

// directoryFileID is the FILE_ID_INFO of the directory dir below root. os.Root
// opens it sharing read, write and delete (Go's internal/syscall/windows Openat),
// so this brief open blocks no rename or removal of the directory. A directory
// that is not there is a failure to look the name up, not the file's absence: it
// must not read as fs.ErrNotExist for the file.
func directoryFileID(root *os.Root, dir string) (fileID, error) {
	d, err := root.Open(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Not wrapped: the directory's absence is a failed lookup of the name, and
			// wrapping it would let it read as fs.ErrNotExist for the file.
			return fileID{}, fmt.Errorf("looking up the directory %q of the name: %s", dir, err.Error())
		}
		return fileID{}, fmt.Errorf("looking up the directory %q of the name: %w", dir, err)
	}
	var id fileID
	var idErr error
	raw, err := d.SyscallConn()
	if err == nil {
		err = raw.Control(func(fd uintptr) { id, idErr = handleFileID(windows.Handle(fd)) })
	}
	if err = errors.Join(err, idErr, d.Close()); err != nil {
		return fileID{}, fmt.Errorf("identifying the directory %q: %w", dir, err)
	}
	return id, nil
}

// queryLinks lists the names of the file h in one query (see linkList), asking
// FileHardLinkFullIdInformation first and FileHardLinkInformation where the file
// system rejects that class as one it does not answer. x/sys/windows v0.50.0 has
// neither class constant; they are linkLayout.class. layout is the answer that
// was read and overflow whether it did not fit, for a test to see both.
func queryLinks(h windows.Handle) (n uint64, parent fileID128, layout linkLayout, overflow bool, err error) {
	// []uint64 for the 8-byte alignment the answer needs: the I/O manager refuses a
	// buffer misaligned for the class.
	words := make([]uint64, linksBufferWords)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), linksBufferBytes) // #nosec G103 -- a byte view of words, which outlives the call
	var rejected []error
	for _, layout = range []linkLayout{linksFullID, links64} {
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
