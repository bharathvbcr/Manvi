package treefile

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The Windows answer to a query for a file's names is parsed here, on every
// platform, so its bounds checks are tested everywhere; only the query itself is
// Windows code (nlink_windows.go). Two answers exist, one per information class.
//
// FileHardLinkFullIdInformation (62) answers FILE_LINKS_FULL_ID_INFORMATION:
// BytesNeeded (ULONG, offset 0) and EntriesReturned (ULONG, 4), then
// FILE_LINK_ENTRY_FULL_ID_INFORMATION entries from offset 8: NextEntryOffset
// (ULONG, 0), ParentFileId (FILE_ID_128, 4), FileNameLength (ULONG, 20), FileName
// (WCHAR[], 24). FILE_ID_128 is "BYTE Identifier[16]"
// (https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-file_id_128),
// so it is byte-aligned and follows NextEntryOffset with no padding. Microsoft
// Learn has no page for the two FULL_ID structures; the field order is the one in
// the Windows metadata (windows-rs Wdk::Storage::FileSystem::
// FILE_LINK_ENTRY_FULL_ID_INFORMATION) and in phnt's ntioapi.h. NTFS on the
// windows-latest runner rejects this class with STATUS_INVALID_PARAMETER (verify
// run 47163087220), so it is asked first and NTFS answers the next one.
//
// FileHardLinkInformation (46) answers FILE_LINKS_INFORMATION
// (https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/ntifs/ns-ntifs-_file_links_information):
// the same header, then FILE_LINK_ENTRY_INFORMATION entries
// (https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/ntifs/ns-ntifs-_file_link_entry_information):
// NextEntryOffset (ULONG, 0), ParentFileId (LONGLONG, 8 after padding),
// FileNameLength (ULONG, 16), FileName (WCHAR[], 20). Its 64-bit parent ID is
// widened to 128 bits the way FILE_ID_INFO reports a 64-bit ID, in the low eight
// bytes with the high eight zero (the runner's NTFS reported a directory as
// ae001500000004000000000000000000), so a directory whose 128-bit ID does not
// fit in 64 bits never matches it and the read fails closed.
//
// The offsets are read explicitly so no Go struct alignment can shift them, and a
// Windows test checks them against a real file
// (TestTheLinkListLayoutMatchesTheFileSystem).
type linkLayout struct {
	class            uint32
	parentOffset     int
	parentSize       int
	nameLengthOffset int
	nameOffset       int
}

var (
	// linksFullID is FileHardLinkFullIdInformation's answer.
	linksFullID = linkLayout{class: 62, parentOffset: 4, parentSize: 16, nameLengthOffset: 20, nameOffset: 24}
	// links64 is FileHardLinkInformation's answer.
	links64 = linkLayout{class: 46, parentOffset: 8, parentSize: 8, nameLengthOffset: 16, nameOffset: 20}
)

// linksHeaderSize is BytesNeeded and EntriesReturned, before the first entry.
const linksHeaderSize = 8

// minimum is the fewest bytes an answer with one entry can be: the header and the
// entry's fixed part (28 for the 64-bit answer, 32 for the full-ID one).
func (l linkLayout) minimum() uint64 { return uint64(linksHeaderSize + l.nameOffset) }

// fileID128 is a FILE_ID_128: a 128-bit file ID, unique on its volume on NTFS and
// ReFS alike, where the 64-bit nFileIndex is not unique on ReFS
// (https://learn.microsoft.com/en-us/windows/win32/api/fileapi/ns-fileapi-by_handle_file_information).
type fileID128 [16]byte

// ErrLinkListUnsupported marks a SingleLink read on a volume that says it supports
// hard links but would not list a file's names in either class. Without that list
// no single instant shows the file with one name in the tree, so the read is
// refused. It is not ErrUnstable: retrying will not change the volume.
var ErrLinkListUnsupported = fmt.Errorf("treefile: the volume supports hard links but did not list the file's names, so a single-link read cannot be confirmed: %w", errors.ErrUnsupported)

// linkList reads one answer in layout l: buf is the buffer, information the byte
// count the query reported writing (IO_STATUS_BLOCK.Information), and overflow
// whether it answered STATUS_BUFFER_OVERFLOW ("not all available entries were
// returned"). n is the number of names the file has; parent is the one name's
// parent directory when n is 1. Anything malformed is an error, never a count of
// one.
func linkList(l linkLayout, buf []byte, information uint64, overflow bool) (n uint64, parent fileID128, err error) {
	if len(buf) < linksHeaderSize {
		return 0, parent, errors.New("a link list buffer shorter than its header")
	}
	entries := uint64(binary.LittleEndian.Uint32(buf[4:8]))
	if overflow {
		// The buffer holds the longest single name several times over, so an answer
		// that did not fit has more than one name, whatever EntriesReturned says.
		return max(entries, 2), parent, nil
	}
	if information > uint64(len(buf)) {
		return 0, parent, fmt.Errorf("a link list that claims %d bytes in a %d-byte buffer", information, len(buf))
	}
	if information < linksHeaderSize {
		return 0, parent, fmt.Errorf("a link list of %d bytes, shorter than its header", information)
	}
	if entries != 1 {
		return entries, parent, nil
	}
	if information < l.minimum() {
		return 0, parent, fmt.Errorf("a link list of one entry in %d bytes, shorter than the %d its fixed part needs", information, l.minimum())
	}
	entry := buf[linksHeaderSize:information]
	if next := binary.LittleEndian.Uint32(entry[0:4]); next != 0 {
		return 0, parent, fmt.Errorf("a link list of one entry whose entry points %d bytes on to another", next)
	}
	// FileNameLength is documented in characters for the 64-bit entry and annotated
	// in bytes in phnt for the full-ID one; the name is not used, so only the
	// smaller reading is required to fit.
	nameLength := uint64(binary.LittleEndian.Uint32(entry[l.nameLengthOffset:]))
	if nameLength == 0 || uint64(l.nameOffset)+nameLength > uint64(len(entry)) {
		return 0, parent, fmt.Errorf("a link entry whose name length %d does not fit its %d bytes", nameLength, len(entry))
	}
	copy(parent[:], entry[l.parentOffset:l.parentOffset+l.parentSize])
	if parent == (fileID128{}) {
		// A file system without IDs of this width sets the field to zero; zero names
		// no directory, so it cannot show the name is in the tree.
		return 0, parent, errors.New("a link entry whose parent directory ID is zero")
	}
	return 1, parent, nil
}
