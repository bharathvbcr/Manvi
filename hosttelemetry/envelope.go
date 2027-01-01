package hosttelemetry

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// SchemaVersion is the current canonical version for state.json, status.json,
// and cachedProbe JSON envelopes shared across memguard, Manvi, and forge-sched.
const SchemaVersion = 1

// ForgeStatusSchemaVersionV2 is the v2 schema version for forge-sched
// status.json envelopes carrying elastic headroom floor/cooldown, rebalancing
// state, per-run live CPU weight/I/O ease, and priority-tiered class ETAs.
const ForgeStatusSchemaVersionV2 = 2

// MaxCrossHostClockSkew is the maximum forward clock skew tolerated for a
// timestamp produced on another host (for example Forge's status.updated
// compared against a Mac reader's local clock). Local-host timestamps
// (state.json sampled_at_unix_ms and probe cache fetched_at) remain strict at
// zero skew.
const MaxCrossHostClockSkew = 5 * time.Second

// Canonical envelope kinds for cross-repository JSON contracts.
const (
	KindHostSnapshot    = "host_snapshot"
	KindForgeStatus     = "forge_status"
	KindForgeProbeCache = "forge_probe_cache"
)

// Sentinel errors returned when decoding or validating a versioned envelope or
// its backing file.
var (
	ErrUnsupportedVersion = errors.New("hosttelemetry: unsupported schema_version")
	ErrUnexpectedKind     = errors.New("hosttelemetry: unexpected envelope kind")
	ErrUnknownField       = errors.New("hosttelemetry: unknown JSON field")
	ErrFutureTimestamp    = errors.New("hosttelemetry: timestamp is in the future")
	ErrUntrustedFile      = errors.New("hosttelemetry: file is not trusted")
)

// Envelope is embedded in versioned cross-repository JSON payloads
// (HostSnapshot, spool.Status, and router.cachedProbe) so every producer emits
// schema_version and kind and every consumer fails closed on contract drift.
type Envelope struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
}

// EnvelopeTarget is implemented by any struct embedding Envelope.
type EnvelopeTarget interface {
	EnvelopeHeader() *Envelope
}

// EnvelopeHeader returns a pointer to the embedded Envelope header.
func (e *Envelope) EnvelopeHeader() *Envelope { return e }

// PrepareEnvelope stamps SchemaVersion (when zero) and Kind (when empty) on
// target's embedded Envelope and verifies both match SchemaVersion and
// expectedKind.
func PrepareEnvelope(target EnvelopeTarget, expectedKind string) error {
	return PrepareEnvelopeVersion(target, expectedKind, SchemaVersion)
}

// PrepareEnvelopeVersion stamps the first allowed schema version (when zero;
// defaults to SchemaVersion if allowedVersions is empty) and Kind (when empty)
// on target's embedded Envelope, then verifies SchemaVersion is in
// allowedVersions and Kind matches expectedKind.
func PrepareEnvelopeVersion(target EnvelopeTarget, expectedKind string, allowedVersions ...int) error {
	if target == nil {
		return errors.New("hosttelemetry: nil envelope target")
	}
	hdr := target.EnvelopeHeader()
	if hdr == nil {
		return errors.New("hosttelemetry: nil envelope header")
	}
	if len(allowedVersions) == 0 {
		allowedVersions = []int{SchemaVersion}
	}
	if hdr.SchemaVersion == 0 {
		hdr.SchemaVersion = allowedVersions[0]
	} else if !slices.Contains(allowedVersions, hdr.SchemaVersion) {
		return fmt.Errorf("%w: got %d, want one of %v", ErrUnsupportedVersion, hdr.SchemaVersion, allowedVersions)
	}
	if expectedKind != "" {
		if hdr.Kind == "" {
			hdr.Kind = expectedKind
		} else if hdr.Kind != expectedKind {
			return fmt.Errorf("%w: got %q, want %q", ErrUnexpectedKind, hdr.Kind, expectedKind)
		}
	}
	return nil
}

// MarshalEnvelope validates and stamps the embedded Envelope header and
// marshals src to deterministic JSON using encoding/json/v2.
func MarshalEnvelope(src EnvelopeTarget, expectedKind string) ([]byte, error) {
	return MarshalEnvelopeVersion(src, expectedKind, SchemaVersion)
}

// MarshalEnvelopeVersion validates and stamps the embedded Envelope header
// against allowedVersions (defaulting to SchemaVersion when empty) and
// marshals src to deterministic JSON using encoding/json/v2.
func MarshalEnvelopeVersion(src EnvelopeTarget, expectedKind string, allowedVersions ...int) ([]byte, error) {
	if err := PrepareEnvelopeVersion(src, expectedKind, allowedVersions...); err != nil {
		return nil, err
	}
	return json.Marshal(src, json.Deterministic(true))
}

// DecodeEnvelope decodes JSON bytes into dst using encoding/json/v2, ignoring
// unknown additive JSON members so older v1 readers remain forward-compatible
// with newer v1 producers, while strictly validating that schema_version equals
// SchemaVersion and kind equals expectedKind (when non-empty).
func DecodeEnvelope(data []byte, expectedKind string, dst EnvelopeTarget) error {
	return decodeEnvelope(data, expectedKind, dst, false, SchemaVersion)
}

// DecodeEnvelopeVersions decodes JSON bytes into dst using encoding/json/v2,
// ignoring unknown additive JSON members while strictly validating that
// schema_version is in allowedVersions (defaulting to SchemaVersion when empty)
// and kind equals expectedKind (when non-empty).
func DecodeEnvelopeVersions(data []byte, expectedKind string, dst EnvelopeTarget, allowedVersions ...int) error {
	return decodeEnvelope(data, expectedKind, dst, false, allowedVersions...)
}

// DecodeEnvelopeStrict decodes JSON bytes into dst using encoding/json/v2 with
// RejectUnknownMembers(true), then validates that schema_version equals
// SchemaVersion and kind equals expectedKind (when non-empty). Use this in
// contract fixture and golden-file tests so CI detects misspelled keys.
func DecodeEnvelopeStrict(data []byte, expectedKind string, dst EnvelopeTarget) error {
	return decodeEnvelope(data, expectedKind, dst, true, SchemaVersion)
}

// DecodeEnvelopeStrictVersions decodes JSON bytes into dst with
// RejectUnknownMembers(true) and validates schema_version against
// allowedVersions (defaulting to SchemaVersion when empty) and expectedKind.
func DecodeEnvelopeStrictVersions(data []byte, expectedKind string, dst EnvelopeTarget, allowedVersions ...int) error {
	return decodeEnvelope(data, expectedKind, dst, true, allowedVersions...)
}

func decodeEnvelope(data []byte, expectedKind string, dst EnvelopeTarget, rejectUnknown bool, allowedVersions ...int) error {
	if dst == nil {
		return errors.New("hosttelemetry: nil decode target")
	}
	if len(allowedVersions) == 0 {
		allowedVersions = []int{SchemaVersion}
	}
	var opts []json.Options
	if rejectUnknown {
		opts = append(opts, json.RejectUnknownMembers(true))
	}
	if err := json.Unmarshal(data, dst, opts...); err != nil {
		if rejectUnknown && isUnknownMemberErr(err) {
			return fmt.Errorf("%w: %w", ErrUnknownField, err)
		}
		return err
	}
	hdr := dst.EnvelopeHeader()
	if hdr == nil {
		return errors.New("hosttelemetry: nil envelope header")
	}
	if !slices.Contains(allowedVersions, hdr.SchemaVersion) {
		return fmt.Errorf("%w: got %d, want one of %v", ErrUnsupportedVersion, hdr.SchemaVersion, allowedVersions)
	}
	if expectedKind != "" && hdr.Kind != expectedKind {
		return fmt.Errorf("%w: got %q, want %q", ErrUnexpectedKind, hdr.Kind, expectedKind)
	}
	return nil
}

func isUnknownMemberErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unknown object member name") || strings.Contains(msg, "unknown field")
}

// CheckRemoteTimestamp validates a timestamp produced on another host against
// the local reader's clock now. It returns a wrapped ErrFutureTimestamp when ts
// exceeds now by more than MaxCrossHostClockSkew. If now is zero, time.Now() is
// used; a zero ts is ignored so callers can report missing timestamps directly.
func CheckRemoteTimestamp(ts, now time.Time) error {
	return checkTimestampSkew(ts, now, MaxCrossHostClockSkew)
}

// checkTimestampSkew is CheckRemoteTimestamp with the caller's own allowance.
func checkTimestampSkew(ts, now time.Time, maxSkew time.Duration) error {
	if ts.IsZero() {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ts.After(now.Add(maxSkew)) {
		return fmt.Errorf("%w: remote timestamp %s is after now %s (max skew %s)", ErrFutureTimestamp, ts.UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano), maxSkew)
	}
	return nil
}

// ReadTrustedFile opens path without following a final symlink, verifies via
// fstat that the opened file is a regular file owned by the current effective
// UID and writable by neither group nor others, and reads up to maxBytes.
func ReadTrustedFile(path string, maxBytes int) ([]byte, error) {
	path = strings.TrimSpace(path)
	if path == "" || strings.ContainsRune(path, '\x00') {
		return nil, fmt.Errorf("%w: invalid path %q", ErrUntrustedFile, path)
	}
	path = filepath.Clean(path)
	f, err := openTrustedFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := ValidateTrustedFileInfo(fi, os.Geteuid()); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w: %q exceeds %d bytes", ErrUntrustedFile, path, maxBytes)
	}
	return data, nil
}
