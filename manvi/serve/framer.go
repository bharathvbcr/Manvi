package serve

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// errLineTooLarge reports a request line past the cap.
//
// head holds the first idHeadBytes of the offending line so the caller can
// still correlate a refusal with the request that caused it. The rest was
// never retained: keeping 8 MiB per hostile line would let a host turn one
// refused write into unbounded memory here.
type errLineTooLarge struct {
	max  int
	head []byte
}

func (e errLineTooLarge) Error() string {
	return fmt.Sprintf("request line exceeds %d bytes", e.max)
}

// ndjsonFramer reads newline-delimited JSON frames from a buffered reader,
// skipping blank lines and enforcing a per-line byte ceiling consistently
// across stdio, controlling Unix sockets, and waiting Unix sockets.
type ndjsonFramer struct {
	r   *bufio.Reader
	max int
}

func newNDJSONFramer(r *bufio.Reader, max int) *ndjsonFramer {
	return &ndjsonFramer{r: r, max: max}
}

// next reads the next non-empty newline-terminated line up to f.max bytes.
//
// It returns the line without its trailing CR/LF, and io.EOF only when no
// non-empty line remains — a final non-empty line without a trailing newline is
// returned as a line, because a host that writes one and waits for the answer
// would otherwise wait forever. Empty lines (including CR-only/CRLF lines) are
// skipped silently.
//
// A line longer than f.max returns an errLineTooLarge whose head carries the
// first idHeadBytes of the line; the remainder is drained to the newline so the
// next read starts at a real line boundary rather than parsing the tail as
// requests the host never sent.
//
// If reading fails after partial bytes were already consumed from f.r (for
// example when waiting-socket promotion sets a past read deadline), those bytes
// are returned in partial so the promoted connection can replay them into
// Server.Attach.
func (f *ndjsonFramer) next() (line, partial []byte, err error) {
	for {
		var buf []byte
		var head []byte
		for {
			chunk, readErr := f.r.ReadSlice('\n')
			if len(buf)+len(chunk) > f.max {
				// Drain to the terminator so the *next* read starts at a real
				// line boundary. Without this the oversized line's tail is
				// parsed as requests, and a host gets a burst of malformed-line
				// errors it never sent anything to cause.
				if errors.Is(readErr, bufio.ErrBufferFull) {
					_ = discardTo(f.r, '\n')
				}
				// Every earlier chunk is already mirrored into head; only this
				// one can still contribute bytes toward the retained prefix.
				if len(head) < idHeadBytes {
					take := len(chunk)
					if take > idHeadBytes-len(head) {
						take = idHeadBytes - len(head)
					}
					head = append(head, chunk[:take]...)
				}
				return nil, nil, errLineTooLarge{max: f.max, head: head}
			}
			buf = append(buf, chunk...)
			if len(head) < idHeadBytes {
				take := len(chunk)
				if take > idHeadBytes-len(head) {
					take = idHeadBytes - len(head)
				}
				head = append(head, chunk[:take]...)
			}
			if errors.Is(readErr, bufio.ErrBufferFull) {
				continue
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) && len(buf) > 0 {
					trimmed := trimNewline(buf)
					if len(trimmed) == 0 {
						return nil, nil, io.EOF
					}
					return trimmed, nil, nil
				}
				return nil, buf, readErr
			}
			trimmed := trimNewline(buf)
			if len(trimmed) == 0 {
				break
			}
			return trimmed, nil, nil
		}
	}
}

func discardTo(r *bufio.Reader, delim byte) error {
	for {
		_, err := r.ReadSlice(delim)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return err
	}
}

func trimNewline(b []byte) []byte {
	b = trimSuffixByte(b, '\n')
	return trimSuffixByte(b, '\r')
}

func trimSuffixByte(b []byte, c byte) []byte {
	if len(b) > 0 && b[len(b)-1] == c {
		return b[:len(b)-1]
	}
	return b
}

// recoverID pulls the correlation id out of an oversized line's head.
//
// It walks the head as the request *envelope* it is, and accepts an id only
// where the decoder would have found one: a top-level member of the outermost
// object, whose value is a string that ends inside the retained head. The
// token itself is decoded by encoding/json, so an escaped id correlates as the
// host spelled it rather than as its raw bytes. Anything else — an id past the
// head, a non-string id, a fragment that stops before the value closes —
// degrades to an empty id, i.e. a visible but unroutable refusal, which is
// still strictly better than the session death it replaces.
//
// The earlier version scanned for the first `"id"` anywhere in the head,
// params included, and that is the case this anchoring exists to remove. A
// request carrying a nested "id" in its params had its E_TOO_LARGE stamped
// with that nested value: the host failed an unrelated in-flight call while
// the request that was actually refused went unanswered forever — the exact
// hang the whole refusal path exists to prevent. A wrong id is worse than no
// id, because it answers a question nobody asked.
//
// Taking the *last* top-level id rather than the first is the same reason:
// encoding/json resolves a duplicate key to the last one, so a line that is
// merely one byte too long is now read the same way on both paths.
func recoverID(head []byte) string {
	i := skipJSONSpace(head, 0)
	if i >= len(head) || head[i] != '{' {
		// A request is an object. A fragment that does not start as one has no
		// top-level member to anchor to, and guessing inside it is what this
		// function no longer does.
		return ""
	}
	i++

	found := ""
	for {
		i = skipJSONSpace(head, i)
		if i >= len(head) || head[i] != '"' {
			return found
		}
		rawKey, next, ok := scanJSONString(head, i)
		if !ok {
			return found
		}
		i = skipJSONSpace(head, next)
		if i >= len(head) || head[i] != ':' {
			return found
		}
		i = skipJSONSpace(head, i+1)
		if i >= len(head) {
			return found
		}

		key, ok := decodeJSONString(rawKey)
		if !ok {
			return found
		}
		// Matched the way encoding/json matches it, not the way it is spelled.
		// The decoder prefers an exact hit and otherwise folds case, and when
		// several keys land on one field the last assignment is the one that
		// survives — so `{"id":"0","iD":""}` decodes to an empty id while an
		// exact-match recovery reported "0". A refusal then went out under an
		// id the host never sent, which fails a call nobody made and leaves the
		// real one waiting forever: the hang this whole protocol is written to
		// prevent. Taking the last fold-equal key is what makes the two paths
		// agree. Found by FuzzRecoverIDNeverAnswersUnderSomeoneElsesID.
		if strings.EqualFold(key, "id") {
			if head[i] != '"' {
				// A non-string id fails the decoder on the ordinary path too.
				// Refusing to guess keeps the two paths agreeing.
				return ""
			}
			rawID, next, ok := scanJSONString(head, i)
			if !ok {
				// The value ran past the retained head.
				return ""
			}
			id, ok := decodeJSONString(rawID)
			if !ok {
				return ""
			}
			found, i = id, next
		} else {
			i, ok = skipJSONValue(head, i)
			if !ok {
				return found
			}
		}

		i = skipJSONSpace(head, i)
		if i >= len(head) || head[i] != ',' {
			return found
		}
		i++
	}
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanJSONString returns the raw string token starting at i, quotes included,
// and the index just past it. ok is false when the token does not close inside
// b, which on a retained head means the value was truncated away.
func scanJSONString(b []byte, i int) ([]byte, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	for j := i + 1; j < len(b); {
		switch b[j] {
		case '\\':
			j += 2
		case '"':
			return b[i : j+1], j + 1, true
		default:
			j++
		}
	}
	return nil, len(b), false
}

// decodeJSONString turns a raw string token into its value, using the same
// decoder the ordinary path uses so that escapes mean the same thing on both.
func decodeJSONString(raw []byte) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// skipJSONValue advances past one value beginning at i.
//
// It does not validate the value: the head is a fragment by construction, and
// all this needs is where the next top-level member begins. ok is false once
// the fragment ends mid-value, which ends the walk.
func skipJSONValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		_, next, ok := scanJSONString(b, i)
		return next, ok
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				// Skipped as a unit: a brace inside a string is text, and
				// counting it would misplace every member after it.
				_, next, ok := scanJSONString(b, i)
				if !ok {
					return len(b), false
				}
				i = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		// A number, true, false or null: it ends at the next structural byte.
		for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' {
			i++
		}
		return i, i < len(b)
	}
}
