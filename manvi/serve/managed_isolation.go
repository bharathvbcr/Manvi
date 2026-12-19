package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// SetIsolationResolver configures a custom isolation resolver on the runner
// (used by tests to exercise Contained/Container isolation resolution
// deterministically without host container daemons).
func (r *ManagedRunner) SetIsolationResolver(fn func(context.Context, string, sandbox.IsolationPolicy) (sandbox.EffectiveIsolation, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.isolationResolver = fn
}

func parseManagedIsolation(raw json.RawMessage) (*sandbox.IsolationPolicy, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "", nil
	}
	var pol sandbox.IsolationPolicy
	if err := json.Unmarshal(trimmed, &pol); err != nil {
		return nil, "", fmt.Errorf("isolation policy must be a valid JSON object: %w", err)
	}
	if !pol.Posture.Valid() {
		return nil, "", fmt.Errorf("isolation policy has unknown posture %q", pol.Posture)
	}
	if pol.Egress.Mode == "" {
		pol.Egress.Mode = sandbox.EgressOpen
	}
	if !pol.Egress.Mode.Valid() {
		return nil, "", fmt.Errorf("isolation policy has unknown egress mode %q", pol.Egress.Mode)
	}
	if pol.Runtime == "" {
		pol.Runtime = sandbox.RuntimeAuto
	}
	if !pol.Runtime.Valid() {
		return nil, "", fmt.Errorf("isolation policy has unknown container runtime %q", pol.Runtime)
	}
	canon, err := json.Marshal(pol)
	if err != nil {
		return nil, "", fmt.Errorf("encoding canonical isolation policy: %w", err)
	}
	return &pol, string(canon), nil
}

func (r *ManagedRunner) resolveIsolation(ctx context.Context, provider string, pol sandbox.IsolationPolicy) (sandbox.EffectiveIsolation, error) {
	r.mu.Lock()
	resolver := r.isolationResolver
	r.mu.Unlock()
	if resolver != nil {
		return resolver(ctx, provider, pol)
	}
	return resolveManagedIsolationDefault(ctx, provider, pol, runtime.GOOS)
}

func resolveManagedIsolationDefault(ctx context.Context, provider string, pol sandbox.IsolationPolicy, goos string) (sandbox.EffectiveIsolation, error) {
	switch pol.Posture {
	case sandbox.PostureNative:
		return sandbox.EffectiveIsolation{
			Owner:      sandbox.OwnerNone,
			Posture:    sandbox.PostureNative,
			Runtime:    sandbox.RuntimeAuto,
			EgressMode: pol.Egress.Mode,
			Limits:     pol.Limits,
		}, nil

	case sandbox.PostureContained:
		owner, err := sandbox.ResolveSandboxOwner(provider, sandbox.PostureContained, goos)
		if err != nil {
			return sandbox.EffectiveIsolation{}, err
		}
		// When containment relies on the host OS sandbox rather than a
		// provider-native sandbox, verify that the OS backend (bwrap/pasta,
		// Landlock+seccomp fallback, or Seatbelt) can enforce the requested
		// egress mode fail-closed.
		if owner == sandbox.OwnerWaylodeBwrap || owner == sandbox.OwnerWaylodeSeatbelt {
			if err := sandbox.ProbeLauncherForEgress(ctx, pol.Egress.Mode); err != nil {
				return sandbox.EffectiveIsolation{}, fmt.Errorf("managed contained isolation unavailable: %w", err)
			}
		}
		return sandbox.EffectiveIsolation{
			Owner:      owner,
			Posture:    sandbox.PostureContained,
			Runtime:    sandbox.RuntimeAuto,
			EgressMode: pol.Egress.Mode,
			Limits:     pol.Limits,
		}, nil

	case sandbox.PostureContainer:
		resolvedRuntime, owner, err := resolveManagedContainerRuntime(pol.Runtime, goos)
		if err != nil {
			return sandbox.EffectiveIsolation{}, err
		}
		return sandbox.EffectiveIsolation{
			Owner:      owner,
			Posture:    sandbox.PostureContainer,
			Runtime:    resolvedRuntime,
			EgressMode: pol.Egress.Mode,
			Limits:     pol.Limits,
		}, nil

	default:
		return sandbox.EffectiveIsolation{}, fmt.Errorf("unsupported isolation posture %q", pol.Posture)
	}
}

func resolveManagedContainerRuntime(requested sandbox.ContainerRuntimeKind, goos string) (sandbox.ContainerRuntimeKind, sandbox.SandboxOwner, error) {
	type candidate struct {
		kind  sandbox.ContainerRuntimeKind
		owner sandbox.SandboxOwner
		bin   string
	}
	var candidates []candidate
	switch requested {
	case "", sandbox.RuntimeAuto:
		if goos == "darwin" {
			candidates = []candidate{
				{sandbox.RuntimeAppleContainer, sandbox.OwnerAppleMicroVM, "container"},
				{sandbox.RuntimeDocker, sandbox.OwnerOCIContainer, "docker"},
				{sandbox.RuntimePodman, sandbox.OwnerOCIContainer, "podman"},
				{sandbox.RuntimeKiri, sandbox.OwnerOCIContainer, "kiri"},
			}
		} else {
			candidates = []candidate{
				{sandbox.RuntimePodman, sandbox.OwnerOCIContainer, "podman"},
				{sandbox.RuntimeDocker, sandbox.OwnerOCIContainer, "docker"},
				{sandbox.RuntimeKiri, sandbox.OwnerOCIContainer, "kiri"},
			}
		}
	case sandbox.RuntimeDocker, sandbox.RuntimeOrbstack, sandbox.RuntimeColima, sandbox.RuntimeRancher:
		candidates = []candidate{{requested, sandbox.OwnerOCIContainer, "docker"}}
	case sandbox.RuntimePodman:
		candidates = []candidate{{requested, sandbox.OwnerOCIContainer, "podman"}}
	case sandbox.RuntimeKiri:
		candidates = []candidate{{requested, sandbox.OwnerOCIContainer, "kiri"}}
	case sandbox.RuntimeAppleContainer:
		candidates = []candidate{{requested, sandbox.OwnerAppleMicroVM, "container"}}
	case sandbox.RuntimeRemoteSSH:
		candidates = []candidate{{requested, sandbox.OwnerRemoteContainer, "ssh"}}
	default:
		return "", sandbox.OwnerNone, fmt.Errorf("unsupported container runtime %q", requested)
	}
	for _, c := range candidates {
		if _, err := exec.LookPath(c.bin); err == nil {
			return c.kind, c.owner, nil
		}
	}
	return "", sandbox.OwnerNone, errors.New("managed container isolation unavailable: no supported container runtime binary found on PATH")
}

func managedIsolationEnv(eff sandbox.EffectiveIsolation) []string {
	if eff.Posture == "" || eff.Posture == sandbox.PostureNative {
		return nil
	}
	env := []string{
		"WAYLODE_ISOLATION_POSTURE=" + string(eff.Posture),
		"WAYLODE_SANDBOX_OWNER=" + string(eff.Owner),
		"WAYLODE_EGRESS_MODE=" + string(eff.EgressMode),
	}
	if eff.Posture == sandbox.PostureContainer && strings.TrimSpace(string(eff.Runtime)) != "" {
		env = append(env, "WAYLODE_CONTAINER_RUNTIME="+string(eff.Runtime))
	}
	return env
}
