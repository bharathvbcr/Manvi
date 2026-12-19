package serve

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// wireFrame is one decoded NDJSON envelope line carrying either a host request
// (id, op, params) or a reverse-RPC response (id, ok, result, error).
type wireFrame struct {
	ID     string
	Op     string
	Params json.RawMessage
	OK     *bool
	Result json.RawMessage
	Error  *Error
}

// decodeWireFrame validates and decodes one NDJSON envelope line using
// encoding/json/jsontext.Decoder. It enforces valid UTF-8, no lone surrogates,
// single JSON object framing with no trailing tokens, exact case-sensitive
// envelope keys (id, op, params, ok, result, error), and no duplicate top-level
// envelope keys, while preserving raw params bytes for per-operation decoding.
//
// Duplicate member validation is deferred inside params so that params-level
// errors retain request id correlation and harness.resolve can report duplicate
// keys inside spec.inline as E_HARNESS_REFUSED.
func decodeWireFrame(line []byte) (wireFrame, error) {
	if !utf8.Valid(line) {
		return wireFrame{}, errors.New("request line contains invalid UTF-8")
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return wireFrame{}, errors.New("request line must be a JSON object")
	}
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed), jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil {
		return wireFrame{}, err
	}
	if tok.Kind() != '{' {
		return wireFrame{}, errors.New("request line must be a JSON object")
	}

	const (
		seenID uint8 = 1 << iota
		seenOp
		seenParams
		seenOK
		seenResult
		seenError
	)
	var seenKnown uint8
	var seenOther map[string]struct{}
	var frame wireFrame

	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return wireFrame{}, err
		}
		if keyTok.Kind() != '"' {
			return wireFrame{}, fmt.Errorf("expected object key, got %s", keyTok.Kind())
		}
		key := keyTok.String()

		switch key {
		case "id":
			if seenKnown&seenID != 0 {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenKnown |= seenID
			v, err := readOptionalJSONString(dec)
			if err != nil {
				return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
			}
			frame.ID = v
		case "op":
			if seenKnown&seenOp != 0 {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenKnown |= seenOp
			v, err := readOptionalJSONString(dec)
			if err != nil {
				return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
			}
			frame.Op = v
		case "params":
			if seenKnown&seenParams != 0 {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenKnown |= seenParams
			val, err := dec.ReadValue()
			if err != nil {
				return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
			}
			frame.Params = append(json.RawMessage(nil), val...)
		case "ok":
			if seenKnown&seenOK != 0 {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenKnown |= seenOK
			vTok, err := dec.ReadToken()
			if err != nil {
				return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
			}
			switch vTok.Kind() {
			case 't', 'f':
				b := vTok.Bool()
				frame.OK = &b
			case 'n':
				frame.OK = nil
			default:
				return wireFrame{}, fmt.Errorf("field %q: expected boolean, got %s", key, vTok.Kind())
			}
		case "result":
			if seenKnown&seenResult != 0 {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenKnown |= seenResult
			val, err := dec.ReadValue()
			if err != nil {
				return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
			}
			frame.Result = append(json.RawMessage(nil), val...)
		case "error":
			if seenKnown&seenError != 0 {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenKnown |= seenError
			val, err := dec.ReadValue()
			if err != nil {
				return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
			}
			if !bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
				var wireErr Error
				if err := jsonv2.Unmarshal(val, &wireErr); err != nil {
					return wireFrame{}, fmt.Errorf("field %q: %w", key, err)
				}
				frame.Error = &wireErr
			}
		default:
			if strings.EqualFold(key, "id") ||
				strings.EqualFold(key, "op") ||
				strings.EqualFold(key, "params") ||
				strings.EqualFold(key, "ok") ||
				strings.EqualFold(key, "result") ||
				strings.EqualFold(key, "error") {
				return wireFrame{}, fmt.Errorf("invalid case-folded envelope field %q", key)
			}
			if seenOther == nil {
				seenOther = map[string]struct{}{}
			}
			if _, dup := seenOther[key]; dup {
				return wireFrame{}, fmt.Errorf("duplicate top-level field %q", key)
			}
			seenOther[key] = struct{}{}
			if err := dec.SkipValue(); err != nil {
				return wireFrame{}, err
			}
		}
	}

	if _, err := dec.ReadToken(); err != nil {
		return wireFrame{}, err
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err == nil {
			return wireFrame{}, errors.New("trailing data after JSON object")
		}
		return wireFrame{}, err
	}
	return frame, nil
}

// readOptionalJSONString reads one JSON string token or null (mapped to "")
// from dec, rejecting any other JSON value type.
func readOptionalJSONString(dec *jsontext.Decoder) (string, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return "", err
	}
	switch tok.Kind() {
	case '"':
		return tok.String(), nil
	case 'n':
		return "", nil
	default:
		return "", fmt.Errorf("expected string, got %s", tok.Kind())
	}
}

// decodeWireParams decodes one wire request parameter object permissively:
// unknown keys are ignored so host and harness can upgrade independently in
// either direction within a protocol major version (see protocol.go).
//
// Structural validation is never relaxed: the input must be valid UTF-8 (no
// raw invalid bytes or lone surrogate escapes), a single JSON object with no
// duplicate keys, and no trailing tokens.
//
// Security-sensitive additive request fields (such as new harness or policy
// posture flags) must not rely on silent fallback: a host must check `hello`
// capability advertisements before sending a field whose silent drop would
// weaken enforcement.
func decodeWireParams(raw json.RawMessage, into any, opts ...jsonv2.Options) error {
	if !utf8.Valid(raw) {
		return errors.New("request params contain invalid UTF-8")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("request params must be a JSON object")
	}
	return jsonv2.Unmarshal(trimmed, into, opts...)
}

// decodeParams decodes an operation's wire params into `into` using the shared
// permissive wire decoder and wraps any structural failure as E_BAD_REQUEST.
func decodeParams(raw json.RawMessage, op string, into any, opts ...jsonv2.Options) *Error {
	if err := decodeWireParams(raw, into, opts...); err != nil {
		return badRequest("%s params: %v", op, err)
	}
	return nil
}

// decodeOptionalWireParams decodes one optional wire request parameter object
// permissively, treating empty params as an empty JSON object `{}`.
func decodeOptionalWireParams(raw json.RawMessage, into any, opts ...jsonv2.Options) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	return decodeWireParams(raw, into, opts...)
}

// decodeWireObject validates a bounded wire request JSON object and returns its
// top-level members while ignoring unknown keys. Byte-size limits, UTF-8
// validity, duplicate-key rejection, and trailing-token rejection are enforced.
func decodeWireObject(raw json.RawMessage, maxBytes int) (map[string]json.RawMessage, error) {
	if maxBytes > 0 && len(raw) > maxBytes {
		return nil, fmt.Errorf("request params exceed %d bytes", maxBytes)
	}
	var fields map[string]json.RawMessage
	if err := decodeWireParams(raw, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

// validateWireParamsStructure enforces Protocol 1 structural JSON guarantees
// for a non-empty wire request parameter payload: valid UTF-8 (including no
// lone surrogate escapes), single JSON object framing (rejecting null, arrays,
// primitives), no trailing tokens, and — unless deferDuplicateCheck is true —
// recursive duplicate-key rejection.
func validateWireParamsStructure(raw json.RawMessage, deferDuplicateCheck bool) error {
	if !utf8.Valid(raw) {
		return errors.New("request params contain invalid UTF-8")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("request params must be a JSON object")
	}
	var opts []jsontext.Options
	if deferDuplicateCheck {
		opts = append(opts, jsontext.AllowDuplicateNames(true))
	}
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed), opts...)
	if _, err := dec.ReadValue(); err != nil {
		return err
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request params contain trailing data")
		}
		return err
	}
	return nil
}
