package hosttelemetry

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// DefaultForgeStatusMaxAge is the maximum age of a forge_status updated
	// timestamp before consumers treat the status as stale.
	DefaultForgeStatusMaxAge = 20 * time.Second
	// DefaultForgeMaxQueue is the default combined native + CI lease queue cap.
	DefaultForgeMaxQueue = 6
)

// ForgeStatusGate is the shared v1 forge_status subset evaluated by both
// forge-route and Manvi to decide whether Forge currently has available
// capacity.
type ForgeStatusGate struct {
	Envelope
	Updated    *time.Time     `json:"updated"`
	Tier       string         `json:"tier"`
	Reasons    []string       `json:"reasons,omitempty"`
	GPUTier    string         `json:"gpu_tier,omitempty"`
	GPUReasons []string       `json:"gpu_reasons,omitempty"`
	Slots      map[string]int `json:"slots_in_force"`
	// Running holds the active jobs undecoded. It never affects availability.
	Running      []jsontext.Value `json:"running,omitempty"`
	Queue        []jsontext.Value `json:"queue"`
	Leases       []jsontext.Value `json:"leases,omitempty"`
	LeaseWaiting []jsontext.Value `json:"lease_waiting,omitempty"`
	Draining     bool             `json:"draining,omitempty"`
	DrainReason  string           `json:"drain_reason,omitempty"`
	Paused       bool             `json:"paused,omitempty"`
	PauseReason  string           `json:"pause_reason,omitempty"`
	// ClassETASec is the scheduler's wait estimate per class for its own
	// queue, in seconds. Older producers leave it out.
	ClassETASec map[string]float64 `json:"class_eta_sec,omitempty"`
	// ActiveDedupe lists hashed digests of active jobs. It never affects
	// availability; it is named here because the v1 contract carries it.
	ActiveDedupe []jsontext.Value `json:"active_dedupe,omitempty"`
}

// ForgeAvailabilityOptions configures EvaluateForgeAvailability.
type ForgeAvailabilityOptions struct {
	Now          time.Time
	MaxAge       time.Duration
	MaxClockSkew time.Duration
	Class        string
	// MaxClassETA caps class_eta_sec[Class]. When it is set and the status
	// reports that estimate, the estimate judges the scheduler's own queue and
	// MaxQueue then bounds only lease_waiting, which the estimate does not
	// cover. Zero, or a status without the estimate, leaves MaxQueue alone.
	MaxClassETA time.Duration
	MaxQueue    int
}

// ForgeAvailability is the outcome of evaluating a ForgeStatusGate.
type ForgeAvailability struct {
	Available     bool
	Tier          string
	Reason        string
	Stale         bool
	QueueDepth    int
	ActiveLeases  int
	WaitingLeases int
}

// ParseForgeStatusGate unmarshals a v1 forge_status JSON payload into a
// ForgeStatusGate and validates its SchemaVersion and Kind envelope fields.
// Additional producer fields from spool.Status are ignored so consumers only
// need the shared availability subset.
func ParseForgeStatusGate(data []byte) (ForgeStatusGate, error) {
	var gate ForgeStatusGate
	if err := json.Unmarshal(data, &gate); err != nil {
		return ForgeStatusGate{}, err
	}
	if gate.SchemaVersion != SchemaVersion {
		return ForgeStatusGate{}, fmt.Errorf("%w: got %d, want %d", ErrUnsupportedVersion, gate.SchemaVersion, SchemaVersion)
	}
	if gate.Kind != KindForgeStatus {
		return ForgeStatusGate{}, fmt.Errorf("%w: got %q, want %q", ErrUnexpectedKind, gate.Kind, KindForgeStatus)
	}
	return gate, nil
}

// EvaluateForgeAvailability applies the shared ordered availability checks to
// gate: timestamp validity, staleness, paused, draining, tier (and GPU tier
// when Class == "gpu"), slots_in_force (class-specific or overall), and
// the wait: class_eta_sec[Class] against MaxClassETA when both are present,
// otherwise combined queue depth len(queue) + len(lease_waiting) >= maxQueue.
func EvaluateForgeAvailability(gate ForgeStatusGate, opts ForgeAvailabilityOptions) ForgeAvailability {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultForgeStatusMaxAge
	}
	maxQueue := opts.MaxQueue
	if maxQueue <= 0 {
		maxQueue = DefaultForgeMaxQueue
	}
	class := strings.ToLower(strings.TrimSpace(opts.Class))
	tier := strings.ToLower(strings.TrimSpace(gate.Tier))
	queueDepth := len(gate.Queue) + len(gate.LeaseWaiting)

	unavailable := func(reason string, stale bool) ForgeAvailability {
		return ForgeAvailability{
			Available:     false,
			Tier:          tier,
			Reason:        reason,
			Stale:         stale,
			QueueDepth:    queueDepth,
			ActiveLeases:  len(gate.Leases),
			WaitingLeases: len(gate.LeaseWaiting),
		}
	}

	if gate.Updated == nil || gate.Updated.IsZero() {
		return unavailable("forge status has no updated timestamp", false)
	}
	if checkTimestampSkew(*gate.Updated, now, opts.MaxClockSkew) != nil {
		return unavailable(fmt.Sprintf("forge status updated timestamp is in the future (%s ahead)", gate.Updated.Sub(now).Round(time.Second)), false)
	}
	if age := now.Sub(*gate.Updated); age > maxAge {
		return unavailable(fmt.Sprintf("forge status is stale (%s old)", age.Round(time.Second)), true)
	}
	if gate.Paused {
		reason := "forge scheduler paused"
		if pr := strings.TrimSpace(gate.PauseReason); pr != "" {
			reason += ": " + pr
		}
		return unavailable(reason, false)
	}
	if gate.Draining {
		reason := "forge scheduler is draining"
		if dr := strings.TrimSpace(gate.DrainReason); dr != "" {
			reason += ": " + dr
		}
		return unavailable(reason, false)
	}
	if tier != "clear" && tier != "elevated" {
		reason := fmt.Sprintf("forge tier is %s", tier)
		if tier == "" {
			reason = "forge tier is unknown"
		}
		if len(gate.Reasons) > 0 {
			reason += " (" + strings.Join(gate.Reasons, "; ") + ")"
		}
		return unavailable(reason, false)
	}
	if class == "gpu" {
		gpuTier := strings.ToLower(strings.TrimSpace(gate.GPUTier))
		if gpuTier != "" && gpuTier != "clear" {
			reason := fmt.Sprintf("forge gpu tier is %s", gpuTier)
			if len(gate.GPUReasons) > 0 {
				reason += " (" + strings.Join(gate.GPUReasons, "; ") + ")"
			}
			return unavailable(reason, false)
		}
	}
	if gate.Slots == nil {
		return unavailable("forge status has no slots_in_force", false)
	}
	if class != "" {
		if gate.Slots[class] <= 0 {
			return unavailable(fmt.Sprintf("forge has 0 %s slots available at tier %s", class, tier), false)
		}
	} else {
		if gate.Slots["heavy"] <= 0 && gate.Slots["light"] <= 0 {
			return unavailable(fmt.Sprintf("forge has 0 slots available at tier %s", tier), false)
		}
	}
	waiting := queueDepth
	if eta, ok := gate.ClassETASec[class]; ok && class != "" && opts.MaxClassETA > 0 {
		if math.IsNaN(eta) || math.IsInf(eta, 0) || eta < 0 {
			return unavailable(fmt.Sprintf("forge status has invalid %s queue ETA", class), false)
		}
		if limit := opts.MaxClassETA.Seconds(); eta > limit {
			return unavailable(fmt.Sprintf("forge %s queue ETA %.0fs exceeds limit %.0fs", class, eta, limit), false)
		}
		waiting = len(gate.LeaseWaiting)
	}
	if waiting >= maxQueue {
		return unavailable(fmt.Sprintf("forge queue is full (%d/%d)", waiting, maxQueue), false)
	}

	reason := fmt.Sprintf("forge tier %s available", tier)
	if class != "" {
		reason = fmt.Sprintf("forge tier %s with %d %s slot(s) and queue depth %d", tier, gate.Slots[class], class, queueDepth)
	}
	return ForgeAvailability{
		Available:     true,
		Tier:          tier,
		Reason:        reason,
		QueueDepth:    queueDepth,
		ActiveLeases:  len(gate.Leases),
		WaitingLeases: len(gate.LeaseWaiting),
	}
}
