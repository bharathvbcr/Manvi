package devcouncil

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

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

const (
	// forgeDetachedHeartbeatTTLSeconds is the finite server-side liveness lease
	// TTL passed with --detach so orphaned jobs expire if Manvi crashes.
	forgeDetachedHeartbeatTTLSeconds = 180
	// forgeAttachExitSSHDrop is the SSH transport drop exit code (255).
	forgeAttachExitSSHDrop = 255
	// forgeAttachExitNoDaemon is forge-sched's exitNoDaemon code (69).
	forgeAttachExitNoDaemon = 69
	// forgeAttachMaxRetries bounds reconnect attempts in a row that bring no
	// new output.
	forgeAttachMaxRetries = 12
	// forgeAttachMaxRetryDelay caps the doubling delay between them, which
	// together stay well inside the heartbeat TTL.
	forgeAttachMaxRetryDelay = 5 * time.Second
	// forgeCancelTimeout bounds the explicit `forge-route cancel <job-id>` call.
	forgeCancelTimeout = 7 * time.Second
	// forgeOutputLimit caps captured offload output at 1 MiB.
	forgeOutputLimit = 1024 * 1024
	// forgeStatusLimit caps what forge-route says about itself on stderr, and
	// the job ID a detached submit prints.
	forgeStatusLimit = 64 * 1024
)

// forgeAttachRetryDelay is the first delay between transient attach retries; tests
// may shorten it for fast deterministic execution.
var forgeAttachRetryDelay = 500 * time.Millisecond

var forgeJobIDRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
})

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
	"FORGE_ROUTE_ARTIFACT_CACHE_DIR",
	"FORGE_ROUTE_ARTIFACT_CACHE_MAX_BYTES",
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
	// retrieved are the repo-relative artifacts forge-route put in the workspace.
	retrieved []string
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

// The priorities an offload is queued at: "gate" for a command somebody is
// waiting on, "adhoc" for the Forge phase of a split one.
const (
	forgeOffloadPriorityInteractive = "gate"
	forgeOffloadPriorityBackground  = "adhoc"
)

// tryForgeOffload attempts to offload an eligible heavy build/test command via
// forge-route after EvaluateCommand, EvaluateRedirectsOpsInRoot, and guardBegin
// have already succeeded. It returns offloaded=false whenever forge-route is
// unavailable, disabled, or requests local fallback (exit 78), so the caller
// falls back cleanly to local contained execution.
func (r *Registry) tryForgeOffload(ctx context.Context, command string) (outText string, exitCode int, timedOut bool, runErr error, offloaded bool) {
	out := r.tryForgeOffloadDetailed(ctx, command, forgeOffloadPriorityInteractive, nil)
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

// cleanArtifactPatterns trims the artifact patterns a caller asked for, drops
// empty ones and refuses any that could name a file outside the repository.
func cleanArtifactPatterns(patterns []string) ([]string, error) {
	var out []string
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !repoRelative(p) || strings.ContainsFunc(p, unicode.IsControl) {
			return nil, fmt.Errorf("artifact %q must be a path or glob relative to the repository root, with forward slashes and no \"..\"", raw)
		}
		out = append(out, p)
	}
	return out, nil
}

// repoRelative reports whether p, written with forward slashes, stays below the
// directory it is relative to. A colon is refused with the backslash: on
// Windows either can start a path somewhere else.
func repoRelative(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.ContainsAny(p, `\:`) &&
		path.Clean(p) != "." && !slices.Contains(strings.Split(p, "/"), "..")
}

// parseRetrievedArtifacts extracts the repo-relative artifact paths forge-route
// announces (`forge-route: artifact <relpath>`), leaving out any that would not
// be within root.
func parseRetrievedArtifacts(output, root string) []string {
	var out []string
	for line := range strings.Lines(output) {
		rel, ok := strings.CutPrefix(strings.TrimSpace(line), "forge-route: artifact ")
		rel = strings.TrimSpace(rel)
		if !ok || !repoRelative(rel) {
			continue
		}
		rel = path.Clean(rel)
		if root != "" && !pathWithin(root, filepath.Join(root, filepath.FromSlash(rel))) {
			continue
		}
		if !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}
	return out
}

// parseDetachedJobID reads the job ID that `forge-route --detach` prints alone
// on stdout.
func parseDetachedJobID(stdout string) (string, bool) {
	id := strings.TrimSpace(stdout)
	return id, forgeJobIDRe().MatchString(id)
}

// unsupportedForgeFlag reports that forge-route refused one of names as a flag
// it does not have, which an older one does before it submits anything.
func unsupportedForgeFlag(output string, names ...string) bool {
	for line := range strings.Lines(strings.ToLower(output)) {
		if !strings.Contains(line, "flag provided but not defined") &&
			!strings.Contains(line, "unknown flag") &&
			!strings.Contains(line, "flag needs an argument") {
			continue
		}
		for _, name := range names {
			if strings.Contains(line, "-"+name) {
				return true
			}
		}
	}
	return false
}

// joinOutput puts b after a, on a line of its own.
func joinOutput(a, b string) string {
	if a != "" && b != "" && !strings.HasSuffix(a, "\n") {
		a += "\n"
	}
	return a + b
}

// forgeInterrupted reports that ctx ended the call: a call that finished by
// itself just before ctx did keeps its own result.
func forgeInterrupted(ctx context.Context, res procResult) bool {
	return res.timedOut || (ctx.Err() != nil && res.err != nil)
}

// forgeInterruptedOutcome is the outcome of an offload that ctx ended.
func forgeInterruptedOutcome(ctx context.Context, outText, jobID string) forgeOffloadOutcome {
	out := forgeOffloadOutcome{outText: outText, offloaded: true, jobID: jobID}
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		out.runErr = err
	} else {
		out.timedOut = true
	}
	return out
}

func forgeLaunchFailure(err error) forgeOffloadOutcome {
	detail := sanitizeAdvisoryLine(err.Error())
	if detail == "" {
		return forgeOffloadOutcome{fallbackReason: "forge-route launch failed"}
	}
	return forgeOffloadOutcome{fallbackReason: "forge-route launch failed: " + detail}
}

func forgeLocalFallback(output string) forgeOffloadOutcome {
	detail := extractForgeFallbackDetail(output)
	if detail == "" {
		return forgeOffloadOutcome{fallbackReason: "forge-route requested local fallback (exit 78)"}
	}
	return forgeOffloadOutcome{fallbackReason: "forge-route local fallback (exit 78): " + detail}
}

// forgeContactLost reports an exit status that is the connection's or the
// daemon's and not the job's.
func forgeContactLost(exitCode int) bool {
	return exitCode == forgeAttachExitSSHDrop || exitCode == forgeAttachExitNoDaemon
}

// forgeLostContactError says that a job's result is unknown, so that no caller
// reads the transport's exit status as the command's.
func forgeLostContactError(jobID string, exitCode int) error {
	return fmt.Errorf("lost contact with Forge job %s (exit %d), so its result is unknown", cmp.Or(jobID, "(no ID reported)"), exitCode)
}

// forgeCall is one validated forge-route invocation: the binary, its
// environment, the arguments that describe the job, whether the job has
// artifacts to bring back, and the live output sink (nil for none).
type forgeCall struct {
	bin       string
	env       []string
	jobArgs   []string
	artifacts bool
	live      io.Writer
}

// tryForgeOffloadDetailed is tryForgeOffload with a concise, sanitized
// single-line fallbackReason populated whenever an attempted offload falls back
// to local execution (forge-route launch failure or exit 78), plus a sanitized
// Forge job ID when forge-route names one. An empty priority is the interactive
// one.
//
// The job is submitted detached and its log followed by attach, so a dropped
// connection does not lose it. A forge-route too old for that runs it in the
// foreground, and so does a job with artifacts (patterns that passed
// cleanArtifactPatterns): the forge-route that waits for the job is the one that
// writes them into the repository.
func (r *Registry) tryForgeOffloadDetailed(ctx context.Context, command, priority string, artifacts []string) forgeOffloadOutcome {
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
	jobArgs := []string{"--priority", cmp.Or(strings.TrimSpace(priority), forgeOffloadPriorityInteractive), "--dir", r.deps.Root}
	if len(artifacts) > 0 {
		jobArgs = append(jobArgs, "--artifact-dir", r.deps.Root)
		for _, pattern := range artifacts {
			jobArgs = append(jobArgs, "--artifact", pattern)
		}
	}
	call := forgeCall{
		bin:       bin,
		env:       forgeRouteEnvForWithPressure(r.deps.Root, brokerSock != "", brokerSock, snapPtr),
		jobArgs:   append(jobArgs, "--shell", command),
		artifacts: len(artifacts) > 0,
	}
	if r.deps.ForgeOffloadOutput != nil {
		live := &liveOutput{w: r.deps.ForgeOffloadOutput}
		defer live.stop()
		call.live = live
	}
	if !call.artifacts {
		if out, supported := r.runDetachedForge(ctx, call); supported {
			return out
		}
	}
	return r.runForegroundForge(ctx, call)
}

// runForegroundForge runs the job with forge-route attached to it throughout.
func (r *Registry) runForegroundForge(ctx context.Context, call forgeCall) forgeOffloadOutcome {
	res := runProc(ctx, procSpec{
		argv:         append([]string{call.bin, "--no-local-fallback"}, call.jobArgs...),
		dir:          r.deps.Root,
		env:          call.env,
		stdoutLimit:  forgeOutputLimit,
		combined:     true,
		keepTail:     true,
		onOutput:     call.live,
		gracefulStop: forgeOffloadGracefulStop,
	})
	output := string(res.stdout)
	jobID := extractForgeJobID(output)
	switch {
	case forgeInterrupted(ctx, res):
		return forgeInterruptedOutcome(ctx, output, jobID)
	case res.failedToRun():
		// Never block local execution if forge-route cannot be launched.
		return forgeLaunchFailure(res.err)
	case res.exitCode == forgeRouteFallbackCode:
		return forgeLocalFallback(output)
	case res.exitCode == 2 && jobID == "" && unsupportedForgeFlag(output, "priority", "artifact"):
		return forgeOffloadOutcome{fallbackReason: "forge-route is too old for this offload: " + sanitizeAdvisoryLine(output)}
	}
	out := forgeOffloadOutcome{outText: output, exitCode: res.exitCode, offloaded: true, jobID: jobID}
	if forgeContactLost(res.exitCode) {
		out.runErr = forgeLostContactError(jobID, res.exitCode)
	}
	if call.artifacts {
		out.retrieved = parseRetrievedArtifacts(output, r.deps.Root)
	}
	return out
}

// runDetachedForge submits the job with --detach and follows its log. supported
// is false when forge-route is too old to have the flags, and nothing was
// submitted then.
func (r *Registry) runDetachedForge(ctx context.Context, call forgeCall) (out forgeOffloadOutcome, supported bool) {
	res := runProc(ctx, procSpec{
		argv: append([]string{call.bin, "--no-local-fallback",
			"--detach", "--heartbeat-ttl", strconv.Itoa(forgeDetachedHeartbeatTTLSeconds)}, call.jobArgs...),
		dir:          r.deps.Root,
		env:          call.env,
		stdoutLimit:  forgeStatusLimit,
		stderrLimit:  forgeStatusLimit,
		keepTail:     true,
		gracefulStop: forgeOffloadGracefulStop,
	})
	stdout, stderr := string(res.stdout), string(res.stderr)
	jobID, haveID := parseDetachedJobID(stdout)
	switch {
	case forgeInterrupted(ctx, res):
		if !haveID {
			jobID = extractForgeJobID(stderr)
			haveID = forgeJobIDRe().MatchString(jobID)
		}
		if haveID {
			// Submitted before the time ran out: nobody will read its result.
			r.cancelForgeJob(ctx, call, jobID)
		}
		return forgeInterruptedOutcome(ctx, joinOutput(stdout, stderr), sanitizeForgeJobID(jobID)), true
	case res.failedToRun():
		// Never block local execution if forge-route cannot be launched.
		return forgeLaunchFailure(res.err), true
	case res.exitCode == forgeRouteFallbackCode:
		return forgeLocalFallback(joinOutput(stderr, stdout)), true
	case res.exitCode == 2 && unsupportedForgeFlag(joinOutput(stderr, stdout), "heartbeat-ttl", "detach", "priority"):
		return forgeOffloadOutcome{}, false
	case res.exitCode != 0:
		// The command has no exit status: this one is the submit's own.
		return forgeOffloadOutcome{
			outText:   joinOutput(stdout, stderr),
			exitCode:  res.exitCode,
			runErr:    fmt.Errorf("forge-route could not submit the job (exit %d)", res.exitCode),
			offloaded: true,
			jobID:     extractForgeJobID(stderr),
		}, true
	case !haveID:
		// The job may be running, so it is neither rerun locally nor reported
		// as a success: only its own exit status could say that.
		return forgeOffloadOutcome{
			outText:   joinOutput(stdout, stderr),
			runErr:    errors.New("forge-route accepted the job but reported no job ID, so its result is unknown"),
			offloaded: true,
			jobID:     extractForgeJobID(stderr),
		}, true
	}
	if call.live != nil {
		_, _ = call.live.Write(res.stderr)
	}
	out = r.followForgeJob(ctx, call, jobID)
	out.offloaded = true
	out.jobID = sanitizeForgeJobID(jobID)
	return out, true
}

// followForgeJob streams a detached job's log until the job ends, reattaching
// at the byte it had reached when the connection or the daemon goes away. The
// job is cancelled whenever this stops following it before its end.
func (r *Registry) followForgeJob(ctx context.Context, call forgeCall, jobID string) forgeOffloadOutcome {
	log := newCapture(forgeOutputLimit, true, call.live)
	failures := 0
	for {
		// The log is forge-route's stdout alone, so its length is the offset;
		// forge-route's own messages go to stderr.
		offset := log.written()
		res := runProc(ctx, procSpec{
			argv:         []string{call.bin, "attach", jobID, "--offset", strconv.FormatInt(offset, 10)},
			dir:          r.deps.Root,
			env:          call.env,
			stdout:       log,
			stderrLimit:  forgeStatusLimit,
			keepTail:     true,
			onOutput:     call.live,
			gracefulStop: forgeOffloadGracefulStop,
		})
		text, _, _ := log.snapshot()
		// What forge-route said of itself explains an end that is not success.
		withStatus := joinOutput(string(text), string(res.stderr))
		switch {
		case forgeInterrupted(ctx, res):
			r.cancelForgeJob(ctx, call, jobID)
			return forgeInterruptedOutcome(ctx, withStatus, "")
		case res.failedToRun():
			r.cancelForgeJob(ctx, call, jobID)
			return forgeOffloadOutcome{outText: withStatus, exitCode: -1, runErr: res.err}
		case res.exitCode == 0:
			return forgeOffloadOutcome{outText: string(text)}
		case !forgeContactLost(res.exitCode):
			return forgeOffloadOutcome{outText: withStatus, exitCode: res.exitCode}
		}

		if log.written() > offset {
			failures = 0
		}
		if failures == forgeAttachMaxRetries {
			r.cancelForgeJob(ctx, call, jobID)
			return forgeOffloadOutcome{outText: withStatus, exitCode: res.exitCode, runErr: forgeLostContactError(sanitizeForgeJobID(jobID), res.exitCode)}
		}
		delay := min(forgeAttachRetryDelay<<failures, forgeAttachMaxRetryDelay)
		failures++
		slog.Warn("forge offload reattaching after disconnect",
			"job_id", sanitizeForgeJobID(jobID),
			"exit_code", res.exitCode,
			"offset", log.written(),
			"attempt", failures,
		)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			r.cancelForgeJob(ctx, call, jobID)
			return forgeInterruptedOutcome(ctx, withStatus, "")
		case <-timer.C:
		}
	}
}

// cancelForgeJob asks Forge to stop a job nobody is following any more. It runs
// after ctx has ended, so it has its own short deadline. A job it cannot reach
// ends when its heartbeat TTL does.
func (r *Registry) cancelForgeJob(ctx context.Context, call forgeCall, jobID string) {
	res := runProc(context.WithoutCancel(ctx), procSpec{
		argv:        []string{call.bin, "cancel", jobID},
		dir:         r.deps.Root,
		env:         call.env,
		timeout:     forgeCancelTimeout,
		stdoutLimit: 4096,
		combined:    true,
	})
	if res.err != nil || res.timedOut {
		slog.Warn("forge offload job was not cancelled; it ends when its heartbeat expires",
			"job_id", sanitizeForgeJobID(jobID),
			"exit_code", res.exitCode,
			"timed_out", res.timedOut,
			"detail", sanitizeAdvisoryLine(string(res.stdout)),
		)
	}
}
