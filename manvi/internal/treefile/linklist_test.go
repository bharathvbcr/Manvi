package treefile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The entries linkBuffer writes are each named "entry" and start linkStride bytes
// apart, more than either layout's fixed part and name need.
const (
	nameUnits  = 5
	linkStride = 64
)

// linkBuffer builds an answer in layout l: the header, then one entry per parent,
// each with the name "entry" (FileNameLength in characters). A parent is written
// in l's width, so a 64-bit layout keeps its low eight bytes.
func linkBuffer(l linkLayout, entries uint32, parents ...fileID128) []byte {
	buf := make([]byte, 4096)
	binary.LittleEndian.PutUint32(buf[4:8], entries)
	var off uint64 = linksHeaderSize
	name := [nameUnits]uint16{'e', 'n', 't', 'r', 'y'}
	for i, p := range parents {
		if i < len(parents)-1 {
			binary.LittleEndian.PutUint32(buf[off:], linkStride)
		}
		copy(buf[off+l.parentOffset:], p[:l.parentSize])
		binary.LittleEndian.PutUint32(buf[off+l.nameLengthOffset:], nameUnits)
		for j, c := range name {
			binary.LittleEndian.PutUint16(buf[off+l.nameOffset+2*uint64(j):], c)
		}
		off += linkStride
	}
	return buf
}

// widened is id as layout l reports it: a 64-bit layout keeps the low eight bytes.
func widened(l linkLayout, id fileID128) fileID128 {
	var w fileID128
	copy(w[:l.parentSize], id[:l.parentSize])
	return w
}

func TestLinkListReadsTheFileSystemsAnswer(t *testing.T) {
	dir := fileID128{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	var other fileID128
	other[0] = 0xff
	var allOnes fileID128
	for i := range allOnes {
		allOnes[i] = 0xff
	}

	for _, l := range []linkLayout{linksFullID, links64} {
		used := linksHeaderSize + l.nameOffset + 2*nameUnits
		with := func(change func(b []byte)) []byte {
			b := linkBuffer(l, 1, dir)
			change(b)
			return b
		}
		for _, tc := range []struct {
			name        string
			buf         []byte
			information uint64
			overflow    bool
			wantN       uint64
			wantParent  fileID128
			wantErr     string
		}{
			{name: "no entries", buf: linkBuffer(l, 0), information: linksHeaderSize, wantN: 0},
			{name: "one entry", buf: linkBuffer(l, 1, dir), information: used, wantN: 1, wantParent: widened(l, dir)},
			{name: "several entries", buf: linkBuffer(l, 3, dir, other, dir), information: linksHeaderSize + 3*linkStride, wantN: 3},
			{name: "overflow with one returned", buf: linkBuffer(l, 1, dir), overflow: true, wantN: 2},
			{name: "overflow with none returned", buf: linkBuffer(l, 0), overflow: true, wantN: 2},
			{name: "overflow with five returned", buf: linkBuffer(l, 5), overflow: true, wantN: 5},
			{name: "one entry shorter than its fixed part", buf: linkBuffer(l, 1, dir), information: l.minimum() - 1, wantErr: "shorter than the"},
			{name: "shorter than the header", buf: linkBuffer(l, 1, dir), information: 4, wantErr: "shorter than its header"},
			{name: "more bytes than the buffer", buf: linkBuffer(l, 1, dir), information: 8192, wantErr: "claims"},
			{name: "a buffer shorter than the header", buf: []byte{0, 0, 0}, information: 3, wantErr: "buffer shorter"},
			{name: "a zero parent", buf: linkBuffer(l, 1, fileID128{}), information: used, wantErr: "parent directory ID is zero"},
			{name: "an all-ones parent", buf: linkBuffer(l, 1, allOnes), information: used, wantErr: "invalid ID, all ones"},
			{name: "one entry that points at another", buf: with(func(b []byte) { binary.LittleEndian.PutUint32(b[linksHeaderSize:], linkStride) }), information: used, wantErr: "points"},
			{name: "a name of no length", buf: with(func(b []byte) { binary.LittleEndian.PutUint32(b[linksHeaderSize+l.nameLengthOffset:], 0) }), information: used, wantErr: "name length"},
			{name: "a name longer than the answer", buf: with(func(b []byte) { binary.LittleEndian.PutUint32(b[linksHeaderSize+l.nameLengthOffset:], 4000) }), information: used, wantErr: "name length"},
		} {
			t.Run(fmt.Sprintf("class %d/%s", l.class, tc.name), func(t *testing.T) {
				n, parent, err := linkList(l, tc.buf, tc.information, tc.overflow)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("linkList = %d, %x, %v; want an error containing %q", n, parent, err, tc.wantErr)
					}
					if n == 1 {
						t.Fatalf("a malformed answer counted one name")
					}
					return
				}
				if err != nil || n != tc.wantN || parent != tc.wantParent {
					t.Fatalf("linkList = %d, %x, %v; want %d, %x", n, parent, err, tc.wantN, tc.wantParent)
				}
			})
		}
	}
}

// The two fixed parts are the documented 28 and 32 bytes.
func TestLinkLayoutsHaveTheirDocumentedFixedParts(t *testing.T) {
	if got := links64.minimum(); got != 28 {
		t.Errorf("FileHardLinkInformation fixed part = %d, want 28", got)
	}
	if got := linksFullID.minimum(); got != 32 {
		t.Errorf("FileHardLinkFullIdInformation fixed part = %d, want 32", got)
	}
}

// A parent ID whose high half alone is all ones is a real 128-bit ID, and in the
// 64-bit layout only the low half is read, so neither is mistaken for the invalid
// ID; a 64-bit parent of all ones is the invalid ID, and refused.
func TestLinkListRejectsOnlyTheInvalidIDItself(t *testing.T) {
	var highOnes fileID128
	for i := 8; i < 16; i++ {
		highOnes[i] = 0xff
	}
	highOnes[0] = 1
	n, parent, err := linkList(linksFullID, linkBuffer(linksFullID, 1, highOnes), linksHeaderSize+linksFullID.nameOffset+2*nameUnits, false)
	if err != nil || n != 1 || parent != highOnes {
		t.Fatalf("full ID with the high half all ones = %d, %x, %v; want it read", n, parent, err)
	}

	// In the 64-bit layout the high half is never written, so this parent is read
	// as its low half, 1, widened.
	var low fileID128
	low[0] = 1
	n, parent, err = linkList(links64, linkBuffer(links64, 1, highOnes), linksHeaderSize+links64.nameOffset+2*nameUnits, false)
	if err != nil || n != 1 || parent != low {
		t.Fatalf("64-bit parent from an ID whose high half is all ones = %d, %x, %v; want %x", n, parent, err, low)
	}

	var lowOnes fileID128
	for i := range 8 {
		lowOnes[i] = 0xff
	}
	n, parent, err = linkList(links64, linkBuffer(links64, 1, lowOnes), linksHeaderSize+links64.nameOffset+2*nameUnits, false)
	if err == nil || !strings.Contains(err.Error(), "invalid ID, all ones") {
		t.Fatalf("64-bit parent of all ones = %d, %x, %v; want it refused as the invalid ID", n, parent, err)
	}
}

func TestLinkPolicyBelievesNoHardLinksOnlyOfALocalFATDrive(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    volumeFacts
		want linkPolicy
	}{
		{"NTFS reporting hard links", volumeFacts{fileSystem: "NTFS", hardLinks: true, local: true}, policyFullIDThen64},
		{"NTFS on a share", volumeFacts{fileSystem: "NTFS", hardLinks: true}, policyFullID},
		{"NTFS on a share leaving the flag out", volumeFacts{fileSystem: "NTFS"}, policyFullID},
		{"NTFS leaving the flag out", volumeFacts{fileSystem: "NTFS", local: true}, policyFullIDThen64},
		{"local FAT without hard links", volumeFacts{fileSystem: "FAT", local: true}, policyNoHardLinks},
		{"local FAT32 without hard links", volumeFacts{fileSystem: "FAT32", local: true}, policyNoHardLinks},
		{"local exFAT without hard links", volumeFacts{fileSystem: "exFAT", local: true}, policyNoHardLinks},
		{"a remote volume named FAT32", volumeFacts{fileSystem: "FAT32"}, policyFullID},
		{"a remote volume named exFAT", volumeFacts{fileSystem: "exFAT"}, policyFullID},
		{"a local FAT that says it has hard links", volumeFacts{fileSystem: "FAT32", hardLinks: true, local: true}, policyFullID},
		{"a name in another case", volumeFacts{fileSystem: "fat32", local: true}, policyFullID},
		{"an unknown local file system without the flag", volumeFacts{fileSystem: "WinFsp-FUSE", local: true}, policyFullID},
		{"an unknown remote file system without the flag", volumeFacts{fileSystem: "9P"}, policyFullID},
		{"ReFS", volumeFacts{fileSystem: "ReFS", hardLinks: true, local: true}, policyFullID},
		{"no name at all", volumeFacts{local: true}, policyFullID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := linkPolicyFor(tc.v); got != tc.want {
				t.Fatalf("linkPolicyFor(%+v) = %d, want %d", tc.v, got, tc.want)
			}
		})
	}
	if layouts := policyFullID.layouts(); len(layouts) != 1 || layouts[0] != linksFullID {
		t.Errorf("policyFullID asks %v, want the 128-bit class only", layouts)
	}
	if layouts := policyFullIDThen64.layouts(); len(layouts) != 2 || layouts[0] != linksFullID || layouts[1] != links64 {
		t.Errorf("policyFullIDThen64 asks %v, want the 128-bit class then the 64-bit one", layouts)
	}
	if layouts := policyUnknown.layouts(); layouts != nil {
		t.Errorf("the zero policy asks %v, want nothing", layouts)
	}
}

// policyFor takes only "local" from the directory: the file system name and the
// hard-link flag are the file's own volume's, so a directory whose facts would
// earn a shortcut cannot lend it to a file whose volume does not, and an unknown
// locality fails the read only where it would change the answer.
func TestPolicyForBorrowsOnlyLocalFromTheDirectory(t *testing.T) {
	localFAT := volumeFacts{fileSystem: "FAT32", local: true}
	localNTFS := volumeFacts{fileSystem: "NTFS", hardLinks: true, local: true}
	remote := volumeFacts{fileSystem: "FAT32"}
	unknown := errors.New("no path")
	for _, tc := range []struct {
		name     string
		file     volumeFacts
		dir      volumeFacts
		localErr error
		want     linkPolicy
		wantErr  error
	}{
		{"directory local FAT, file's volume NTFS without the flag", volumeFacts{fileSystem: "NTFS"}, localFAT, nil, policyFullIDThen64, nil},
		{"directory local FAT, file's volume FAT32 with the flag", volumeFacts{fileSystem: "FAT32", hardLinks: true}, localFAT, nil, policyFullID, nil},
		{"directory local FAT, file's volume unnamed", volumeFacts{}, localFAT, nil, policyFullID, nil},
		{"directory local FAT, file's volume a share's 9P", volumeFacts{fileSystem: "9P"}, localFAT, nil, policyFullID, nil},
		{"directory local NTFS, file's volume exFAT", volumeFacts{fileSystem: "exFAT"}, localNTFS, nil, policyNoHardLinks, nil},
		{"file's volume says local but the directory's is remote", volumeFacts{fileSystem: "FAT32", local: true}, remote, nil, policyFullID, nil},
		{"file NTFS on a remote directory", volumeFacts{fileSystem: "NTFS", hardLinks: true, local: true}, remote, nil, policyFullID, nil},
		{"file NTFS, locality unknown", volumeFacts{fileSystem: "NTFS", hardLinks: true}, volumeFacts{}, unknown, policyUnknown, ErrVolumeLocalityUnknown},
		{"file FAT32, locality unknown", volumeFacts{fileSystem: "FAT32"}, volumeFacts{}, unknown, policyUnknown, ErrVolumeLocalityUnknown},
		{"file ReFS, locality unknown and not needed", volumeFacts{fileSystem: "ReFS", hardLinks: true}, volumeFacts{}, unknown, policyFullID, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := policyFor(tc.file, tc.dir.local, tc.localErr)
			if got != tc.want || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("policyFor(%+v, local %v, %v) = %d, %v; want %d, %v", tc.file, tc.dir.local, tc.localErr, got, err, tc.want, tc.wantErr)
			}
			if got == policyNoHardLinks && (tc.file.fileSystem == "NTFS" || tc.file.hardLinks) {
				t.Fatalf("the shortcut was lent to a file whose own volume does not earn it")
			}
		})
	}
	if _, err := policyFor(volumeFacts{fileSystem: "NTFS"}, false, unknown); errors.Is(err, ErrLinkListUnsupported) || !errors.Is(err, unknown) {
		t.Fatalf("an unknown locality = %v; want ErrVolumeLocalityUnknown with its cause, not ErrLinkListUnsupported", err)
	}
}
