package devcouncil

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// forgeRouteFallbackCode matches forge-route's ExitLocalFallback (78):
// returned when forge-route decides not to offload (calm Mac, ineligible
// command, Forge Severe/unreachable/Windows) so Manvi runs the command
// locally inside its own containment.
const forgeRouteFallbackCode = 78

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
	"CLAUDE_CONFIG_DIR",
}

var offloadCandidateRe = regexp.MustCompile(`(\bgo\s+test\b|\bcargo\s+(test|clippy)\b|(^|[\s;&|(/])verify\.sh(\s|$|[;&|])|\bci[-_:]local\b)`)

func looksOffloadableCommand(command string) bool {
	return offloadCandidateRe.MatchString(command)
}

func (r *Registry) resolveForgeRouteBin() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_FORGE_OFFLOAD"))) {
	case "0", "false", "off", "no":
		return ""
	}
	if r.deps.ForgeRouteBin != "" {
		return r.deps.ForgeRouteBin
	}
	if env := strings.TrimSpace(os.Getenv("MANVI_FORGE_ROUTE_BIN")); env != "" {
		return env
	}
	p, err := exec.LookPath("forge-route")
	if err != nil {
		return ""
	}
	return p
}

func forgeRouteEnv(dir string) []string {
	env := sanitizedEnv(dir)
	for _, name := range forgeRouteEnvAllowlist {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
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
	res := runProc(ctx, procSpec{
		argv:        []string{bin, "--no-local-fallback", "--dir", r.deps.Root, "--shell", command},
		dir:         r.deps.Root,
		env:         forgeRouteEnv(r.deps.Root),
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
