package treefile

import (
	"encoding/binary"
	"strings"
	"testing"
)

// linkBuffer builds a FILE_LINKS_FULL_ID_INFORMATION answer: the header, then one
// entry per parent, each with the name "entry" (FileNameLength in characters).
func linkBuffer(entries uint32, parents ...fileID128) []byte {
	buf := make([]byte, 4096)
	binary.LittleEndian.PutUint32(buf[4:8], entries)
	off := linksHeaderSize
	name := []uint16{'e', 'n', 't', 'r', 'y'}
	for i, p := range parents {
		size := linkEntryName + 2*len(name)
		size = (size + 7) &^ 7
		if i < len(parents)-1 {
			binary.LittleEndian.PutUint32(buf[off:], uint32(size))
		}
		copy(buf[off+linkEntryParent:], p[:])
		binary.LittleEndian.PutUint32(buf[off+linkEntryNameLength:], uint32(len(name)))
		for j, c := range name {
			binary.LittleEndian.PutUint16(buf[off+linkEntryName+2*j:], c)
		}
		off += size
	}
	return buf
}

// used is the byte count of an answer built by linkBuffer with one entry.
const used = uint64(linksHeaderSize + linkEntryName + 2*len("entry"))

func TestLinkListReadsTheFileSystemsAnswer(t *testing.T) {
	dir := fileID128{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	var other fileID128
	other[0] = 0xff

	for _, tc := range []struct {
		name        string
		buf         []byte
		information uint64
		overflow    bool
		wantN       uint64
		wantParent  fileID128
		wantErr     string
	}{
		{name: "no entries", buf: linkBuffer(0), information: linksHeaderSize, wantN: 0},
		{name: "one entry", buf: linkBuffer(1, dir), information: used, wantN: 1, wantParent: dir},
		{name: "several entries", buf: linkBuffer(3, dir, other, dir), information: linksHeaderSize + 3*40, wantN: 3},
		{name: "overflow with one returned", buf: linkBuffer(1, dir), information: 0, overflow: true, wantN: 2},
		{name: "overflow with none returned", buf: linkBuffer(0), information: 0, overflow: true, wantN: 2},
		{name: "overflow with five returned", buf: linkBuffer(5), information: 0, overflow: true, wantN: 5},
		{name: "one entry shorter than its fixed part", buf: linkBuffer(1, dir), information: 28, wantErr: "shorter than the"},
		{name: "shorter than the header", buf: linkBuffer(1, dir), information: 4, wantErr: "shorter than its header"},
		{name: "more bytes than the buffer", buf: linkBuffer(1, dir), information: 8192, wantErr: "claims"},
		{name: "a buffer shorter than the header", buf: []byte{0, 0, 0}, information: 3, wantErr: "buffer shorter"},
		{name: "a zero parent", buf: linkBuffer(1, fileID128{}), information: used, wantErr: "parent directory ID is zero"},
		{
			name: "one entry that points at another",
			buf: func() []byte {
				b := linkBuffer(1, dir)
				binary.LittleEndian.PutUint32(b[linksHeaderSize:], 40)
				return b
			}(),
			information: used, wantErr: "points",
		},
		{
			name: "a name of no length",
			buf: func() []byte {
				b := linkBuffer(1, dir)
				binary.LittleEndian.PutUint32(b[linksHeaderSize+linkEntryNameLength:], 0)
				return b
			}(),
			information: used, wantErr: "name length",
		},
		{
			name: "a name longer than the answer",
			buf: func() []byte {
				b := linkBuffer(1, dir)
				binary.LittleEndian.PutUint32(b[linksHeaderSize+linkEntryNameLength:], 4000)
				return b
			}(),
			information: used, wantErr: "name length",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, parent, err := linkList(tc.buf, tc.information, tc.overflow)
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
