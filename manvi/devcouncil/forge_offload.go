package devcouncil

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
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

var offloadCandidateRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(\bgo\s+test\b|\bcargo\s+(test|clippy)\b|(^|[\s;&|(/])verify\.sh(\s|$|[;&|])|\bci[-_:]local\b)`)
})

func looksOffloadableCommand(command string) bool {
	return offloadCandidateRe().MatchString(command)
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

type versionedHostSnapshot struct {
	SchemaVersion int `json:"schema_version"`
	hosttelemetry.HostSnapshot
}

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

// writeVersionedHostSnapshotAtomic atomically publishes snap with
// schema_version=1 to path (0600 regular file, symlink-safe parent and target).
func writeVersionedHostSnapshotAtomic(path string, snap hosttelemetry.HostSnapshot) error {
	path = strings.TrimSpace(path)
	if path == "" || strings.ContainsRune(path, '\x00') {
		return errors.New("invalid host state file path")
	}
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !ownedByCurrentUser(fi) {
		return errors.New("untrusted host state directory")
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errors.New("refusing non-regular or symlink host state file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	payload, err := json.Marshal(versionedHostSnapshot{
		SchemaVersion: hostSnapshotSchemaVersion,
		HostSnapshot:  snap,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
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
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errors.New("refusing non-regular or symlink host state file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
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
	if err := writeVersionedHostSnapshotAtomic(dst, snap.ToHostSnapshot(now)); err != nil {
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

// tryForgeOffload attempts to offload an eligible heavy build/test command via
// forge-route after EvaluateCommand, EvaluateRedirectsOpsInRoot, and guardBegin
// have already succeeded. It returns offloaded=false whenever forge-route is
// unavailable, disabled, or requests local fallback (exit 78), so the caller
// falls back cleanly to local contained execution.
func (r *Registry) tryForgeOffload(ctx context.Context, command string) (outText string, exitCode int, timedOut bool, runErr error, offloaded bool) {
	outText, exitCode, timedOut, runErr, offloaded, _ = r.tryForgeOffloadDetailed(ctx, command)
	return outText, exitCode, timedOut, runErr, offloaded
}

// tryForgeOffloadDetailed is tryForgeOffload with a concise, sanitized
// single-line fallbackReason populated whenever an attempted offload falls back
// to local execution (forge-route launch failure or exit 78).
func (r *Registry) tryForgeOffloadDetailed(ctx context.Context, command string) (outText string, exitCode int, timedOut bool, runErr error, offloaded bool, fallbackReason string) {
	if !looksOffloadableCommand(command) {
		return "", 0, false, nil, false, ""
	}
	bin := r.resolveForgeRouteBin()
	if bin == "" {
		return "", 0, false, nil, false, ""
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
		gracefulStop: forgeOffloadGracefulStop,
	})
	if res.timedOut {
		return string(res.stdout), 0, true, nil, true, ""
	}
	if res.failedToRun() {
		// Never block local execution if forge-route cannot be launched.
		detail := sanitizeAdvisoryLine(res.err.Error())
		if detail == "" {
			return "", 0, false, nil, false, "forge-route launch failed"
		}
		return "", 0, false, nil, false, "forge-route launch failed: " + detail
	}
	if res.exitCode == forgeRouteFallbackCode {
		detail := sanitizeAdvisoryLine(string(res.stdout))
		if detail == "" {
			return "", 0, false, nil, false, "forge-route requested local fallback (exit 78)"
		}
		return "", 0, false, nil, false, "forge-route local fallback (exit 78): " + detail
	}
	output := string(res.stdout)
	if res.stdoutNote != "" {
		output = strings.TrimRight(output, "\n") + "\n" + res.stdoutNote + "\n"
	}
	return output, res.exitCode, false, nil, true, ""
}
