package serve

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

// maxHostStateFileBytes bounds one read of the published state file, matching
// hosttelemetry's own limit.
const maxHostStateFileBytes = 64 << 10

// defaultSample is the steward's sampler when none is injected. It prefers
// memguard's published snapshot and falls back to sampling the kernel.
//
// A published snapshot is trusted only when it passes readHostStateSnapshot's
// checks and is newer than every sample already fed to the governor; disk
// space is always this steward's own statfs of DiskPath, whatever the
// snapshot says, since the publisher measured a volume of its own choosing.
func (s *HostResourceSteward) defaultSample(ctx context.Context) HostResourceSample {
	sample, _ := s.sampleStateOrDirect(ctx)
	return sample
}

func (s *HostResourceSteward) sampleStateOrDirect(ctx context.Context) (HostResourceSample, *hosttelemetry.HostSnapshot) {
	s.mu.RLock()
	mgSnapFn := s.memguardSnapshot
	last := s.lastObservedMS
	s.mu.RUnlock()
	if mgSnapFn != nil {
		if snap, ok := mgSnapFn(); ok && hosttelemetry.ValidateTierContract(snap.SchemaVersion, snap.Tier, snap.RawTier) == nil && checkHostStateSampledAt(snap.SampledAtUnixMS, s.now(), s.cfg.StateMaxAge) == nil {
			if snap.HasDaemonTier() {
				cp := snap.Clone()
				return s.withOwnDiskFree(SampleFromSnapshot(snap)), &cp
			}
			if snap.SampledAtUnixMS > last {
				return s.withOwnDiskFree(SampleFromSnapshot(snap)), nil
			}
		}
	}
	if !s.cfg.DisableStateFile && s.cfg.StateFile != "" {
		if snap, err := readHostStateSnapshot(s.cfg.StateFile, s.now(), s.cfg.StateMaxAge); err == nil {
			if snap.HasDaemonTier() {
				cp := snap.Clone()
				return s.withOwnDiskFree(SampleFromSnapshot(snap)), &cp
			}
			if snap.SampledAtUnixMS > last {
				return s.withOwnDiskFree(SampleFromSnapshot(snap)), nil
			}
		}
	}
	direct := hosttelemetry.Sample
	if s.cfg.directSample != nil {
		direct = s.cfg.directSample
	}
	return SampleFromSnapshot(direct(ctx, s.cfg.DiskPath)), nil
}

// withOwnDiskFree replaces a published snapshot's disk reading with a statfs
// of the steward's own DiskPath, naming the sensor missing when that fails.
func (s *HostResourceSteward) withOwnDiskFree(sample HostResourceSample) HostResourceSample {
	statfs := hostDiskFreeGiB
	if s.cfg.diskFreeGiB != nil {
		statfs = s.cfg.diskFreeGiB
	}
	sample.Missing = slices.DeleteFunc(slices.Clone(sample.Missing), func(name string) bool { return name == sensorDiskFreeGiB })
	if gib, ok := statfs(s.cfg.DiskPath); ok {
		sample.DiskFreeGiB = float64Ptr(gib)
	} else {
		sample.DiskFreeGiB = nil
		sample.Missing = append(sample.Missing, sensorDiskFreeGiB)
	}
	return sample
}

// errHostStateUntrusted marks a state file the steward refuses to read.
var (
	errHostStateUntrusted = errors.New("host state file is not trusted")
	errHostStateTooLarge  = fmt.Errorf("%w: exceeds size limit", errHostStateUntrusted)
)

// ErrUnsupportedSchemaVersion marks a state.json or status.json file that
// declares a schema version this build does not understand.
var ErrUnsupportedSchemaVersion = errors.New("unsupported telemetry schema version")

const supportedTelemetrySchemaVersion = 1

type telemetryVersionEnvelope struct {
	Version jsontext.Value `json:"version"`
}

func validateTelemetrySchemaVersion(raw jsontext.Value, kind string) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var v int
	if err := jsonv2.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("%w: %s has non-integer version %s (supported: %d)", ErrUnsupportedSchemaVersion, kind, trimmed, supportedTelemetrySchemaVersion)
	}
	if v != 0 && v != supportedTelemetrySchemaVersion {
		return fmt.Errorf("%w: %s version %d (supported: %d)", ErrUnsupportedSchemaVersion, kind, v, supportedTelemetrySchemaVersion)
	}
	return nil
}

// readHostStateSnapshot reads memguard's published state file under the rules
// the steward trusts it by. hosttelemetry.ReadSnapshotFresh is not used: it
// reads a file anyone could have written and accepts a sampled_at in the
// future as fresh forever. Here the file is opened without following a
// symlink, and the opened file must be a regular file owned by this user and
// writable by no one else. Its sampled_at must be positive, not after now,
// and no older than maxAge (hosttelemetry.DefaultMaxAge when <= 0).
func readHostStateSnapshot(path string, now time.Time, maxAge time.Duration) (hosttelemetry.HostSnapshot, error) {
	if maxAge <= 0 {
		maxAge = hosttelemetry.DefaultMaxAge
	}
	data, err := readTrustedLocalFile(path, maxHostStateFileBytes)
	if err != nil {
		return hosttelemetry.HostSnapshot{}, err
	}
	var snap hosttelemetry.HostSnapshot
	if err := hosttelemetry.DecodeEnvelope(data, hosttelemetry.KindHostSnapshot, &snap); err != nil {
		// A file whose envelope cannot be read is one the steward refuses to
		// read, so every decode rejection is also errHostStateUntrusted, the
		// same as an untrusted owner or mode; the version and field sentinels
		// stay in the chain for callers that tell those apart.
		var wrapped error
		if errors.Is(err, hosttelemetry.ErrUnsupportedVersion) {
			wrapped = fmt.Errorf("%w: %w: decode host state file %q: %w", errHostStateUntrusted, ErrUnsupportedSchemaVersion, path, err)
		} else {
			wrapped = fmt.Errorf("%w: decode host state file %q: %w", errHostStateUntrusted, path, err)
		}
		slog.Warn("serve: rejected host state file envelope", "path", path, "err", wrapped)
		return hosttelemetry.HostSnapshot{}, wrapped
	}
	if snap.Tier != "" || snap.RawTier != "" {
		if err := hosttelemetry.ValidateTierContract(snap.SchemaVersion, snap.Tier, snap.RawTier); err != nil {
			return hosttelemetry.HostSnapshot{}, fmt.Errorf("%w: %v", errHostStateUntrusted, err)
		}
	}
	return snap, checkHostStateSampledAt(snap.SampledAtUnixMS, now, maxAge)
}

// readTrustedLocalFile reads a file another local process publishes for this
// one to act on (memguard's host state, forge-route's status cache). It is
// opened without following a symlink, and the opened file must be a regular
// file owned by this user and writable by neither its group nor anyone else; it
// is read up to limit bytes and refused when larger. Platforms without the
// ownership check refuse every file.
func readTrustedLocalFile(path string, limit int) ([]byte, error) {
	f, err := openHostStateFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := hostStateFileTrusted(fi, os.Geteuid()); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%w: %q exceeds %d bytes", errHostStateTooLarge, path, limit)
	}
	return data, nil
}

// checkHostStateSampledAt accepts a snapshot time that is positive, not after
// now, and no older than maxAge. A future time would otherwise read as fresh
// until the clock caught up with it.
func checkHostStateSampledAt(sampledAtMS int64, now time.Time, maxAge time.Duration) error {
	if sampledAtMS <= 0 {
		return fmt.Errorf("%w: no sampled_at", errHostStateUntrusted)
	}
	nowMS := now.UnixMilli()
	if sampledAtMS > nowMS {
		return fmt.Errorf("%w: sampled_at %d is after now %d", errHostStateUntrusted, sampledAtMS, nowMS)
	}
	if time.Duration(nowMS-sampledAtMS)*time.Millisecond > maxAge {
		return fmt.Errorf("%w: sampled_at %d is older than %s", errHostStateUntrusted, sampledAtMS, maxAge)
	}
	return nil
}
