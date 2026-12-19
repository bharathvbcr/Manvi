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

// wireFrame is the NDJSON envelope shared by incoming requests and reverse
// host RPC responses.
type wireFrame struct {
	ID     string
	Op     string
	Params json.RawMessage
	OK     *bool
	Result json.RawMessage
	Error  *Error
}

// decodeWireFrame decodes one NDJSON wire line with jsontext.Decoder,
// enforcing valid UTF-8 (including no lone surrogates), single JSON object
// framing, no trailing tokens, exact lowercase envelope member names, and
// top-level envelope key uniqueness. Nested params duplicate-key checks are
// intentionally deferred to the router gate and operation handlers so
// operations with domain-specific inline error codes (such as harness.resolve)
// can enforce their own contracts while preserving request-id correlation.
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
	seen := make(map[string]struct{}, 6)
	var frame wireFrame
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return wireFrame{}, err
		}
		if keyTok.Kind() != '"' {
			return wireFrame{}, errors.New("expected object member name")
		}
		key := keyTok.String()
		if _, dup := seen[key]; dup {
			return wireFrame{}, fmt.Errorf("duplicate envelope key %q", key)
		}
		seen[key] = struct{}{}

		val, err := dec.ReadValue()
		if err != nil {
			return wireFrame{}, err
		}
		switch key {
		case "id":
			if err := jsonv2.Unmarshal(val, &frame.ID); err != nil {
				return wireFrame{}, fmt.Errorf("envelope id: %w", err)
			}
		case "op":
			if err := jsonv2.Unmarshal(val, &frame.Op); err != nil {
				return wireFrame{}, fmt.Errorf("envelope op: %w", err)
			}
		case "params":
			frame.Params = append(json.RawMessage(nil), val...)
		case "ok":
			if !bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
				var okVal bool
				if err := jsonv2.Unmarshal(val, &okVal); err != nil {
					return wireFrame{}, fmt.Errorf("envelope ok: %w", err)
				}
				frame.OK = &okVal
			}
		case "result":
			frame.Result = append(json.RawMessage(nil), val...)
		case "error":
			if !bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
				var e Error
				if err := jsonv2.Unmarshal(val, &e); err != nil {
					return wireFrame{}, fmt.Errorf("envelope error: %w", err)
				}
				frame.Error = &e
			}
		default:
			switch strings.ToLower(key) {
			case "id", "op", "params", "ok", "result", "error":
				return wireFrame{}, fmt.Errorf("envelope key %q must be lowercase", key)
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return wireFrame{}, err
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err == nil {
			return wireFrame{}, errors.New("request line contains trailing data")
		}
		return wireFrame{}, err
	}
	return frame, nil
}
