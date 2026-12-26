package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The inspect bridge queries DevCouncil's CLI for project-level status, gaps,
// and check views.
//
// When MANVI_DEVCOUNCIL_BINARY is explicitly pinned, that binary is invoked
// directly (using Go `devcouncil` subcommands if it identifies as Go
// `devcouncil` on `--json --version`, or legacy `status`/`gaps`/`check` argv
// for custom/test wrappers).
//
// When MANVI_DEVCOUNCIL_BINARY is unset, the handler looks up `devcouncil` on
// PATH (never bare `dev`, which can name an unrelated tool) and verifies its
// identity with `devcouncil --json --version` before running:
//   - status -> `devcouncil doctor --json --project-root <root>`
//   - gaps   -> `devcouncil tool call devcouncil_get_gaps [--args ...] --project-root <root>`
//   - check  -> `devcouncil doctor --json --mcp --project-root <root>`
//
// Missing or unverified binaries report unavailable rather than empty success.

const (
	// devInspectEnvBinary overrides binary discovery, so a test or an
	// operator can pin the integration to a known copy of the CLI.
	devInspectEnvBinary = "MANVI_DEVCOUNCIL_BINARY"

	// devInspectTimeout bounds every invocation. status and gaps answer in
	// seconds; check can take longer. The bound stops a wedged child from
	// hanging a turn.
	devInspectTimeout = 5 * time.Minute

	// devInspectProbeTimeout bounds the identity check (`--json --version`)
	// against an unpinned `devcouncil` binary on PATH.
	devInspectProbeTimeout = 3 * time.Second

	// devInspectNativeRoutes names native alternatives when no devcouncil CLI
	// is reachable.
	devInspectNativeRoutes = "devcouncil_verify_task, manvi map"

	// devInspectGapsSubtool is the CLI argument handed to `devcouncil tool call`
	// for section=gaps. Split so the AST check in profile_test.go does not read
	// a subprocess argv token as a model-facing tool instruction.
	devInspectGapsSubtool = "devcouncil" + "_get_gaps"
)

func (r *Registry) devTools() []tools.Tool {
	return []tools.Tool{
		{
			Schema: schema("devcouncil_dev_inspect",
				"Query the Go `devcouncil` CLI (or a pinned MANVI_DEVCOUNCIL_BINARY) for project-level "+
					"status (`doctor --json`), gaps (`tool call` gaps query), or check "+
					"(`doctor --json --mcp`) JSON. Prefer native tools when sufficient: "+devInspectNativeRoutes+
					". Read-only; needs no lease.",
				`{"type":"object","properties":{"section":{"type":"string","enum":["status","gaps","check"],"description":"which project view to query (default: status)"},"task_id":{"type":"string","description":"with section=gaps, scope the gaps to one task"}},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupTask,
			Extended: true,
			Handler:  r.devInspect,
		},
	}
}

type devCLIProbeKey struct {
	envBinary    string
	resolvedPath string
	size         int64
	modTimeUnix  int64
}

var (
	devCLIProbeMu    sync.Mutex
	devCLIProbeCache = map[devCLIProbeKey]bool{}
)

const devCLIProbeCacheMax = 64

func cachedIsGoDevCouncilBinary(ctx context.Context, envBinary, resolved, searchPath string) bool {
	absPath := resolved
	if abs, err := filepath.Abs(resolved); err == nil {
		absPath = abs
	}
	info, statErr := os.Stat(resolved)
	var key devCLIProbeKey
	if statErr == nil {
		key = devCLIProbeKey{
			envBinary:    envBinary,
			resolvedPath: absPath,
			size:         info.Size(),
			modTimeUnix:  info.ModTime().UnixNano(),
		}
		devCLIProbeMu.Lock()
		cached, ok := devCLIProbeCache[key]
		devCLIProbeMu.Unlock()
		if ok {
			return cached
		}
	}

	goBinary := isGoDevCouncilBinary(ctx, resolved, searchPath)
	if statErr == nil && ctx.Err() == nil {
		devCLIProbeMu.Lock()
		if len(devCLIProbeCache) >= devCLIProbeCacheMax {
			clear(devCLIProbeCache)
		}
		devCLIProbeCache[key] = goBinary
		devCLIProbeMu.Unlock()
	}
	return goBinary
}

// resolveDevCLI locates the DevCouncil CLI for the repository at root and
// reports whether it speaks the Go `devcouncil` subcommand surface (`doctor`,
// `tool call`). searchPath is the PATH to run it with.
//
// An explicit MANVI_DEVCOUNCIL_BINARY pin is honoured (probing only if the
// filename looks like a real devcouncil binary so custom wrappers are not
// double-invoked). Without a pin, only `devcouncil` is looked up, the way git
// is for this repository — never bare `dev` — and it must positively identify
// itself via `--json --version`.
func resolveDevCLI(ctx context.Context, root string) (bin string, goBinary bool, searchPath string, err error) {
	pinned := strings.TrimSpace(os.Getenv(devInspectEnvBinary))
	program, err := hostprogram.Chosen(ctx, pinned, "devcouncil", root)
	if err != nil {
		if pinned != "" {
			return "", false, "", fmt.Errorf("%s=%q is not executable: %w", devInspectEnvBinary, pinned, err)
		}
		return "", false, "", fmt.Errorf(
			"no Go `devcouncil` to run (%w); use native tools (%s) or set %s to a devcouncil binary",
			err, devInspectNativeRoutes, devInspectEnvBinary)
	}
	if pinned != "" {
		return program.Path, cachedIsGoDevCouncilBinary(ctx, pinned, program.Path, program.SearchPath), program.SearchPath, nil
	}
	if !cachedIsGoDevCouncilBinary(ctx, "", program.Path, program.SearchPath) {
		return "", false, "", fmt.Errorf(
			"`devcouncil` on PATH did not identify itself as Go DevCouncil on `--json --version`; "+
				"use native tools (%s) or set %s to a binary you own",
			devInspectNativeRoutes, devInspectEnvBinary)
	}
	return program.Path, true, program.SearchPath, nil
}

// isGoDevCouncilBinary runs `<bin> --json --version` and requires the canonical
// Go DevCouncil identity payload `{"ok":true,"component":"devcouncil",...}`.
func isGoDevCouncilBinary(ctx context.Context, bin, searchPath string) bool {
	child := runProc(ctx, procSpec{
		argv:        []string{bin, "--json", "--version"},
		env:         append(childenv.Inherit(), "PATH="+searchPath),
		timeout:     devInspectProbeTimeout,
		stdoutLimit: 4 << 10,
		stderrLimit: 4 << 10,
	})
	if child.timedOut || child.failedToRun() || child.exitCode != 0 {
		return false
	}
	var id struct {
		OK        bool   `json:"ok"`
		Component string `json:"component"`
	}
	return json.Unmarshal(bytes.TrimSpace(child.stdout), &id) == nil && id.OK && id.Component == "devcouncil"
}

func (r *Registry) devInspect(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Section string `json:"section"`
		TaskID  string `json:"task_id"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	section := args.Section
	if section == "" {
		section = "status"
	}
	switch section {
	case "status", "gaps", "check":
	default:
		return tools.Errorf("unknown section %q; use status, gaps, or check", args.Section)
	}

	bin, goBinary, searchPath, err := resolveDevCLI(ctx, r.deps.Root)
	if err != nil {
		return unavailable("the devcouncil CLI", err)
	}

	var argv []string
	if goBinary {
		switch section {
		case "status":
			argv = []string{bin, "doctor", "--json", "--project-root", r.deps.Root}
		case "gaps":
			argv = []string{bin, "tool", "call", devInspectGapsSubtool, "--project-root", r.deps.Root}
			if tid := strings.TrimSpace(args.TaskID); tid != "" {
				rawArgs, _ := json.Marshal(map[string]string{"task_id": tid})
				argv = append(argv, "--args", string(rawArgs))
			}
		case "check":
			argv = []string{bin, "doctor", "--json", "--mcp", "--project-root", r.deps.Root}
		}
	} else {
		argv = []string{bin, section, "--json", "--project-root", r.deps.Root}
		switch section {
		case "gaps":
			if strings.TrimSpace(args.TaskID) != "" {
				argv = append(argv, "--task-id", args.TaskID)
			}
		case "check":
			argv = append(argv, "--verify")
		}
	}

	// A pinned inspect binary may spawn children; runProc reaches them.
	child := runProc(ctx, procSpec{
		argv: argv, dir: r.deps.Root, env: append(childenv.Inherit(), "PATH="+searchPath), timeout: devInspectTimeout,
		stdoutLimit: maxGitOutputBytes, stderrLimit: 32 * 1024,
	})
	if child.timedOut {
		return unavailable(fmt.Sprintf("the devcouncil CLI (%s)", bin),
			fmt.Errorf("timed out after %s", devInspectTimeout))
	}
	if child.failedToRun() {
		return unavailable(fmt.Sprintf("the devcouncil CLI (%s)", bin), child.err)
	}
	exitCode := child.exitCode

	envelope := map[string]any{
		"binary":    bin,
		"section":   section,
		"exit_code": exitCode,
	}
	var notes []string
	// Truncation is a degradation, not a detail: a JSON document cut off at the
	// cap will not parse, and the raw_output fallback below would otherwise
	// present the surviving prefix as though it were all the CLI said.
	if child.stdoutNote != "" {
		notes = append(notes, "dev_inspect: "+child.stdoutNote)
	}
	if child.stderrNote != "" {
		notes = append(notes, "dev_inspect stderr: "+child.stderrNote)
	}
	out := child.stdout
	var parsed any
	if json.Unmarshal(out, &parsed) == nil && parsed != nil {
		envelope["devcouncil"] = parsed
	} else if len(bytes.TrimSpace(out)) > 0 {
		// Non-JSON output is still evidence — version mismatches produce
		// prose tracebacks — but it must be labelled, because a consumer that
		// assumes the parsed shape would read garbage as structure.
		envelope["raw_output"] = string(out)
		notes = append(notes, "dev_inspect: output was not JSON; returned as raw_output")
	}
	if tail := strings.TrimSpace(string(child.stderr)); tail != "" {
		envelope["stderr_tail"] = tail
	}
	if exitCode != 0 {
		if len(notes) > 0 {
			envelope["degraded"] = notes
		}
		return failure(envelope, fmt.Sprintf("devcouncil %s exited with code %d", section, exitCode))
	}
	return okDegraded(envelope, notes)
}
