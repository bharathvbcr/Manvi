package session

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
)

const (
	// DefaultCompactionBytes bounds the append-only journal size before Save
	// compacts the checkpoint and journal into a fresh checkpoint generation.
	DefaultCompactionBytes = 1 << 20
	// DefaultCompactionFrames bounds how many journal frames accumulate before
	// Save compacts into a fresh checkpoint generation.
	DefaultCompactionFrames = 1024

	// walHeaderSize is the fixed binary header prepended to every WAL frame:
	//   [0:4]   magic ("MWAL")
	//   [4:8]   payloadLen (uint32, big-endian)
	//   [8:16]  firstSeq (uint64, big-endian)
	//   [16:24] lastSeq (uint64, big-endian)
	//   [24:32] updatedAtUnixNano (int64, big-endian)
	//   [32:64] sha256(payload)
	walHeaderSize = 64
)

var walMagic = [4]byte{'M', 'W', 'A', 'L'}

func walName(id string, generation int) string {
	return fmt.Sprintf("%s.%d.wal", id, generation)
}

func parseWALName(base string) (string, int, bool) {
	rest, ok := strings.CutSuffix(base, ".wal")
	if !ok {
		return "", 0, false
	}
	id, gen, ok := strings.Cut(rest, ".")
	if !ok || !validID(id) {
		return "", 0, false
	}
	generation, err := strconv.Atoi(gen)
	if err != nil || generation <= 0 {
		return "", 0, false
	}
	return id, generation, true
}

// encodeWALFrame packs newly appended persistable events into a checksummed WAL
// frame. It returns the complete frame bytes and the byte delta that those
// events add to a joined JSON events array.
func encodeWALFrame(events []Event, perEvent []json.RawMessage, updatedAt time.Time) ([]byte, int, error) {
	if len(events) == 0 || len(events) != len(perEvent) {
		return nil, 0, errors.New("session: cannot encode an empty journal frame")
	}
	payload := joinArray(perEvent)
	if len(payload) > maxLoadBytes {
		return nil, 0, fmt.Errorf("session: journal frame payload %d exceeds load bound %d", len(payload), maxLoadBytes)
	}
	firstSeq := events[0].Seq
	lastSeq := events[len(events)-1].Seq
	if firstSeq <= 0 || lastSeq < firstSeq {
		return nil, 0, fmt.Errorf("session: invalid journal sequence range [%d, %d]", firstSeq, lastSeq)
	}

	frame := make([]byte, walHeaderSize+len(payload))
	copy(frame[0:4], walMagic[:])
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	binary.BigEndian.PutUint64(frame[8:16], uint64(firstSeq))
	binary.BigEndian.PutUint64(frame[16:24], uint64(lastSeq))
	binary.BigEndian.PutUint64(frame[24:32], uint64(updatedAt.UTC().UnixNano()))
	sum := sha256.Sum256(payload)
	copy(frame[32:64], sum[:])
	copy(frame[walHeaderSize:], payload)

	// Joining `[a,b]` with `[c,d]` yields `[a,b,c,d]`, adding len(`[c,d]`)-1 bytes.
	return frame, len(payload) - 1, nil
}

type walReplayResult struct {
	events           []Event
	validOffset      int64
	frames           int
	eventsBytesDelta int
	lastUpdatedAt    time.Time
	torn             bool
}

// replayWAL verifies and decodes every complete frame in raw.
//
// A truncated trailing frame (as left by a process killed mid-append) stops
// replay at the last complete verified frame and sets result.torn = true.
// In-place corruption (bad magic, invalid length, checksum mismatch on a
// complete frame, malformed JSON, or out-of-order sequences) returns
// *CorruptError.
func replayWAL(path string, raw []byte, prevSeq int) (walReplayResult, error) {
	var res walReplayResult
	offset := 0
	for offset < len(raw) {
		rem := len(raw) - offset
		if rem < walHeaderSize {
			// Truncated trailing frame header from a mid-write crash.
			res.torn = true
			break
		}
		hdr := raw[offset : offset+walHeaderSize]
		if hdr[0] != walMagic[0] || hdr[1] != walMagic[1] || hdr[2] != walMagic[2] || hdr[3] != walMagic[3] {
			return walReplayResult{}, &CorruptError{Path: path, Detail: fmt.Sprintf("invalid journal frame magic at offset %d", offset)}
		}
		payloadLen := int(binary.BigEndian.Uint32(hdr[4:8]))
		if payloadLen <= 0 || payloadLen > maxLoadBytes {
			return walReplayResult{}, &CorruptError{Path: path, Detail: fmt.Sprintf("invalid journal frame length %d at offset %d", payloadLen, offset)}
		}
		if rem < walHeaderSize+payloadLen {
			// Header was written but payload was truncated before EOF.
			res.torn = true
			break
		}

		firstSeq := binary.BigEndian.Uint64(hdr[8:16])
		lastSeq := binary.BigEndian.Uint64(hdr[16:24])
		updatedNano := int64(binary.BigEndian.Uint64(hdr[24:32]))
		payload := raw[offset+walHeaderSize : offset+walHeaderSize+payloadLen]

		gotSum := sha256.Sum256(payload)
		if string(gotSum[:]) != string(hdr[32:64]) {
			return walReplayResult{}, &CorruptError{Path: path, Detail: fmt.Sprintf("journal frame checksum mismatch at offset %d", offset)}
		}
		if firstSeq == 0 || lastSeq < firstSeq || int(firstSeq) <= prevSeq {
			return walReplayResult{}, &CorruptError{Path: path,
				Detail: fmt.Sprintf("journal frame sequence range [%d,%d] does not follow %d", firstSeq, lastSeq, prevSeq)}
		}

		var frameEvents []Event
		if err := json.Unmarshal(payload, &frameEvents); err != nil {
			return walReplayResult{}, &CorruptError{Path: path, Detail: fmt.Sprintf("journal frame at offset %d: %s", offset, err.Error())}
		}
		if len(frameEvents) == 0 {
			return walReplayResult{}, &CorruptError{Path: path, Detail: fmt.Sprintf("journal frame at offset %d carries no events", offset)}
		}
		if uint64(frameEvents[0].Seq) != firstSeq || uint64(frameEvents[len(frameEvents)-1].Seq) != lastSeq {
			return walReplayResult{}, &CorruptError{Path: path,
				Detail: fmt.Sprintf("journal frame sequence header [%d,%d] disagrees with payload [%d,%d]",
					firstSeq, lastSeq, frameEvents[0].Seq, frameEvents[len(frameEvents)-1].Seq)}
		}

		res.events = append(res.events, frameEvents...)
		res.frames++
		res.eventsBytesDelta += payloadLen - 1
		if updatedNano > 0 {
			ts := time.Unix(0, updatedNano).UTC()
			if ts.After(res.lastUpdatedAt) {
				res.lastUpdatedAt = ts
			}
		}
		prevSeq = int(lastSeq)
		offset += walHeaderSize + payloadLen
	}
	res.validOffset = int64(offset)
	return res, nil
}

// appendWALFrame writes frame at expectedOffset in walPath, syncs the file,
// and syncs dir when creating a new WAL file.
func appendWALFrame(dir, walPath string, expectedOffset int64, frame []byte, step func(string)) (int64, error) {
	at := func(name string) {
		if step != nil {
			step(name)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, fmt.Errorf("session: opening %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	base := filepath.Base(walPath)
	existed := false
	var linkInfo os.FileInfo
	if info, err := root.Lstat(base); err == nil {
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("session: refusing %s: it is not a regular file", walPath)
		}
		existed = true
		linkInfo = info
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("session: inspecting %s: %w", walPath, err)
	}

	f, err := root.OpenFile(base, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("session: opening %s: %w", walPath, err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("session: stating %s: %w", walPath, err)
	}
	if existed && !os.SameFile(linkInfo, info) {
		return 0, fmt.Errorf("session: refusing %s: it changed while it was being opened", walPath)
	}
	if info.Size() != expectedOffset {
		id, _, _ := parseWALName(base)
		return 0, &ConflictError{ID: id,
			Detail: fmt.Sprintf("%s is %d bytes on disk, expected %d", walPath, info.Size(), expectedOffset)}
	}
	at("wal_opened")

	if _, err := f.Seek(expectedOffset, io.SeekStart); err != nil {
		return 0, fmt.Errorf("session: seeking %s: %w", walPath, err)
	}
	if _, err := f.Write(frame); err != nil {
		return 0, fmt.Errorf("session: writing %s: %w", walPath, err)
	}
	at("wal_written")

	if err := f.Sync(); err != nil {
		return 0, fmt.Errorf("session: syncing %s: %w", walPath, err)
	}
	at("wal_synced")

	closed = true
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("session: closing %s: %w", walPath, err)
	}
	if !existed {
		if err := syncdir.Dir(dir); err != nil {
			return 0, fmt.Errorf("session: syncing %s after creating %s: %w", dir, walPath, err)
		}
	}
	at("wal_published")

	return expectedOffset + int64(len(frame)), nil
}

// readBoundedWithLimit reads path safely within its parent directory up to
// limit bytes. It refuses non-regular files and symlinks.
func readBoundedWithLimit(path string, limit int) ([]byte, os.FileInfo, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	linkInfo, err := root.Lstat(filepath.Base(path))
	if err != nil {
		return nil, nil, err
	}
	if !linkInfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("session: refusing %s: it is not a regular file (a symbolic link or special file is not a session)", path)
	}
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(linkInfo, info) {
		return nil, nil, fmt.Errorf("session: refusing %s: it changed while it was being opened", path)
	}
	if info.Size() > int64(limit) {
		return nil, nil, fmt.Errorf("session: refusing %s: it is %d bytes, over the %d-byte load bound", path, info.Size(), limit)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > limit {
		return nil, nil, fmt.Errorf("session: refusing %s: it grew past the %d-byte load bound while being read", path, limit)
	}
	return raw, info, nil
}

// walWrittenAt scans frame headers in walPath (seeking past payloads without
// reading them) and returns the timestamp of the last complete frame.
func walWrittenAt(walPath string) (time.Time, bool) {
	root, err := os.OpenRoot(filepath.Dir(walPath))
	if err != nil {
		return time.Time{}, false
	}
	defer func() { _ = root.Close() }()
	base := filepath.Base(walPath)
	linkInfo, err := root.Lstat(base)
	if err != nil || !linkInfo.Mode().IsRegular() {
		return time.Time{}, false
	}
	f, err := root.Open(base)
	if err != nil {
		return time.Time{}, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !os.SameFile(linkInfo, info) {
		return time.Time{}, false
	}
	fileSize := info.Size()
	var (
		offset int64
		hdr    [walHeaderSize]byte
		latest time.Time
		found  bool
	)
	for offset+walHeaderSize <= fileSize {
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			break
		}
		if hdr[0] != walMagic[0] || hdr[1] != walMagic[1] || hdr[2] != walMagic[2] || hdr[3] != walMagic[3] {
			break
		}
		payloadLen := int64(binary.BigEndian.Uint32(hdr[4:8]))
		if payloadLen <= 0 || payloadLen > maxLoadBytes || offset+walHeaderSize+payloadLen > fileSize {
			break
		}
		if nano := int64(binary.BigEndian.Uint64(hdr[24:32])); nano > 0 {
			ts := time.Unix(0, nano).UTC()
			if ts.After(latest) {
				latest = ts
				found = true
			}
		}
		offset += walHeaderSize + payloadLen
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			break
		}
	}
	return latest, found
}
