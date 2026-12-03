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

// fileHardLinkInformation is FileHardLinkInformation in FILE_INFORMATION_CLASS
// (wdm.h): NtQueryInformationFile answers it with FILE_LINKS_INFORMATION, every
// name the file has, each as its parent directory's file ID and its own name.
const fileHardLinkInformation = 46

// linksBufferWords sizes the answer buffer: room for one link with the longest
// NTFS name (255 UTF-16 units) several times over. A file whose names do not fit
// has more than one, which is all a single-link read needs to know.
const linksBufferWords = 512

// countNameLinks takes the count from the file's own list of its names, which the
// file system returns in one query, rather than from the lookup: the Windows lookup
// (os.Root.Lstat) reports the name's identity but drops the count, and counting the
// handle afterwards is a second moment at which the in-tree name of a file linked
// outside the tree can be unlinked, so it reads one. The list is one moment. A
// file it shows with one name whose parent is the directory name was looked up in
// has no other name, so it is not a file outside the tree; a file with one name
// elsewhere is not the name (errNotThisName). named is unused: its identity was
// compared with the handle already.
func countNameLinks(root *os.Root, f *os.File, _ fs.FileInfo, name string) (uint64, bool, error) {
	parent, err := directoryID(root, filepath.Dir(filepath.FromSlash(name)))
	if err != nil {
		return 0, false, err
	}
	n, only, err := fileLinkParents(f)
	if err != nil {
		return 0, false, err
	}
	if n == 1 && only != parent {
		return 0, true, errNotThisName
	}
	return n, true, nil
}

// directoryID is the file ID of the directory dir below root, as
// GetFileInformationByHandle reports it (FileIndexHigh:FileIndexLow), which is the
// form FILE_LINK_ENTRY_INFORMATION.ParentFileId takes.
func directoryID(root *os.Root, dir string) (uint64, error) {
	d, err := root.Open(dir)
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	var infoErr error
	raw, err := d.SyscallConn()
	if err == nil {
		err = raw.Control(func(fd uintptr) {
			infoErr = windows.GetFileInformationByHandle(windows.Handle(fd), &info)
		})
	}
	err = errors.Join(err, infoErr, d.Close())
	if err != nil {
		return 0, fmt.Errorf("identifying the directory %q: %w", dir, err)
	}
	return uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), nil
}

// fileLinkParents lists the names of the file f in one query and returns how many
// there are and, when there is one, its parent directory's file ID. An answer that
// does not fit the buffer is a file with more than one name, reported as at least
// two.
func fileLinkParents(f *os.File) (n uint64, onlyParent uint64, err error) {
	// []uint64 for the 8-byte alignment FILE_LINKS_INFORMATION needs.
	words := make([]uint64, linksBufferWords)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(words)*8)
	var iosb windows.IO_STATUS_BLOCK
	var queryErr error
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	if err := raw.Control(func(fd uintptr) {
		queryErr = windows.NtQueryInformationFile(windows.Handle(fd), &iosb, &buf[0], uint32(len(buf)), fileHardLinkInformation)
	}); err != nil {
		return 0, 0, err
	}
	if errors.Is(queryErr, windows.STATUS_BUFFER_OVERFLOW) {
		return max(uint64(binary.LittleEndian.Uint32(buf[4:8])), 2), 0, nil
	}
	if queryErr != nil {
		return 0, 0, fmt.Errorf("listing the names of the file: %w", queryErr)
	}
	return parseLinks(buf)
}

// parseLinks reads FILE_LINKS_INFORMATION: BytesNeeded (ULONG, offset 0),
// EntriesReturned (ULONG, 4), then FILE_LINK_ENTRY_INFORMATION entries from offset
// 8, each NextEntryOffset (ULONG, 0), ParentFileId (LONGLONG, 8, after padding),
// FileNameLength (ULONG, 16) and FileName (WCHAR[], 20). Offsets are the C layout's,
// read explicitly so no Go struct's alignment on a 32-bit target can shift them.
func parseLinks(buf []byte) (n uint64, onlyParent uint64, err error) {
	const (
		header      = 8
		entryParent = 8
		entryFixed  = 20
	)
	if len(buf) < header+entryFixed {
		return 0, 0, errors.New("a link list shorter than one entry")
	}
	entries := binary.LittleEndian.Uint32(buf[4:8])
	if entries != 1 {
		return uint64(entries), 0, nil
	}
	return 1, binary.LittleEndian.Uint64(buf[header+entryParent:]), nil
}
