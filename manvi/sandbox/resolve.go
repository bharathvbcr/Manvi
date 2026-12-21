package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
)

// IsolationResolveRequest describes a caller's isolation requirements for
// ResolveEffectiveIsolation.
type IsolationResolveRequest struct {
	Provider string
	Mode     string
	Policy   *IsolationPolicy
	// GOOS optionally overrides runtime.GOOS for owner resolution.
	// When empty, runtime.GOOS is used.
	GOOS string
	// SkipLauncherProbe, when true, skips ProbeLauncherForEgress even when the
	// resolved owner is OwnerWaylodeBwrap or OwnerWaylodeSeatbelt.
	SkipLauncherProbe bool
}

// ResolveEffectiveIsolation is the single authoritative isolation resolver for
// managed runners and coding agent adapters. It encapsulates:
//   - CurrentIsolationPosture() for parent containment posture,
//   - CanSpawnChild() for monotonic containment enforcement,
//   - DetectOuterContainer() for verified outer-container boundary detection,
//   - ResolveSandboxOwner() for single-owner containment selection, and
//   - ProbeLauncherForEgress() for host OS sandbox launcher readiness.
func ResolveEffectiveIsolation(ctx context.Context, req IsolationResolveRequest) (*EffectiveIsolation, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	goos := strings.TrimSpace(req.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}

	reqPosture := PostureNative
	reqRuntime := RuntimeAuto
	reqEgress := EgressOpen
	var reqLimits ResourceLimits
	var allowedDomains []string
	if req.Policy != nil {
		if req.Policy.Posture != "" {
			reqPosture = req.Policy.Posture
		}
		if req.Policy.Runtime != "" {
			reqRuntime = req.Policy.Runtime
		}
		if req.Policy.Egress.Mode != "" {
			reqEgress = req.Policy.Egress.Mode
		}
		reqLimits = req.Policy.Limits
		allowedDomains = req.Policy.Egress.AllowedDomains
	}

	if !reqPosture.Valid() {
		return nil, nil, fmt.Errorf("sandbox: unsupported isolation posture %q", reqPosture)
	}
	if reqRuntime != "" && !reqRuntime.Valid() {
		return nil, nil, fmt.Errorf("sandbox: invalid isolation runtime %q", reqRuntime)
	}
	if !reqEgress.Valid() {
		return nil, nil, fmt.Errorf("sandbox: invalid isolation egress mode %q", reqEgress)
	}

	parentPosture := CurrentIsolationPosture()
	outerOwner, outerVerified := DetectOuterContainer()
	if outerVerified {
		outerOwner = refineVerifiedOuterOwner(outerOwner, reqRuntime)
	}

	switch reqPosture {
	case PostureNative:
		if !CanSpawnChild(parentPosture, PostureNative) {
			return nil, nil, fmt.Errorf("sandbox: monotonic containment refusal: parent posture %q cannot spawn child with posture %q",
				parentPosture, PostureNative)
		}
		return &EffectiveIsolation{
			Owner:      OwnerNone,
			Posture:    PostureNative,
			Runtime:    reqRuntime,
			EgressMode: reqEgress,
			Limits:     reqLimits,
		}, nil, nil

	case PostureContained:
		if outerVerified {
			if !CanSpawnChild(parentPosture, PostureContainer) {
				return nil, nil, fmt.Errorf("sandbox: monotonic containment refusal: parent posture %q cannot spawn child with posture %q",
					parentPosture, PostureContainer)
			}
			env := []string{
				"WAYLODE_ISOLATION_POSTURE=" + string(PostureContainer),
				"WAYLODE_SANDBOX_OWNER=" + string(outerOwner),
				"WAYLODE_EGRESS_MODE=" + string(reqEgress),
			}
			return &EffectiveIsolation{
				Owner:      outerOwner,
				Posture:    PostureContainer,
				Runtime:    reqRuntime,
				EgressMode: reqEgress,
				Limits:     reqLimits,
			}, env, nil
		}
		if !CanSpawnChild(parentPosture, PostureContained) {
			return nil, nil, fmt.Errorf("sandbox: monotonic containment refusal: parent posture %q cannot spawn child with posture %q",
				parentPosture, PostureContained)
		}
		owner, err := ResolveSandboxOwner(req.Provider, PostureContained, goos)
		if err != nil {
			return nil, nil, fmt.Errorf("sandbox: contained isolation unavailable for %q: %w", req.Provider, err)
		}
		if strings.EqualFold(strings.TrimSpace(req.Provider), "claude") && strings.EqualFold(strings.TrimSpace(req.Mode), "bypass") {
			return nil, nil, errors.New("sandbox: contained isolation cannot be enforced for claude in bypass mode without an outer container")
		}
		if !req.SkipLauncherProbe && (owner == OwnerWaylodeBwrap || owner == OwnerWaylodeSeatbelt) {
			if err := ProbeLauncherForEgress(ctx, reqEgress); err != nil {
				return nil, nil, fmt.Errorf("sandbox: contained isolation probe failed: %w", err)
			}
		}
		env := []string{
			"WAYLODE_ISOLATION_POSTURE=" + string(PostureContained),
			"WAYLODE_SANDBOX_OWNER=" + string(owner),
			"WAYLODE_EGRESS_MODE=" + string(reqEgress),
		}
		if len(allowedDomains) > 0 {
			env = append(env, "WAYLODE_EGRESS_ALLOWED_DOMAINS="+strings.Join(allowedDomains, ","))
		}
		return &EffectiveIsolation{
			Owner:      owner,
			Posture:    PostureContained,
			Runtime:    reqRuntime,
			EgressMode: reqEgress,
			Limits:     reqLimits,
		}, env, nil

	case PostureContainer:
		if !CanSpawnChild(parentPosture, PostureContainer) {
			return nil, nil, fmt.Errorf("sandbox: monotonic containment refusal: parent posture %q cannot spawn child with posture %q",
				parentPosture, PostureContainer)
		}
		if !outerVerified {
			return nil, nil, errors.New("sandbox: container isolation requested, but process is not running inside a verified container boundary")
		}
		env := []string{
			"WAYLODE_ISOLATION_POSTURE=" + string(PostureContainer),
			"WAYLODE_SANDBOX_OWNER=" + string(outerOwner),
			"WAYLODE_EGRESS_MODE=" + string(reqEgress),
		}
		if reqRuntime != "" {
			env = append(env, "WAYLODE_CONTAINER_RUNTIME="+string(reqRuntime))
		}
		return &EffectiveIsolation{
			Owner:      outerOwner,
			Posture:    PostureContainer,
			Runtime:    reqRuntime,
			EgressMode: reqEgress,
			Limits:     reqLimits,
		}, env, nil

	default:
		return nil, nil, fmt.Errorf("sandbox: unsupported isolation posture %q", reqPosture)
	}
}

// refineVerifiedOuterOwner applies reqRuntime as a fallback owner hint ONLY
// after DetectOuterContainer has already verified the outer container boundary
// and neither WAYLODE_SANDBOX_OWNER nor WAYLODE_CONTAINER_RUNTIME named a more
// specific boundary kind.
func refineVerifiedOuterOwner(detected SandboxOwner, reqRuntime ContainerRuntimeKind) SandboxOwner {
	if detected != OwnerOCIContainer {
		return detected
	}
	if strings.TrimSpace(os.Getenv("WAYLODE_SANDBOX_OWNER")) != "" ||
		strings.TrimSpace(os.Getenv("WAYLODE_CONTAINER_RUNTIME")) != "" {
		return detected
	}
	switch reqRuntime {
	case RuntimeAppleContainer:
		return OwnerAppleMicroVM
	case RuntimeRemoteSSH:
		return OwnerRemoteContainer
	default:
		return detected
	}
}
