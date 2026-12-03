package treefile

import (
	"encoding/binary"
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
