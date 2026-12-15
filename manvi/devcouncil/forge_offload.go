package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// PressureSnapshotSchemaVersion matches forge-route's versioned
// FORGE_ROUTE_PRESSURE_STATE JSON schema.
const PressureSnapshotSchemaVersion = 1

// PressureSnapshot is the versioned JSON pressure contract passed from Manvi
// to forge-route via FORGE_ROUTE_PRESSURE_STATE and consulted by exec_tools.go
// when clamping local build parallelism.
type PressureSnapshot struct {
	Version                int       `json:"version"`
	Tier                   string    `json:"tier,omitempty"`
	PressureLevel          int       `json:"pressure_level"`
	Load1                  float64   `json:"load1"`
	SwapUsedFrac           float64   `json:"swap_used_frac"`
	SwapHot                bool      `json:"swap_hot"`
	RecommendedMaxParallel int       `json:"recommended_max_parallel,omitempty"`
	Source                 string    `json:"source,omitempty"`
	SampledAt              time.Time `json:"sampled_at"`
}

// forgeRouteFallbackCode matches forge-route's ExitLocalFallback (78):
// returned when forge-route decides not to offload (calm Mac, ineligible
// command, Forge Severe/unreachable/Windows) so Manvi runs the command
// locally inside its own containment.
const forgeRouteFallbackCode = 78

// defaultForgeOffloadTimeout is the default deadline for commands offloaded to
// Forge, matching forge-sched's light-class runtime and decoupled from the
// 5-minute local execution timeout.
const defaultForgeOffloadTimeout = 45 * time.Minute

// maxForgeOffloadTimeout caps any configured offload deadline so a typo cannot
// leave an agent-authored command running unattended for days.
const maxForgeOffloadTimeout = 4 * time.Hour

// forgeRouteEnvAllowlist are non-secret configuration variables passed to
// forge-route on top of sanitizedEnv. Operator credentials and API keys are
// never forwarded.
var forgeRouteEnvAllowlist = []string{
	"FORGE_HOST",
	"FORGE_ACCOUNT",
	"FORGE_SCHED_REMOTE",
	"FORGE_SCHED_REMOTE_BASE",
	"FORGE_SCHED_REPO_CONFIG",
	"FORGE_ROUTE_FORCE",
	"FORGE_ROUTE_LOAD1_THRESHOLD",
	"FORGE_ROUTE_PRESSURE_THRESHOLD",
	"FORGE_ROUTE_SWAP_THRESHOLD",
	"FORGE_ROUTE_PROBE_TIMEOUT",
	"FORGE_ROUTE_CACHE_FILE",
	"FORGE_ROUTE_CACHE_TTL",
	"FORGE_ROUTE_MEMGUARD_LOG",
	"FORGE_ROUTE_PRESSURE_STATE",
	"CLAUDE_CONFIG_DIR",
}

var offloadCandidateRe = regexp.MustCompile(`(\bgo\s+test\b|\bcargo\s+(test|clippy)\b|(^|[\s;&|(/])verify\.sh(\s|$|[;&|])|\bci[-_:]local\b)`)

func looksOffloadableCommand(command string) bool {
	return offloadCandidateRe.MatchString(command)
}

// forgeOffloadEnabled reports whether the operator opted in to forge-route
// offload. It is off unless MANVI_FORGE_OFFLOAD names a true value: sending an
// agent-authored command to another executor runs it outside this process's
// containment, so it is never a default, and a forge-route that merely happens
// to be installed does not turn it on.
func forgeOffloadEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_FORGE_OFFLOAD"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// resolveForgeRouteBin is the forge-route binary to offload through, or ""
// when offload is not to happen.
//
// The binary is named explicitly (Deps.ForgeRouteBin, else
// MANVI_FORGE_ROUTE_BIN) and never looked up on PATH. It must be absolute and
// must not live inside the repository the agent writes to; otherwise a file
// the agent wrote would run uncontained in its place. Anything else resolves to
// "" and the command runs locally under containment.
func (r *Registry) resolveForgeRouteBin() string {
	if !forgeOffloadEnabled() {
		return ""
	}
	bin := r.deps.ForgeRouteBin
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("MANVI_FORGE_ROUTE_BIN"))
	}
	if bin == "" || !filepath.IsAbs(bin) {
		return ""
	}
	if r.deps.Root != "" && pathWithin(r.deps.Root, bin) {
		return ""
	}
	return bin
}

// forgeOffloadTimeout returns the active deadline for commands offloaded via
// forge-route: Deps.ForgeOffloadTimeout if positive, else
// MANVI_FORGE_OFFLOAD_TIMEOUT, else 45 minutes. A set but unparseable or
// non-positive MANVI_FORGE_OFFLOAD_TIMEOUT is an error, never a silent
// fallback to the default. Any value above 4 hours is capped to 4 hours.
func (r *Registry) forgeOffloadTimeout() (time.Duration, error) {
	if r.deps.ForgeOffloadTimeout > 0 {
		return min(r.deps.ForgeOffloadTimeout, maxForgeOffloadTimeout), nil
	}
	raw := strings.TrimSpace(os.Getenv("MANVI_FORGE_OFFLOAD_TIMEOUT"))
	if raw == "" {
		return defaultForgeOffloadTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("MANVI_FORGE_OFFLOAD_TIMEOUT=%q is not a duration such as 45m: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("MANVI_FORGE_OFFLOAD_TIMEOUT=%q must be a positive duration", raw)
	}
	return min(d, maxForgeOffloadTimeout), nil
}

// willOffload reports whether this command would be handed to forge-route:
// it looks like a heavy build or test and offload is enabled with a usable
// binary. It lets execCommand validate offload-only settings before anything
// runs, without tripping on them for commands that stay local.
func (r *Registry) willOffload(command string) bool {
	return looksOffloadableCommand(command) && r.resolveForgeRouteBin() != ""
}

// forgeSSHAgentEnabled reports the second, separate opt-in for forwarding
// SSH_AUTH_SOCK to forge-route. MANVI_FORGE_OFFLOAD alone never forwards it.
func forgeSSHAgentEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_FORGE_OFFLOAD_SSH_AGENT"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// validSSHAuthSock returns SSH_AUTH_SOCK when it names an existing Unix domain
// socket, owned by the current user, at an absolute path outside dir (the
// agent-writable repository root), or "" otherwise. It is forwarded exclusively to forge-route so ssh-agent
// keys work without exposing SSH_AUTH_SOCK to local agent-authored commands.
func validSSHAuthSock(dir string) string {
	sock, ok := os.LookupEnv("SSH_AUTH_SOCK")
	if !ok || sock == "" || !filepath.IsAbs(sock) {
		return ""
	}
	if dir != "" && pathWithin(dir, sock) {
		return ""
	}
	info, err := os.Stat(sock)
	if err != nil || info.Mode()&os.ModeSocket == 0 || !ownedByCurrentUser(info) {
		return ""
	}
	return sock
}

func forgeRouteEnv(dir string) []string {
	return forgeRouteEnvWithPressure(dir, nil)
}

func forgeRouteEnvWithPressure(dir string, snap *PressureSnapshot) []string {
	env := sanitizedEnv(dir)
	var snapJSON string
	if snap != nil {
		cp := *snap
		if cp.Version == 0 {
			cp.Version = PressureSnapshotSchemaVersion
		}
		if cp.SampledAt.IsZero() {
			cp.SampledAt = time.Now().UTC()
		}
		if b, err := json.Marshal(cp); err == nil {
			snapJSON = string(b)
		}
	}
	for _, name := range forgeRouteEnvAllowlist {
		if name == "FORGE_ROUTE_PRESSURE_STATE" && snapJSON != "" {
			continue
		}
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	if snapJSON != "" {
		env = append(env, "FORGE_ROUTE_PRESSURE_STATE="+snapJSON)
	}
	if !forgeSSHAgentEnabled() {
		return env
	}
	if sock := validSSHAuthSock(dir); sock != "" {
		env = append(env, "SSH_AUTH_SOCK="+sock)
	}
	return env
}

// tryForgeOffload attempts to offload an eligible heavy build/test command via
// forge-route after EvaluateCommand, EvaluateRedirectsOpsInRoot, and guardBegin
// have already succeeded. It returns offloaded=false whenever forge-route is
// unavailable, disabled, or requests local fallback (exit 78), so the caller
// falls back cleanly to local contained execution.
func (r *Registry) tryForgeOffload(ctx context.Context, command string) (outText string, exitCode int, timedOut bool, runErr error, offloaded bool) {
	if !looksOffloadableCommand(command) {
		return "", 0, false, nil, false
	}
	bin := r.resolveForgeRouteBin()
	if bin == "" {
		return "", 0, false, nil, false
	}
	var snapPtr *PressureSnapshot
	if r.deps.PressureSnapshot != nil {
		if snap, ok := r.deps.PressureSnapshot(); ok {
			snapPtr = &snap
		}
	}
	res := runProc(ctx, procSpec{
		argv:        []string{bin, "--no-local-fallback", "--dir", r.deps.Root, "--shell", command},
		dir:         r.deps.Root,
		env:         forgeRouteEnvWithPressure(r.deps.Root, snapPtr),
		stdoutLimit: 1024 * 1024,
		combined:    true,
	})
	if res.timedOut {
		return string(res.stdout), 0, true, nil, true
	}
	if res.failedToRun() {
		// Never block local execution if forge-route cannot be launched.
		return "", 0, false, nil, false
	}
	if res.exitCode == forgeRouteFallbackCode {
		return "", 0, false, nil, false
	}
	output := string(res.stdout)
	if res.stdoutNote != "" {
		output = strings.TrimRight(output, "\n") + "\n" + res.stdoutNote + "\n"
	}
	return output, res.exitCode, false, nil, true
}
