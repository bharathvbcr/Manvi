package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const (
	DevMapModeOff = "off"
	DevMapModeOn  = "on"
)

// DevMapConfig holds the validated DevMap arm configuration for a manvibench
// run.
type DevMapConfig struct {
	Mode    string
	BinPath string
	SHA256  string
}

// DevMapMetadata is the sanitized DevMap arm metadata recorded in
// EpisodePayload (never includes unredacted host paths).
type DevMapMetadata struct {
	Mode        string `json:"mode"`
	SHA256      string `json:"sha256,omitempty"`
	Indexed     bool   `json:"indexed"`
	Invocations int    `json:"invocations"`
}

// controlArmArtifacts are DevMap/DevCouncil/agent-guide paths stripped from
// every sandbox before control-arm execution and before fresh DevMap indexing.
var controlArmArtifacts = []string{
	".devmap",
	".devcouncil",
	".mcp.json",
	"AGENTS.md",
	"CLAUDE.md",
	"CLAUDE.local.md",
}

var (
	hexSHARe        = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	devmapCommandRe = regexp.MustCompile(`(^|[\s;&|()/"'])devmap(\s|$|["'])`)
)

// ResolveDevMapConfig validates --devmap-mode, resolves --devmap-bin, and
// verifies --devmap-sha256 against the binary on disk.
func ResolveDevMapConfig(mode, binPath, expectedSHA string) (DevMapConfig, error) {
	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == "" {
		normMode = DevMapModeOff
	}
	if normMode != DevMapModeOff && normMode != DevMapModeOn {
		return DevMapConfig{}, fmt.Errorf("invalid --devmap-mode %q: must be %q or %q", mode, DevMapModeOff, DevMapModeOn)
	}

	wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA))
	if wantSHA != "" && !hexSHARe.MatchString(wantSHA) {
		return DevMapConfig{}, fmt.Errorf("invalid --devmap-sha256 %q: must be 64 hex characters", expectedSHA)
	}

	trimmedBin := strings.TrimSpace(binPath)
	if normMode == DevMapModeOff {
		// If the operator pinned a binary + SHA even on the control arm, verify
		// the pin so a stale SHA fails immediately rather than silently on the
		// paired arm.
		if trimmedBin != "" && wantSHA != "" {
			got, err := fileSHA256(trimmedBin)
			if err != nil {
				return DevMapConfig{}, fmt.Errorf("verify --devmap-bin %q: %w", trimmedBin, err)
			}
			if got != wantSHA {
				return DevMapConfig{}, fmt.Errorf("devmap binary SHA-256 mismatch: got %s, want %s", got, wantSHA)
			}
		}
		return DevMapConfig{Mode: DevMapModeOff}, nil
	}

	resolvedBin := trimmedBin
	if resolvedBin == "" {
		var err error
		resolvedBin, err = exec.LookPath("devmap")
		if err != nil {
			return DevMapConfig{}, fmt.Errorf("--devmap-mode=on requires --devmap-bin or devmap on PATH: %w", err)
		}
	}
	absBin, err := filepath.Abs(resolvedBin)
	if err != nil {
		return DevMapConfig{}, fmt.Errorf("resolve --devmap-bin %q: %w", resolvedBin, err)
	}
	info, err := os.Stat(absBin)
	if err != nil {
		return DevMapConfig{}, fmt.Errorf("stat --devmap-bin %q: %w", absBin, err)
	}
	if info.IsDir() {
		return DevMapConfig{}, fmt.Errorf("--devmap-bin %q is a directory", absBin)
	}
	if !execfile.Runnable(absBin, info) {
		return DevMapConfig{}, fmt.Errorf("--devmap-bin %q is not executable", absBin)
	}

	actualSHA, err := fileSHA256(absBin)
	if err != nil {
		return DevMapConfig{}, fmt.Errorf("hash --devmap-bin %q: %w", absBin, err)
	}
	if wantSHA != "" && actualSHA != wantSHA {
		return DevMapConfig{}, fmt.Errorf("devmap binary SHA-256 mismatch: got %s, want %s", actualSHA, wantSHA)
	}

	return DevMapConfig{
		Mode:    DevMapModeOn,
		BinPath: absBin,
		SHA256:  actualSHA,
	}, nil
}

// EnsureControlArmIsolation removes any pre-existing DevMap/DevCouncil state
// and agent guide files from sandboxDir and verifies none remain.
func EnsureControlArmIsolation(sandboxDir string) error {
	for _, rel := range controlArmArtifacts {
		target := filepath.Join(sandboxDir, rel)
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("strip control-arm artifact %s: %w", rel, err)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			return fmt.Errorf("control-arm isolation failed: %s still exists in sandbox", rel)
		}
	}
	return nil
}

// ControlArmDenyPaths returns any host devmap binary path on PATH so the
// control arm cannot invoke a host-installed devmap binary under OS
// containment.
func ControlArmDenyPaths(explicitBin string) []string {
	seen := map[string]bool{}
	var out []string
	addFile := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			p = resolved
		} else if abs, aErr := filepath.Abs(p); aErr == nil {
			p = abs
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if explicitBin != "" {
		addFile(explicitBin)
	}
	if found, err := exec.LookPath("devmap"); err == nil {
		addFile(found)
	}
	return out
}

// PrepareDevMapSandbox installs and indexes DevMap inside sandboxDir using the
// verified binary in cfg.
func PrepareDevMapSandbox(ctx context.Context, cfg DevMapConfig, sandboxDir, privateTmpDir string) error {
	if cfg.Mode != DevMapModeOn {
		return fmt.Errorf("PrepareDevMapSandbox called with mode=%q", cfg.Mode)
	}
	if err := EnsureControlArmIsolation(sandboxDir); err != nil {
		return err
	}
	actualSHA, err := fileSHA256(cfg.BinPath)
	if err != nil {
		return fmt.Errorf("re-verify devmap binary before indexing: %w", err)
	}
	if cfg.SHA256 != "" && actualSHA != cfg.SHA256 {
		return fmt.Errorf("devmap binary SHA-256 changed before indexing: got %s, want %s", actualSHA, cfg.SHA256)
	}

	devmapHome := filepath.Join(privateTmpDir, "devmap-home")
	if err := os.MkdirAll(devmapHome, 0o700); err != nil {
		return fmt.Errorf("create devmap home dir: %w", err)
	}

	env := childenv.Inherit()
	env = setEnvVar(env, "HOME", devmapHome)
	env = setEnvVar(env, "TMPDIR", privateTmpDir)

	steps := [][]string{
		{"build", "--manifest", "--guides", "--json"},
		{"status", "--json"},
	}
	for _, stepArgs := range steps {
		cmd := exec.CommandContext(ctx, cfg.BinPath, stepArgs...) //nolint:gosec // cfg.BinPath is SHA-256 verified above
		cmd.Dir = sandboxDir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if len(msg) > 1000 {
				msg = msg[len(msg)-1000:]
			}
			return fmt.Errorf("devmap %s failed: %w (%s)", strings.Join(stepArgs, " "), err, msg)
		}
	}
	return nil
}

// nativeDevMapTools mirrors _DEVMAP_TOOLS in bench/mh/ergonomics.py so native
// code-graph tool calls are counted consistently with ergonomics telemetry and
// compare.py adoption metrics.
var nativeDevMapTools = map[string]bool{
	"devcouncil_code":          true,
	"devcouncil_code_extended": true,
	"devcouncil_graph_query":   true,
	"devcouncil_graph_context": true,
	"devcouncil_code_dead":     true,
	"devcouncil_impact":        true,
}

// CountDevMapInvocations counts how many tool calls in log invoked DevMap
// either via a native code-graph tool, a devmap-named tool, or via
// devcouncil_exec_command running devmap, including inner calls inside
// devcouncil_batch payloads.
func CountDevMapInvocations(log *session.Log) int {
	if log == nil {
		return 0
	}
	count := 0
	for _, ev := range log.Events() {
		if ev.Type != session.ToolCall {
			continue
		}
		var tc session.ToolCallData
		if err := json.Unmarshal(ev.Data, &tc); err != nil {
			continue
		}
		nameLower := strings.ToLower(strings.TrimSpace(tc.Name))
		if nameLower == "devcouncil_batch" {
			var payload struct {
				Calls []struct {
					Tool string         `json:"tool"`
					Args jsontext.Value `json:"args"`
				} `json:"calls"`
			}
			if err := json.Unmarshal(tc.Arguments, &payload); err != nil {
				continue
			}
			for _, call := range payload.Calls {
				count += countSingleDevMapToolCall(call.Tool, call.Args)
			}
			continue
		}
		count += countSingleDevMapToolCall(tc.Name, tc.Arguments)
	}
	return count
}

func countSingleDevMapToolCall(name string, rawArgs []byte) int {
	nameLower := strings.ToLower(strings.TrimSpace(name))
	if nativeDevMapTools[nameLower] || strings.Contains(nameLower, "devmap") {
		return 1
	}
	if nameLower == "devcouncil_exec_command" || strings.HasSuffix(nameLower, "exec_command") {
		var args struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(rawArgs, &args); err == nil {
			if devmapCommandRe.MatchString(args.Command) {
				return 1
			}
		}
	}
	return 0
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
