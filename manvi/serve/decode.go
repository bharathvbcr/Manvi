package serve

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// wireFrame is the outer JSON envelope read on stdio and socket connections.
type wireFrame struct {
	ID     string          `json:"id"`
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params,omitempty"`
	OK     *bool           `json:"ok,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// decodeWireFrame decodes one outer wire request/response JSON frame using
// encoding/json/v2. Structural validation is never relaxed on the envelope:
// the input must be valid UTF-8, a single JSON object with no duplicate
// top-level keys, exact-case member matching, and no trailing tokens. Unknown
// additive top-level fields are ignored for protocol v1 forward compatibility.
//
// Nested `params` and `result` values are captured in a single pass as raw JSON
// so operation handlers validate them with decodeParams while preserving
// request ID correlation and operation-specific error codes.
func decodeWireFrame(raw []byte, frame *wireFrame) error {
	if !utf8.Valid(raw) {
		return errors.New("request frame contains invalid UTF-8")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("request frame must be a JSON object")
	}
	*frame = wireFrame{}
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed), jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '{' {
		return errors.New("request frame must be a JSON object")
	}
	seen := make(map[string]struct{}, 6)
	for dec.PeekKind() != '}' {
		nameTok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		key := nameTok.String()
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: %q", jsontext.ErrDuplicateName, key)
		}
		seen[key] = struct{}{}
		switch key {
		case "id":
			val, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if err := jsonv2.Unmarshal(val, &frame.ID); err != nil {
				return err
			}
		case "op":
			val, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if err := jsonv2.Unmarshal(val, &frame.Op); err != nil {
				return err
			}
		case "params":
			val, err := dec.ReadValue()
			if err != nil {
				return err
			}
			frame.Params = append(json.RawMessage(nil), val...)
		case "ok":
			val, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if err := jsonv2.Unmarshal(val, &frame.OK); err != nil {
				return err
			}
		case "result":
			val, err := dec.ReadValue()
			if err != nil {
				return err
			}
			frame.Result = append(json.RawMessage(nil), val...)
		case "error":
			val, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if err := jsonv2.Unmarshal(val, &frame.Error); err != nil {
				return err
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return err
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing token after request frame")
	}
	return nil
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
