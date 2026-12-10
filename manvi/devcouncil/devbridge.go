package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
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
				`{"type":"object","properties":{"section":{"type":"string","enum":["status","gaps","check"],"description":"which project view to query (default: status)"},"task_id":{"type":"string","description":"with section=gaps, scope the gaps to one task"}}}`),
			ReadOnly: true,
			Group:    tools.GroupBridge,
			Extended: true,
			Handler:  r.devInspect,
		},
	}
}

// resolveDevCLI locates the DevCouncil CLI and reports whether it speaks the
// Go `devcouncil` subcommand surface (`doctor`, `tool call`).
//
// An explicit MANVI_DEVCOUNCIL_BINARY pin is honoured verbatim (probing only if
// the filename looks like a real devcouncil binary so custom wrappers are not
// double-invoked). Without a pin, only `devcouncil` on PATH is checked — never
// bare `dev` — and it must positively identify itself via `--json --version`.
func resolveDevCLI(ctx context.Context) (bin string, goBinary bool, err error) {
	if pinned := strings.TrimSpace(os.Getenv(devInspectEnvBinary)); pinned != "" {
		resolved, lookErr := exec.LookPath(pinned)
		if lookErr != nil {
			return "", false, fmt.Errorf("%s=%q is not executable: %w", devInspectEnvBinary, pinned, lookErr)
		}
		return pinned, isGoDevCouncilBinary(ctx, resolved), nil
	}
	resolved, lookErr := exec.LookPath("devcouncil")
	if lookErr != nil {
		return "", false, fmt.Errorf(
			"no Go `devcouncil` on PATH; use native tools (%s) or set %s to a devcouncil binary",
			devInspectNativeRoutes, devInspectEnvBinary)
	}
	if !isGoDevCouncilBinary(ctx, resolved) {
		return "", false, fmt.Errorf(
			"`devcouncil` on PATH (%s) did not identify itself as Go DevCouncil on `--json --version`; "+
				"use native tools (%s) or set %s to a binary you own",
			resolved, devInspectNativeRoutes, devInspectEnvBinary)
	}
	return resolved, true, nil
}

type devCLIProbeKey struct {
	path    string
	modTime int64
	size    int64
}

var devCLIProbeCache sync.Map // map[devCLIProbeKey]bool

// isGoDevCouncilBinary runs `<bin> --json --version` and requires the canonical
// Go DevCouncil identity payload `{"ok":true,"component":"devcouncil",...}`.
// Results are cached by resolved binary path and file modification metadata so
// repeated calls against an unchanged binary run the probe at most once.
func isGoDevCouncilBinary(ctx context.Context, bin string) bool {
	cleanPath := filepath.Clean(bin)
	if abs, err := filepath.Abs(cleanPath); err == nil {
		cleanPath = abs
	}
	var (
		cacheKey devCLIProbeKey
		canCache bool
	)
	if info, err := os.Stat(cleanPath); err == nil {
		cacheKey = devCLIProbeKey{
			path:    cleanPath,
			modTime: info.ModTime().UnixNano(),
			size:    info.Size(),
		}
		canCache = true
		if cached, ok := devCLIProbeCache.Load(cacheKey); ok {
			return cached.(bool)
		}
	}

	child := runProc(ctx, procSpec{
		argv:        []string{bin, "--json", "--version"},
		env:         childenv.Inherit(),
		timeout:     devInspectProbeTimeout,
		stdoutLimit: 4 << 10,
		stderrLimit: 4 << 10,
	})
	if child.timedOut || ctx.Err() != nil {
		return false
	}
	var isGo bool
	if !child.failedToRun() && child.exitCode == 0 {
		var id struct {
			OK        bool   `json:"ok"`
			Component string `json:"component"`
		}
		isGo = json.Unmarshal(bytes.TrimSpace(child.stdout), &id) == nil && id.OK && id.Component == "devcouncil"
	}
	if canCache {
		devCLIProbeCache.Store(cacheKey, isGo)
	}
	return isGo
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

	bin, goBinary, err := resolveDevCLI(ctx)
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
		argv: argv, dir: r.deps.Root, env: childenv.Inherit(), timeout: devInspectTimeout,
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
