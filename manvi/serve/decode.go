package serve

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"unicode/utf8"
)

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
