package devcouncil

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/hosttelemetry/cmdclassify"
)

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

// forgeOffloadGracefulStop gives forge-route a bounded window after SIGTERM to
// invoke remote.Cancel over SSH before escalating to group SIGKILL.
const forgeOffloadGracefulStop = 7 * time.Second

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
	"FORGE_ROUTE_PRESSURE_THRESHOLD",
	"FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD",
	"FORGE_ROUTE_SWAP_MIB_THRESHOLD",
	"FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD",
	"FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD",
	"FORGE_ROUTE_PROBE_TIMEOUT",
	"FORGE_ROUTE_CACHE_FILE",
	"FORGE_ROUTE_CACHE_TTL",
	"FORGE_ROUTE_MEMGUARD_LOG",
	"FORGE_ROUTE_STATE_FILE",
	"FORGE_MAC_LEASE_SOCK",
	"MANVI_LEASE_SOCK",
	"CLAUDE_CONFIG_DIR",
}

func looksOffloadableCommand(command string) bool {
	plan := cmdclassify.Split(command, nil)
	return plan.Route == cmdclassify.RouteForge || plan.Route == cmdclassify.RouteSplit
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

// ResolveForgeRouteBin validates and returns the forge-route binary path, or ""
// when offload is disabled or the binary fails validation.
//
// The binary is named explicitly (override, else MANVI_FORGE_ROUTE_BIN) and
// never looked up on PATH. It must be absolute and must not live inside root
// (the agent-writable repository checkout); otherwise a file the agent wrote
// would run uncontained in its place.
func ResolveForgeRouteBin(root, override string) string {
	if !forgeOffloadEnabled() {
		return ""
	}
	bin := strings.TrimSpace(override)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("MANVI_FORGE_ROUTE_BIN"))
	}
	if bin == "" || !filepath.IsAbs(bin) {
		return ""
	}
	if root != "" && pathWithin(root, bin) {
		return ""
	}
	return bin
}

func (r *Registry) resolveForgeRouteBin() string {
	return ResolveForgeRouteBin(r.deps.Root, r.deps.ForgeRouteBin)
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

// ForgeRouteProbeEnv returns the sanitized environment for running
// `forge-route --probe` from Manvi's background status refresher. It applies
// the same allowlist and opt-in SSH_AUTH_SOCK verification as command offload.
func ForgeRouteProbeEnv(dir string) []string {
	return forgeRouteEnvWithPressure(dir, nil)
}

func forgeRouteEnv(dir string) []string {
	return forgeRouteEnvForWithPressure(dir, macLeaseBrokerEnvActive(), "", nil)
}

func forgeRouteEnvFor(dir string, hostBrokerActive bool, brokerSock string) []string {
	return forgeRouteEnvForWithPressure(dir, hostBrokerActive, brokerSock, nil)
}

// defaultManviHostStatePath returns the user-owned cache path where Manvi
// atomically publishes its combined hosttelemetry.HostSnapshot when no trusted
// memguard state.json is present.
func defaultManviHostStatePath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(filepath.Clean(xdg), "manvi", "host-state.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cache", "manvi", "host-state.json")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("manvi-host-state-%d.json", os.Getuid()))
}

const (
	hostSnapshotSchemaVersion = 1
	maxHostStateFileBytes     = 64 << 10
)

// trustedFreshStateFile reports whether path is an absolute, user-owned,
// non-symlink regular file (not group/world writable and outside repoRoot)
// containing a fresh, non-future hosttelemetry.HostSnapshot with a supported
// schema_version.
func trustedFreshStateFile(path, repoRoot string, now time.Time) bool {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	if repoRoot != "" && pathWithin(repoRoot, path) {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false
	}
	if !ownedByCurrentUser(fi) || fi.Mode().Perm()&0o022 != 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	data, rerr := io.ReadAll(io.LimitReader(f, maxHostStateFileBytes+1))
	_ = f.Close()
	if rerr != nil || len(data) > maxHostStateFileBytes {
		return false
	}
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		return false
	}
	if rawVer, hasSchema := envelope["schema_version"]; hasSchema {
		verFloat, ok := rawVer.(float64)
		if !ok || verFloat != float64(int(verFloat)) || int(verFloat) != hostSnapshotSchemaVersion {
			return false
		}
	} else if _, hasLegacyVer := envelope["version"]; hasLegacyVer {
		return false
	}
	snap, fresh, err := hosttelemetry.ReadSnapshotFresh(path, now, hosttelemetry.DefaultMaxAge)
	if err != nil || !fresh {
		return false
	}
	if snap.SampledAtUnixMS > now.UnixMilli() {
		return false
	}
	return true
}

// resolveForgeRouteStateFile returns the FORGE_ROUTE_STATE_FILE path to pass
// to forge-route:
//  1. An operator-configured FORGE_ROUTE_STATE_FILE if it is trusted and fresh.
//  2. memguard's canonical hosttelemetry.DefaultStatePath() if trusted and fresh.
//  3. Manvi's own atomically published versioned hosttelemetry.HostSnapshot
//     file when snap is non-nil and no trusted memguard state.json is present.
func resolveForgeRouteStateFile(dir string, snap *PressureSnapshot, now time.Time) string {
	if envPath := strings.TrimSpace(os.Getenv(forgeRouteStateFileEnv)); trustedFreshStateFile(envPath, dir, now) {
		return envPath
	}
	if defPath := hosttelemetry.DefaultStatePath(); trustedFreshStateFile(defPath, dir, now) {
		return defPath
	}
	if snap == nil {
		return ""
	}
	dst := defaultManviHostStatePath()
	if dst == "" || (dir != "" && pathWithin(dir, dst)) {
		return ""
	}
	if err := hosttelemetry.WriteSnapshotAtomic(dst, snap.ToHostSnapshot(now)); err != nil {
		return ""
	}
	// Hand over only a file a reader will accept: one it rejects costs
	// forge-route a warning and a sample of its own.
	if !trustedFreshStateFile(dst, dir, now) {
		return ""
	}
	return dst
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func forgeRouteEnvWithPressure(dir string, snap *PressureSnapshot) []string {
	return forgeRouteEnvForWithPressure(dir, macLeaseBrokerEnvActive(), "", snap)
}

func forgeRouteEnvForWithPressure(dir string, hostBrokerActive bool, brokerSock string, snap *PressureSnapshot) []string {
	env := sanitizedEnvFor(dir, hostBrokerActive)
	brokerSock = strings.TrimSpace(brokerSock)
	for _, name := range forgeRouteEnvAllowlist {
		if brokerSock != "" && (name == "FORGE_MAC_LEASE_SOCK" || name == "MANVI_LEASE_SOCK") {
			continue
		}
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	if brokerSock != "" {
		env = append(env,
			"FORGE_MAC_LEASE_SOCK="+brokerSock,
			"MANVI_LEASE_SOCK="+brokerSock,
		)
	}
	// Publish or forward FORGE_ROUTE_STATE_FILE instead of deprecated
	// FORGE_ROUTE_PRESSURE_STATE so Manvi, memguard, and forge-route all share
	// one canonical hosttelemetry.HostSnapshot schema.
	if stateFile := resolveForgeRouteStateFile(dir, snap, time.Now()); stateFile != "" {
		env = setEnvVar(env, forgeRouteStateFileEnv, stateFile)
	}
	if !forgeSSHAgentEnabled() {
		return env
	}
	if sock := validSSHAuthSock(dir); sock != "" {
		env = append(env, "SSH_AUTH_SOCK="+sock)
	}
	return env
}

// forgeOffloadOutcome captures the result of one forge-route offload attempt,
// including an optional sanitized Forge job ID and any fallback reason when
// execution fell back to Mac.
type forgeOffloadOutcome struct {
	outText        string
	exitCode       int
	timedOut       bool
	runErr         error
	offloaded      bool
	fallbackReason string
	jobID          string
}

// Compiled on first use: nothing here is needed at startup, and package-level
// regexps count against the init budget.
var (
	forgeJobLineRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)^forge(?:-route|-sched)?:.*?\b(?:offloaded to forge job|identical job|job)\s+([A-Za-z0-9._:-]+)`)
	})
	forgeJobKVRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(?:^|\s)(?:forge_job_id|job_id)=([A-Za-z0-9._:-]+)`)
	})
)

// extractForgeJobID parses an optional Forge job ID emitted by forge-route,
// forge, or forge-sched and sanitizes it with sanitizeAdvisoryLine.
func extractForgeJobID(output string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if m := forgeJobLineRe().FindStringSubmatch(line); len(m) == 2 {
			if id := sanitizeForgeJobID(m[1]); id != "" {
				return id
			}
		}
		if m := forgeJobKVRe().FindStringSubmatch(line); len(m) == 2 {
			if id := sanitizeForgeJobID(m[1]); id != "" {
				return id
			}
		}
	}
	return ""
}

func sanitizeForgeJobID(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), ".,;:)]}")
	return sanitizeAdvisoryLine(trimmed)
}

// tryForgeOffload attempts to offload an eligible heavy build/test command via
// forge-route after EvaluateCommand, EvaluateRedirectsOpsInRoot, and guardBegin
// have already succeeded. It returns offloaded=false whenever forge-route is
// unavailable, disabled, or requests local fallback (exit 78), so the caller
// falls back cleanly to local contained execution.
func (r *Registry) tryForgeOffload(ctx context.Context, command string) (outText string, exitCode int, timedOut bool, runErr error, offloaded bool) {
	out := r.tryForgeOffloadDetailed(ctx, command)
	return out.outText, out.exitCode, out.timedOut, out.runErr, out.offloaded
}

const forgeRouteLocalPrefix = "forge-route: local ("

// extractForgeFallbackDetail extracts the sanitized forge-route local fallback
// reason from combined subprocess output. When forge-route emits earlier
// warnings, offload progress, or remote output before its trailing
// "forge-route: local (...)" line, the last matching line is preferred so
// earlier noise does not mask the actual fallback reason.
func extractForgeFallbackDetail(raw string) string {
	var matched string
	for _, candidate := range strings.Split(strings.ReplaceAll(raw, "\r", "\n"), "\n") {
		trimmed := strings.TrimSpace(candidate)
		if strings.HasPrefix(trimmed, forgeRouteLocalPrefix) {
			matched = trimmed
		}
	}
	if matched != "" {
		return sanitizeAdvisoryLine(matched)
	}
	return sanitizeAdvisoryLine(raw)
}

// tryForgeOffloadDetailed is tryForgeOffload with a concise, sanitized
// single-line fallbackReason populated whenever an attempted offload falls back
// to local execution (forge-route launch failure or exit 78), plus an optional
// sanitized Forge job ID when forge-route emits one.
func (r *Registry) tryForgeOffloadDetailed(ctx context.Context, command string) forgeOffloadOutcome {
	if !looksOffloadableCommand(command) {
		return forgeOffloadOutcome{}
	}
	bin := r.resolveForgeRouteBin()
	if bin == "" {
		return forgeOffloadOutcome{}
	}
	brokerSock := r.macLeaseBrokerSock()
	if brokerSock != "" && validateMacLeaseSockPath(brokerSock, r.deps.Root) != nil {
		brokerSock = ""
	}
	var snapPtr *PressureSnapshot
	if r.deps.PressureSnapshot != nil {
		if snap, ok := r.deps.PressureSnapshot(); ok {
			snapPtr = &snap
		}
	}
	res := runProc(ctx, procSpec{
		argv:         []string{bin, "--no-local-fallback", "--dir", r.deps.Root, "--shell", command},
		dir:          r.deps.Root,
		env:          forgeRouteEnvForWithPressure(r.deps.Root, brokerSock != "", brokerSock, snapPtr),
		stdoutLimit:  1024 * 1024,
		combined:     true,
		keepTail:     true,
		onOutput:     r.deps.ForgeOffloadOutput,
		gracefulStop: forgeOffloadGracefulStop,
	})
	if res.timedOut {
		out := string(res.stdout)
		return forgeOffloadOutcome{
			outText:   out,
			timedOut:  true,
			offloaded: true,
			jobID:     extractForgeJobID(out),
		}
	}
	if res.failedToRun() {
		// Never block local execution if forge-route cannot be launched.
		detail := sanitizeAdvisoryLine(res.err.Error())
		if detail == "" {
			return forgeOffloadOutcome{fallbackReason: "forge-route launch failed"}
		}
		return forgeOffloadOutcome{fallbackReason: "forge-route launch failed: " + detail}
	}
	if res.exitCode == forgeRouteFallbackCode {
		detail := extractForgeFallbackDetail(string(res.stdout))
		if detail == "" {
			return forgeOffloadOutcome{fallbackReason: "forge-route requested local fallback (exit 78)"}
		}
		return forgeOffloadOutcome{fallbackReason: "forge-route local fallback (exit 78): " + detail}
	}
	output := string(res.stdout)
	jobID := extractForgeJobID(output)
	if res.stdoutNote != "" && !strings.Contains(output, res.stdoutNote) {
		output = strings.TrimRight(output, "\n") + "\n" + res.stdoutNote + "\n"
	}
	return forgeOffloadOutcome{
		outText:   output,
		exitCode:  res.exitCode,
		offloaded: true,
		jobID:     jobID,
	}
}
