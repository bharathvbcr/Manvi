package bedrock

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// MaxEventStreamFrameBytes bounds a single AWS EventStream binary message.
const MaxEventStreamFrameBytes = 16 << 20

const (
	eventStreamPreludeLen = 12 // 4B total_length + 4B headers_length + 4B prelude_crc
	eventStreamTrailerLen = 4  // 4B message_crc
	eventStreamMinLen     = eventStreamPreludeLen + eventStreamTrailerLen
	eventHeaderTypeString = 7
)

// EventFrame is one decoded AWS EventStream binary frame.
type EventFrame struct {
	MessageType   string
	EventType     string
	ExceptionType string
	ContentType   string
	Payload       []byte
}

// EventStreamReader decodes AWS application/vnd.amazon.eventstream binary frames.
type EventStreamReader struct {
	r io.Reader
}

// NewEventStreamReader wraps r for reading AWS EventStream frames.
func NewEventStreamReader(r io.Reader) *EventStreamReader {
	return &EventStreamReader{r: r}
}

// Next reads and verifies the next EventFrame. It returns io.EOF cleanly at end
// of stream.
func (e *EventStreamReader) Next() (EventFrame, error) {
	var prelude [eventStreamPreludeLen]byte
	if _, err := io.ReadFull(e.r, prelude[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return EventFrame{}, io.EOF
		}
		return EventFrame{}, fmt.Errorf("bedrock eventstream: reading prelude: %w", err)
	}

	totalLen := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	wantPreludeCRC := binary.BigEndian.Uint32(prelude[8:12])

	gotPreludeCRC := crc32.ChecksumIEEE(prelude[0:8])
	if gotPreludeCRC != wantPreludeCRC {
		return EventFrame{}, fmt.Errorf("bedrock eventstream: prelude CRC mismatch (got 0x%08x, want 0x%08x)", gotPreludeCRC, wantPreludeCRC)
	}
	if totalLen < eventStreamMinLen || totalLen > MaxEventStreamFrameBytes {
		return EventFrame{}, fmt.Errorf("bedrock eventstream: frame length %d outside [%d, %d]", totalLen, eventStreamMinLen, MaxEventStreamFrameBytes)
	}
	if uint64(eventStreamPreludeLen)+uint64(headersLen)+uint64(eventStreamTrailerLen) > uint64(totalLen) {
		return EventFrame{}, fmt.Errorf("bedrock eventstream: headers length %d exceeds frame length %d", headersLen, totalLen)
	}

	restLen := int(totalLen) - eventStreamPreludeLen
	rest := make([]byte, restLen)
	if _, err := io.ReadFull(e.r, rest); err != nil {
		return EventFrame{}, fmt.Errorf("bedrock eventstream: reading frame body: %w", err)
	}

	bodyWithoutCRC := rest[:restLen-eventStreamTrailerLen]
	wantMsgCRC := binary.BigEndian.Uint32(rest[restLen-eventStreamTrailerLen:])

	crc := crc32.NewIEEE()
	_, _ = crc.Write(prelude[:])
	_, _ = crc.Write(bodyWithoutCRC)
	if gotMsgCRC := crc.Sum32(); gotMsgCRC != wantMsgCRC {
		return EventFrame{}, fmt.Errorf("bedrock eventstream: message CRC mismatch (got 0x%08x, want 0x%08x)", gotMsgCRC, wantMsgCRC)
	}

	headersBytes := bodyWithoutCRC[:headersLen]
	payload := bodyWithoutCRC[headersLen:]

	frame := EventFrame{Payload: payload}
	if err := parseEventHeaders(headersBytes, &frame); err != nil {
		return EventFrame{}, err
	}
	return frame, nil
}

func parseEventHeaders(raw []byte, frame *EventFrame) error {
	pos := 0
	for pos < len(raw) {
		nameLen := int(raw[pos])
		pos++
		if pos+nameLen+1 > len(raw) {
			return errors.New("bedrock eventstream: truncated header name")
		}
		name := string(raw[pos : pos+nameLen])
		pos += nameLen

		valType := raw[pos]
		pos++

		var strVal string
		switch valType {
		case 0, 1: // bool true/false (no value bytes)
		case 2: // byte
			pos++
		case 3: // short
			pos += 2
		case 4: // int
			pos += 4
		case 5, 8: // long / timestamp
			pos += 8
		case 6: // byte array
			if pos+2 > len(raw) {
				return errors.New("bedrock eventstream: truncated byte header length")
			}
			n := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
			pos += 2 + n
		case eventHeaderTypeString:
			if pos+2 > len(raw) {
				return errors.New("bedrock eventstream: truncated string header length")
			}
			n := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
			pos += 2
			if pos+n > len(raw) {
				return errors.New("bedrock eventstream: truncated string header value")
			}
			strVal = string(raw[pos : pos+n])
			pos += n
		case 9: // uuid
			pos += 16
		default:
			return fmt.Errorf("bedrock eventstream: unsupported header value type %d", valType)
		}
		if pos > len(raw) {
			return errors.New("bedrock eventstream: header value extends past headers section")
		}

		switch name {
		case ":message-type":
			frame.MessageType = strVal
		case ":event-type":
			frame.EventType = strVal
		case ":exception-type":
			frame.ExceptionType = strVal
		case ":content-type":
			frame.ContentType = strVal
		}
	}
	return nil
}

// EncodeEventFrame serializes one AWS EventStream binary frame with valid
// prelude and message IEEE CRC32 checksums.
func EncodeEventFrame(headers map[string]string, payload []byte) []byte {
	var hdr bytes.Buffer
	for k, v := range headers {
		hdr.WriteByte(byte(len(k)))
		hdr.WriteString(k)
		hdr.WriteByte(eventHeaderTypeString)
		_ = binary.Write(&hdr, binary.BigEndian, uint16(len(v)))
		hdr.WriteString(v)
	}

	headersBytes := hdr.Bytes()
	totalLen := uint32(eventStreamPreludeLen + len(headersBytes) + len(payload) + eventStreamTrailerLen)
	headersLen := uint32(len(headersBytes))

	var prelude [eventStreamPreludeLen]byte
	binary.BigEndian.PutUint32(prelude[0:4], totalLen)
	binary.BigEndian.PutUint32(prelude[4:8], headersLen)
	binary.BigEndian.PutUint32(prelude[8:12], crc32.ChecksumIEEE(prelude[0:8]))

	var msg bytes.Buffer
	msg.Grow(int(totalLen))
	msg.Write(prelude[:])
	msg.Write(headersBytes)
	msg.Write(payload)

	msgCRC := crc32.ChecksumIEEE(msg.Bytes())
	_ = binary.Write(&msg, binary.BigEndian, msgCRC)
	return msg.Bytes()
}
