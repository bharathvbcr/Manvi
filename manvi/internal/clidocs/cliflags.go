package clidocs

import (
	"fmt"
	"strings"
)

// CLIFlagSpec defines one CLI flag accepted by a Manvi subcommand. Both the
// runtime flag parsers in cmd/manvi and the documentation generator in
// cmd/clidocgen consume these definitions so terminal help, runtime parsing,
// and docs/CLI_AND_CONFIGURATION.md cannot drift apart.
type CLIFlagSpec struct {
	// Name is the primary flag name without leading dashes (e.g. "mode").
	Name string
	// Aliases are additional flag names without leading dashes that map to the
	// same option (e.g. "permission-mode").
	Aliases []string
	// Value is the argument placeholder rendered in usage and docs (e.g. "MODE",
	// "DURATION"). Empty for boolean flags.
	Value string
	// Required reports whether the option is mandatory.
	Required bool
	// Description is a concise single-line summary for help output.
	Description string
}

func flagToken(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

// Flag returns the canonical flag spelling (e.g. "--mode" or "-p").
func (f CLIFlagSpec) Flag() string {
	return flagToken(f.Name)
}

// AliasFlag returns the canonical flag spelling of alias index i (e.g. "-p" or "--permission-mode").
func (f CLIFlagSpec) AliasFlag(i int) string {
	return flagToken(f.Aliases[i])
}

// Syntax formats the flag for CLI syntax tables (e.g. "[--mode MODE|--permission-mode MODE]").
func (f CLIFlagSpec) Syntax(escapePipe bool) string {
	sep := "|"
	val := f.Value
	if escapePipe {
		sep = `\|`
		val = strings.ReplaceAll(val, "|", `\|`)
	}
	parts := make([]string, 0, 1+len(f.Aliases))
	parts = append(parts, formatFlagSpelling(f.Name, val))
	for _, a := range f.Aliases {
		parts = append(parts, formatFlagSpelling(a, val))
	}
	joined := strings.Join(parts, sep)
	if f.Required {
		return joined
	}
	return "[" + joined + "]"
}

func formatFlagSpelling(name, value string) string {
	tok := flagToken(name)
	if value == "" {
		return tok
	}
	return tok + " " + value
}

// FormatFlagsSyntax joins a slice of CLIFlagSpecs into a space-separated syntax string.
func FormatFlagsSyntax(specs []CLIFlagSpec, escapePipe bool) string {
	parts := make([]string, 0, len(specs))
	for _, s := range specs {
		parts = append(parts, s.Syntax(escapePipe))
	}
	return strings.Join(parts, " ")
}

// FormatOptionLines renders aligned "  --flag VALUE   Description" lines for
// terminal `--help` output.
func FormatOptionLines(specs []CLIFlagSpec, padWidth int) string {
	var b strings.Builder
	for _, s := range specs {
		spellings := make([]string, 0, 1+len(s.Aliases))
		spellings = append(spellings, formatFlagSpelling(s.Name, s.Value))
		for _, a := range s.Aliases {
			spellings = append(spellings, formatFlagSpelling(a, s.Value))
		}
		lhs := strings.Join(spellings, ", ")
		if len(lhs) >= padWidth {
			fmt.Fprintf(&b, "  %s  %s\n", lhs, s.Description)
		} else {
			fmt.Fprintf(&b, "  %-*s%s\n", padWidth, lhs, s.Description)
		}
	}
	return b.String()
}

// UseModes lists the canonical mode arguments accepted by `manvi use` / `manvi global`.
var UseModes = []string{"cloud", "local", "bedrock"}

// Shared CLI flag specifications for commands with dedicated flag parsers.
var (
	TUIFlagPrompt = CLIFlagSpec{
		Name:        "prompt",
		Aliases:     []string{"p"},
		Value:       "TEXT",
		Description: "Initial prompt to submit once the TUI opens",
	}
	TUIFlagContinue = CLIFlagSpec{
		Name:        "continue",
		Aliases:     []string{"c"},
		Description: "Resume the most recent saved session",
	}
	TUIFlagResume = CLIFlagSpec{
		Name:        "resume",
		Value:       "ID",
		Description: "Resume a saved session by id or unique prefix",
	}
	TUIFlagPermissionMode = CLIFlagSpec{
		Name:        "permission-mode",
		Value:       "MODE",
		Description: "Starting permission mode (plan, ask, auto, full-access)",
	}
	TUIFlagMode = CLIFlagSpec{
		Name:        "mode",
		Value:       "MODE",
		Description: "Alias for --permission-mode",
	}
	TUIFlags = []CLIFlagSpec{
		TUIFlagPrompt,
		TUIFlagContinue,
		TUIFlagResume,
		TUIFlagPermissionMode,
		TUIFlagMode,
	}

	UseFlagJSON = CLIFlagSpec{
		Name:        "json",
		Description: "print the status as JSON",
	}
	UseFlagModel = CLIFlagSpec{
		Name:        "model",
		Value:       "ID",
		Description: "the model: the main tier for cloud, llm.local.model for local, llm.bedrock.model for bedrock",
	}
	UseFlagBaseURL = CLIFlagSpec{
		Name:        "base-url",
		Value:       "URL",
		Description: "the local server's base URL (local only)",
	}
	UseFlagRegion = CLIFlagSpec{
		Name:        "region",
		Value:       "REGION",
		Description: "the AWS region (bedrock only)",
	}
	UseFlags = []CLIFlagSpec{
		UseFlagModel,
		UseFlagBaseURL,
		UseFlagRegion,
		UseFlagJSON,
	}

	CheckFlagCmd = CLIFlagSpec{
		Name:        "cmd",
		Value:       "COMMAND",
		Description: "evaluate a shell command instead of a file path",
	}
	CheckFlagTask = CLIFlagSpec{
		Name:        "task",
		Value:       "ID",
		Description: "evaluate against the named task's scope",
	}
	CheckFlags = []CLIFlagSpec{
		CheckFlagCmd,
		CheckFlagTask,
	}

	AllowFlagCmd = CLIFlagSpec{
		Name:        "cmd",
		Value:       "COMMAND",
		Description: "grant an override for a shell command instead of a file path",
	}
	AllowFlagReason = CLIFlagSpec{
		Name:        "reason",
		Value:       "TEXT",
		Required:    true,
		Description: "audit reason recorded in the grant ledger",
	}
	AllowFlagTask = CLIFlagSpec{
		Name:        "task",
		Value:       "ID",
		Description: "bind the grant to the named task",
	}
	AllowFlags = []CLIFlagSpec{
		AllowFlagCmd,
		AllowFlagReason,
		AllowFlagTask,
	}

	ReflectFlagSession = CLIFlagSpec{
		Name:        "session",
		Value:       "ID",
		Required:    true,
		Description: "The session to reflect on, by full id or unique prefix",
	}
	ReflectFlagLibrary = CLIFlagSpec{
		Name:        "library",
		Value:       "NAME",
		Description: "The lesson library to file under",
	}
	ReflectFlagTimeout = CLIFlagSpec{
		Name:        "timeout",
		Value:       "DURATION",
		Description: "Wall-clock bound on the reflection, e.g. 5m (default 10m)",
	}
	ReflectFlags = []CLIFlagSpec{
		ReflectFlagSession,
		ReflectFlagLibrary,
		ReflectFlagTimeout,
	}

	ProbeFlagModel = CLIFlagSpec{
		Name:        "model",
		Value:       "NAME",
		Description: "model ID to probe instead of the provider default",
	}
	ProbeFlagEffort = CLIFlagSpec{
		Name:        "effort",
		Value:       "LEVEL",
		Description: "reasoning effort level to send on the probe request",
	}
	ProbeFlags = []CLIFlagSpec{
		ProbeFlagModel,
		ProbeFlagEffort,
	}

	ServeFlagPosture = CLIFlagSpec{
		Name:        "posture",
		Value:       "host|devcouncil",
		Description: "policy posture (host or devcouncil)",
	}
	ServeFlagWorkbenchDB = CLIFlagSpec{
		Name:        "workbench-db",
		Value:       "/abs/profile.sqlite",
		Description: "enable Go-owned work.* operations against an absolute profile database path",
	}
	ServeFlagLegacyWorkbenchCRUD = CLIFlagSpec{
		Name:        "legacy-workbench-crud",
		Description: "DEPRECATED: temporarily restore frozen work.<crud> passthrough operations",
	}
	ServeFlagMemguardSocket = CLIFlagSpec{
		Name:        "memguard-socket",
		Value:       "/abs/dir/memguard.sock",
		Description: "absolute Unix socket path for memguard coordination",
	}
	ServeFlagListen = CLIFlagSpec{
		Name:        "listen",
		Value:       "/abs/dir/serve.sock",
		Description: "serve the NDJSON protocol on a detached Unix socket",
	}
	ServeFlagAttach = CLIFlagSpec{
		Name:        "attach",
		Value:       "/abs/dir/serve.sock",
		Description: "bridge stdin/stdout NDJSON to an existing --listen Unix socket",
	}
	ServeFlagIdleExit = CLIFlagSpec{
		Name:        "idle-exit",
		Value:       "5m",
		Description: "idle shutdown timeout for --listen (default 5m, max 24h)",
	}
	ServeFlagSchedules = CLIFlagSpec{
		Name:        "schedules",
		Description: "with --listen, run scheduled session wake-ups unattended; refused with --posture host",
	}
	ServeFlagModule = CLIFlagSpec{
		Name:        "module",
		Value:       "/abs/module.json",
		Description: "load a trust-fingerprinted external Unix-socket serve.Module declaration (repeatable)",
	}
	ServeFlagApprovalPublicKey = CLIFlagSpec{
		Name:        "approval-public-key",
		Value:       "BASE64_OR_HEX",
		Description: "trusted Ed25519 public key (base64 or hex) for verifying single-use PR write approval tickets (repeatable)",
	}
	ServeFlagApprovalNonceLedger = CLIFlagSpec{
		Name:        "approval-nonce-ledger",
		Value:       "PATH",
		Description: "absolute path of the file that records used approval tickets, so none works twice, even after a restart (default: $MANVI_STATE_DIR/approval-nonces.json when that directory is absolute; one of the two is required with --approval-public-key)",
	}
	ServeFlagAllowVerificationExec = CLIFlagSpec{
		Name:        "allow-verification-exec",
		Description: "opt in to executing sandboxed affected tests and required repository checks during work.review.pr (default off)",
	}
	ServeFlagHostResourceStateFile = CLIFlagSpec{
		Name:        "host-resource-state-file",
		Value:       "PATH",
		Description: "absolute path to the host resource state file (env: MANVI_HOST_RESOURCE_STATE_FILE)",
	}
	ServeFlagHostResourceDiskPath = CLIFlagSpec{
		Name:        "host-resource-disk-path",
		Value:       "PATH",
		Description: "filesystem path monitored for free disk space (env: MANVI_HOST_RESOURCE_DISK_PATH)",
	}
	ServeFlagHostResourcePollInterval = CLIFlagSpec{
		Name:        "host-resource-poll-interval",
		Value:       "DURATION",
		Description: "positive Go duration between host resource polls (env: MANVI_HOST_RESOURCE_POLL_INTERVAL)",
	}
	ServeFlagHostResourceStateMaxAge = CLIFlagSpec{
		Name:        "host-resource-state-max-age",
		Value:       "DURATION",
		Description: "positive Go duration before host resource state is considered stale (env: MANVI_HOST_RESOURCE_STATE_MAX_AGE)",
	}
	ServeFlagHostResourceEnterSamples = CLIFlagSpec{
		Name:        "host-resource-enter-samples",
		Value:       "N",
		Description: "consecutive samples (>= 3) required to enter an elevated/severe resource tier (env: MANVI_HOST_RESOURCE_ENTER_SAMPLES)",
	}
	ServeFlagHostResourceExitSamples = CLIFlagSpec{
		Name:        "host-resource-exit-samples",
		Value:       "N",
		Description: "consecutive samples (>= 5) required to exit an elevated/severe resource tier (env: MANVI_HOST_RESOURCE_EXIT_SAMPLES)",
	}
	ServeFlagHostResourcePressureElevated = CLIFlagSpec{
		Name:        "host-resource-pressure-elevated",
		Value:       "N",
		Description: "memory pressure level (>= 1) for elevated tier (env: MANVI_HOST_RESOURCE_PRESSURE_ELEVATED)",
	}
	ServeFlagHostResourcePressureSevere = CLIFlagSpec{
		Name:        "host-resource-pressure-severe",
		Value:       "N",
		Description: "memory pressure level (>= 1) for severe tier (env: MANVI_HOST_RESOURCE_PRESSURE_SEVERE)",
	}
	ServeFlagHostResourceLoad1PerCPUElevated = CLIFlagSpec{
		Name:        "host-resource-load1-per-cpu-elevated",
		Value:       "FLOAT",
		Description: "1-minute load per CPU threshold (> 0) for elevated tier (env: MANVI_HOST_RESOURCE_LOAD1_PER_CPU_ELEVATED)",
	}
	ServeFlagHostResourceMemAvailElevatedMiB = CLIFlagSpec{
		Name:        "host-resource-mem-avail-elevated-mib",
		Value:       "MIB",
		Description: "available memory threshold in MiB (> 0) for elevated tier (env: MANVI_HOST_RESOURCE_MEM_AVAIL_ELEVATED_MIB)",
	}
	ServeFlagHostResourceMemAvailSevereMiB = CLIFlagSpec{
		Name:        "host-resource-mem-avail-severe-mib",
		Value:       "MIB",
		Description: "available memory threshold in MiB (> 0) for severe tier (env: MANVI_HOST_RESOURCE_MEM_AVAIL_SEVERE_MIB)",
	}
	ServeFlagHostResourceSwapUsedElevatedMiB = CLIFlagSpec{
		Name:        "host-resource-swap-used-elevated-mib",
		Value:       "MIB",
		Description: "swap used threshold in MiB (> 0) for elevated tier (env: MANVI_HOST_RESOURCE_SWAP_USED_ELEVATED_MIB)",
	}
	ServeFlagHostResourceDiskFreeElevatedGiB = CLIFlagSpec{
		Name:        "host-resource-disk-free-elevated-gib",
		Value:       "GIB",
		Description: "free disk space threshold in GiB (> 0) for elevated tier (env: MANVI_HOST_RESOURCE_DISK_FREE_ELEVATED_GIB)",
	}
	ServeFlagHostResourceDiskFreeSevereGiB = CLIFlagSpec{
		Name:        "host-resource-disk-free-severe-gib",
		Value:       "GIB",
		Description: "free disk space threshold in GiB (> 0) for severe tier (env: MANVI_HOST_RESOURCE_DISK_FREE_SEVERE_GIB)",
	}
	ServeHostResourceFlags = []CLIFlagSpec{
		ServeFlagHostResourceStateFile,
		ServeFlagHostResourceDiskPath,
		ServeFlagHostResourcePollInterval,
		ServeFlagHostResourceStateMaxAge,
		ServeFlagHostResourceEnterSamples,
		ServeFlagHostResourceExitSamples,
		ServeFlagHostResourcePressureElevated,
		ServeFlagHostResourcePressureSevere,
		ServeFlagHostResourceLoad1PerCPUElevated,
		ServeFlagHostResourceMemAvailElevatedMiB,
		ServeFlagHostResourceMemAvailSevereMiB,
		ServeFlagHostResourceSwapUsedElevatedMiB,
		ServeFlagHostResourceDiskFreeElevatedGiB,
		ServeFlagHostResourceDiskFreeSevereGiB,
	}
	ServeFlags = []CLIFlagSpec{
		ServeFlagPosture,
		ServeFlagWorkbenchDB,
		ServeFlagLegacyWorkbenchCRUD,
		ServeFlagMemguardSocket,
		ServeFlagListen,
		ServeFlagAttach,
		ServeFlagIdleExit,
		ServeFlagSchedules,
		ServeFlagModule,
		ServeFlagApprovalPublicKey,
		ServeFlagApprovalNonceLedger,
		ServeFlagAllowVerificationExec,
		ServeFlagHostResourceStateFile,
		ServeFlagHostResourceDiskPath,
		ServeFlagHostResourcePollInterval,
		ServeFlagHostResourceStateMaxAge,
		ServeFlagHostResourceEnterSamples,
		ServeFlagHostResourceExitSamples,
		ServeFlagHostResourcePressureElevated,
		ServeFlagHostResourcePressureSevere,
		ServeFlagHostResourceLoad1PerCPUElevated,
		ServeFlagHostResourceMemAvailElevatedMiB,
		ServeFlagHostResourceMemAvailSevereMiB,
		ServeFlagHostResourceSwapUsedElevatedMiB,
		ServeFlagHostResourceDiskFreeElevatedGiB,
		ServeFlagHostResourceDiskFreeSevereGiB,
	}

	ACPFlagStdio = CLIFlagSpec{
		Name:        "stdio",
		Description: "Communicate using NDJSON JSON-RPC 2.0 over stdin/stdout (default)",
	}
	ACPFlagMode = CLIFlagSpec{
		Name:        "mode",
		Aliases:     []string{"permission-mode"},
		Value:       "MODE",
		Description: "Permission mode hint (plan, ask, auto, full-access)",
	}
	ACPFlagModel = CLIFlagSpec{
		Name:        "model",
		Value:       "ID",
		Description: "Model ID override for this ACP server process",
	}
	ACPFlags = []CLIFlagSpec{
		ACPFlagStdio,
		ACPFlagMode,
		ACPFlagModel,
	}
)
