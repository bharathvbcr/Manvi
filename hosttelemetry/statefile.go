package hosttelemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DefaultMaxAge is the maximum age of a published state-file snapshot before
// consumers treat it as stale and fall back to direct kernel sampling.
const DefaultMaxAge = 10 * time.Second

const maxStateFileBytes = 64 << 10

// DefaultStatePath returns the canonical path of memguard's atomic host state
// file: ~/Library/Caches/memguard/state.json on macOS and
// ~/.cache/memguard/state.json (or $XDG_CACHE_HOME/memguard/state.json) on
// Linux.
func DefaultStatePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Caches", "memguard", "state.json")
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(filepath.Clean(xdg), "memguard", "state.json")
	}
	return filepath.Join(home, ".cache", "memguard", "state.json")
}

// WriteSnapshotAtomic writes snap as JSON to path using a temp file in the
// same directory followed by an atomic rename.
//
// Guardrails:
//   - Parent directory is created with mode 0700 if absent and verified to be a
//     user-owned non-symlink directory.
//   - Symlinks at the parent directory or target path are rejected before
//     writing and before renaming.
//   - Temp file is written with mode 0600, fsynced, and removed on any error so
//     no partial JSON or stray temporary files are left behind.
func WriteSnapshotAtomic(path string, snap HostSnapshot) error {
	path = strings.TrimSpace(path)
	if path == "" || strings.ContainsRune(path, '\x00') {
		return errors.New("hosttelemetry: invalid state file path")
	}
	path = filepath.Clean(path)
	dir := filepath.Dir(path)

	if err := ensureSafeDir(dir); err != nil {
		return err
	}
	if err := rejectSymlinkTarget(path); err != nil {
		return err
	}

	payload, err := MarshalEnvelope(&snap, KindHostSnapshot)
	if err != nil {
		return fmt.Errorf("hosttelemetry: marshal snapshot: %w", err)
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("hosttelemetry: create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hosttelemetry: chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hosttelemetry: write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hosttelemetry: sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("hosttelemetry: close temp state file: %w", err)
	}

	if err := rejectSymlinkTarget(path); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("hosttelemetry: rename state file: %w", err)
	}
	cleanup = false
	return nil
}

// ReadSnapshotFresh reads a HostSnapshot from path if it exists, is a trusted
// user-owned non-symlink regular file (not group- or world-writable), decodes
// as a forward-compatible schema_version=1 host_snapshot envelope, validates
// any supplied daemon tier fields, is not future-dated (> now), and is no older
// than maxAge (defaults to DefaultMaxAge = 10s when <= 0).
func ReadSnapshotFresh(path string, now time.Time, maxAge time.Duration) (HostSnapshot, bool, error) {
	path = strings.TrimSpace(path)
	if path == "" || strings.ContainsRune(path, '\x00') {
		return HostSnapshot{}, false, nil
	}
	path = filepath.Clean(path)
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	if now.IsZero() {
		now = time.Now()
	}

	data, err := ReadTrustedFile(path, maxStateFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HostSnapshot{}, false, nil
		}
		slog.Warn("hosttelemetry: rejected untrusted state file", "path", path, "err", err)
		return HostSnapshot{}, false, err
	}

	var snap HostSnapshot
	if err := DecodeEnvelope(data, KindHostSnapshot, &snap); err != nil {
		wrapped := fmt.Errorf("hosttelemetry: decode state file %q: %w", path, err)
		slog.Warn("hosttelemetry: rejected state file envelope", "path", path, "err", wrapped)
		return HostSnapshot{}, false, wrapped
	}
	if snap.Tier != "" || snap.RawTier != "" {
		if err := ValidateTierContract(snap.SchemaVersion, snap.Tier, snap.RawTier); err != nil {
			return HostSnapshot{}, false, fmt.Errorf("hosttelemetry: state file %q: %w", path, err)
		}
	}
	if snap.SampledAtUnixMS <= 0 {
		return HostSnapshot{}, false, nil
	}
	nowMS := now.UnixMilli()
	if snap.SampledAtUnixMS > nowMS {
		err := fmt.Errorf("%w: state file %q sampled_at_unix_ms %d is after now %d", ErrFutureTimestamp, path, snap.SampledAtUnixMS, nowMS)
		slog.Warn("hosttelemetry: rejected future-dated state file", "path", path, "sampled_at_unix_ms", snap.SampledAtUnixMS, "now_unix_ms", nowMS, "err", err)
		return HostSnapshot{}, false, err
	}
	age := time.Duration(nowMS-snap.SampledAtUnixMS) * time.Millisecond
	if age > maxAge {
		return HostSnapshot{}, false, nil
	}
	return snap, true, nil
}

// ReadOrSample reads a fresh snapshot from statePath (defaulting to
// DefaultStatePath if empty) when younger than maxAge (defaulting to
// DefaultMaxAge = 10s). When the state file is missing, unreadable, or stale,
// it falls back to direct kernel sampling via Sample(ctx, diskPath).
//
// The returned source string is "state-file" or "direct".
func ReadOrSample(ctx context.Context, statePath, diskPath string, now time.Time, maxAge time.Duration) (HostSnapshot, string) {
	if strings.TrimSpace(statePath) == "" {
		statePath = DefaultStatePath()
	}
	if statePath != "" {
		if snap, fresh, err := ReadSnapshotFresh(statePath, now, maxAge); err == nil && fresh {
			return snap, "state-file"
		}
	}
	snap := Sample(ctx, diskPath)
	if snap.SampledAtUnixMS == 0 {
		if now.IsZero() {
			now = time.Now()
		}
		snap.SampledAtUnixMS = now.UnixMilli()
	}
	return snap, "direct"
}

func rejectSymlinkTarget(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("hosttelemetry: lstat state file %q: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("hosttelemetry: refusing to write symlink state file %q", path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("hosttelemetry: state file %q is not a regular file", path)
	}
	return nil
}
