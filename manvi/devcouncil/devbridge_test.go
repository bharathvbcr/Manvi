package devcouncil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

// The bridge is tested against a fake CLI, not a live DevCouncil binary: what
// this tool owns is pin discovery, argument assembly, JSON passthrough and
// exit-code honesty. PATH `dev`/`devcouncil` must not be invoked: those names
// are not the deleted Python CLI, and Go `devcouncil` does not implement
// status/gaps/check.

// writeFakeCLI installs a script that records its arguments and prints a
// canned payload, returning the path to hand to MANVI_DEVCOUNCIL_BINARY.
func writeFakeCLI(t *testing.T, dir, output string, exitCode int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake devcouncil CLI is a #!/bin/sh script that records its arguments, which Windows cannot start")
	}
	path := filepath.Join(dir, "fake-devcouncil")
	script := "#!/bin/sh\necho \"$@\" > " + filepath.Join(dir, "args.txt") + "\n" +
		"cat <<'EOF'\n" + output + "\nEOF\nexit " + itoa(exitCode) + "\n"
	if err := execfiletest.WriteFile(path, []byte(script)); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDevInspectDiscoversAndPassesThroughJSON(t *testing.T) {
	f := newFixture(t)
	fake := writeFakeCLI(t, t.TempDir(), `{"phase": "NEW"}`, 0)
	t.Setenv(devInspectEnvBinary, fake)

	res := f.call("devcouncil_dev_inspect", map[string]any{})
	if res.IsError {
		t.Fatalf("dev_inspect failed: %s", res.Text)
	}
	var envelope struct {
		Binary     string         `json:"binary"`
		Section    string         `json:"section"`
		ExitCode   int            `json:"exit_code"`
		Devcouncil map[string]any `json:"devcouncil"`
	}
	if err := json.Unmarshal([]byte(res.Text), &envelope); err != nil {
		t.Fatalf("unparseable envelope: %v (%q)", err, res.Text)
	}
	if envelope.Binary != fake || envelope.Section != "status" || envelope.ExitCode != 0 {
		t.Errorf("envelope = %v", res.Text)
	}
	if envelope.Devcouncil["phase"] != "NEW" {
		t.Errorf("payload was not passed through: %q", res.Text)
	}

	// The CLI was invoked with the section, machine-readable output, and this
	// repository as its project root — the three things every consumer of the
	// result depends on.
	rawArgs, err := os.ReadFile(filepath.Join(filepath.Dir(fake), "args.txt"))
	if err != nil {
		t.Fatalf("the fake CLI was never run: %v", err)
	}
	for _, want := range []string{"--json", "--project-root", f.root} {
		if !strings.Contains(string(rawArgs), want) {
			t.Errorf("invocation %q is missing %q", rawArgs, want)
		}
	}
}

func TestDevInspectScopesGapsAndForcesDeterministicCheck(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	fake := writeFakeCLI(t, dir, `{}`, 0)
	t.Setenv(devInspectEnvBinary, fake)

	f.call("devcouncil_dev_inspect", map[string]any{"section": "gaps", "task_id": "TASK-9"})
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	if !strings.Contains(string(args), "--task-id TASK-9") {
		t.Errorf("gap scoping not passed through: %q", args)
	}

	if err := os.Remove(filepath.Join(dir, "args.txt")); err != nil {
		t.Fatal(err)
	}
	f.call("devcouncil_dev_inspect", map[string]any{"section": "check"})
	args, _ = os.ReadFile(filepath.Join(dir, "args.txt"))
	// The LLM audit costs money and needs keys; the tool runs the evidence
	// gate instead, and does so visibly in its argv.
	if !strings.Contains(string(args), "--verify") {
		t.Errorf("check ran without --verify: %q", args)
	}
}

// TestDevInspectSurfacesFailureWithoutDiscardingPayload covers the honesty
// rule: a non-zero exit from the CLI is an error result whose payload still
// carries whatever the CLI managed to say.
func TestDevInspectSurfacesFailureWithoutDiscardingPayload(t *testing.T) {
	f := newFixture(t)
	t.Setenv(devInspectEnvBinary,
		writeFakeCLI(t, t.TempDir(), `{"error": "no project"}`, 3))

	res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"})
	if !res.IsError {
		t.Fatalf("exit code 3 reported success: %s", res.Text)
	}
	var envelope struct {
		ExitCode   int             `json:"exit_code"`
		Error      string          `json:"error"`
		Devcouncil *map[string]any `json:"devcouncil"`
	}
	if err := json.Unmarshal([]byte(res.Text), &envelope); err != nil {
		t.Fatalf("unparseable failure: %v (%q)", err, res.Text)
	}
	if envelope.ExitCode != 3 || envelope.Error == "" {
		t.Errorf("failure lost the exit code or reason: %s", res.Text)
	}
	if envelope.Devcouncil == nil {
		t.Error("the CLI's partial payload was discarded")
	}
}

// TestDevInspectNamesTheFixWhenTheCLIMissing pins the unavailable shape: no
// binary means an error naming the override variable, never an empty success.
func TestDevInspectNamesTheFixWhenTheCLIMissing(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", "")
	t.Setenv(devInspectEnvBinary, "/nonexistent/devcouncil")

	res := f.call("devcouncil_dev_inspect", map[string]any{})
	if !res.IsError {
		t.Fatalf("a missing CLI reported success: %s", res.Text)
	}
	if !strings.Contains(res.Text, devInspectEnvBinary) && !strings.Contains(res.Text, "could not be determined") {
		t.Errorf("refusal names neither the env var nor its nature: %s", res.Text)
	}
}

// TestDevInspectDoesNotCallPATHDevOrDevcouncil pins the consumer-side guard:
// bare `dev` on PATH is never invoked, and a decoy `devcouncil` that does not
// identify itself as Go DevCouncil on `--json --version` is refused before any
// inspect subcommand runs.
func TestDevInspectDoesNotCallPATHDevOrDevcouncil(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell decoy scripts require POSIX /bin/sh")
	}
	f := newFixture(t)
	t.Setenv(devInspectEnvBinary, "")

	dir := t.TempDir()
	devMarker := filepath.Join(dir, "dev-ran")
	inspectMarker := filepath.Join(dir, "inspect-ran")
	devScript := "#!/bin/sh\necho ran > " + devMarker + "\necho '{}'\n"
	decoyDevcouncil := "#!/bin/sh\nif [ \"$1\" != \"--json\" ] || [ \"$2\" != \"--version\" ]; then echo ran > " + inspectMarker + "; fi\necho '{}'\n"
	if err := execfiletest.WriteFile(filepath.Join(dir, "dev"), []byte(devScript)); err != nil {
		t.Fatal(err)
	}
	if err := execfiletest.WriteFile(filepath.Join(dir, "devcouncil"), []byte(decoyDevcouncil)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"})
	if !res.IsError {
		t.Fatalf("decoy devcouncil reported success: %s", res.Text)
	}
	if _, err := os.Stat(devMarker); err == nil {
		t.Fatal("bare PATH `dev` was invoked")
	}
	if _, err := os.Stat(inspectMarker); err == nil {
		t.Fatal("decoy PATH `devcouncil` ran an inspect subcommand without passing identity verification")
	}
	for _, want := range []string{devInspectEnvBinary, "devcouncil_verify_task", "manvi map"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("unavailable text %q is missing %q", res.Text, want)
		}
	}
}

func TestDevInspectRunsGoDevcouncilBinaryOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub scripts require POSIX /bin/sh")
	}
	f := newFixture(t)
	t.Setenv(devInspectEnvBinary, "")

	dir := t.TempDir()
	argsFile := filepath.Join(dir, "last-args.txt")
	script := `#!/bin/sh
if [ "$1" = "--json" ] && [ "$2" = "--version" ]; then
  echo '{"ok":true,"id":"host","component":"devcouncil","version":"0.2.5"}'
  exit 0
fi
printf '%s\n' "$@" > ` + argsFile + `
echo '{"ok":true,"gate_mode":"enforce"}'
`
	if err := execfiletest.WriteFile(filepath.Join(dir, "devcouncil"), []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	// status -> doctor --json --project-root <root>
	if res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"}); res.IsError {
		t.Fatalf("status failed: %s", res.Text)
	}
	got, _ := readStubFile(argsFile)
	if !strings.Contains(string(got), "doctor\n--json\n--project-root\n"+f.root) {
		t.Fatalf("status args = %q", string(got))
	}

	// gaps -> tool call devcouncil_get_gaps --project-root <root> --args {"task_id":"TASK-7"}
	if res := f.call("devcouncil_dev_inspect", map[string]any{"section": "gaps", "task_id": "TASK-7"}); res.IsError {
		t.Fatalf("gaps failed: %s", res.Text)
	}
	got, _ = readStubFile(argsFile)
	for _, want := range []string{"tool", "call", "devcouncil_get_gaps", "--project-root", f.root, `{"task_id":"TASK-7"}`} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("gaps args = %q, missing %q", string(got), want)
		}
	}

	// check -> doctor --json --mcp --project-root <root>
	if res := f.call("devcouncil_dev_inspect", map[string]any{"section": "check"}); res.IsError {
		t.Fatalf("check failed: %s", res.Text)
	}
	got, _ = readStubFile(argsFile)
	if !strings.Contains(string(got), "doctor\n--json\n--mcp\n--project-root\n"+f.root) {
		t.Fatalf("check args = %q", string(got))
	}
}

func TestDevInspectRejectsUnknownSection(t *testing.T) {
	f := newFixture(t)
	if res := f.call("devcouncil_dev_inspect", map[string]string{"section": "deploy"}); !res.IsError {
		t.Fatalf("unknown section accepted: %s", res.Text)
	}
}

// TestDevInspectLabelsNonJSONOutput covers the version-mismatch case: prose
// comes back labelled as raw_output and degraded rather than parsed as if it
// were structure.
func TestDevInspectLabelsNonJSONOutput(t *testing.T) {
	f := newFixture(t)
	t.Setenv(devInspectEnvBinary, writeFakeCLI(t, t.TempDir(), "Traceback (most recent call last)", 1))

	res := f.call("devcouncil_dev_inspect", map[string]any{})
	var envelope struct {
		RawOutput  string   `json:"raw_output"`
		Degraded   []string `json:"degraded"`
		Devcouncil any      `json:"devcouncil"`
	}
	if err := json.Unmarshal([]byte(res.Text), &envelope); err != nil {
		t.Fatalf("unparseable: %v (%q)", err, res.Text)
	}
	if envelope.RawOutput == "" || envelope.Devcouncil != nil {
		t.Errorf("prose was not labelled as raw: %s", res.Text)
	}
	if len(envelope.Degraded) == 0 {
		t.Error("non-JSON output was not reported as degraded")
	}
}

// The notes are for the model, which reads Text, not for the session log alone:
// a successful exit used to marshal the envelope before the notes went into it,
// so the same two degradations were recorded and never shown.
func TestDevInspectNotesReachTheModelOnSuccess(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	cases := map[string]string{
		"not JSON":  writeFakeCLI(t, dir, "version mismatch, no JSON here", 0),
		"truncated": writeTruncatingCLI(t, dir),
	}
	for name, bin := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv(devInspectEnvBinary, bin)
			res := f.call("devcouncil_dev_inspect", map[string]any{})
			if res.IsError {
				t.Fatalf("exit 0 reported failure: %.200s", res.Text)
			}
			var envelope struct {
				Degraded []string `json:"degraded"`
			}
			if err := json.Unmarshal([]byte(res.Text), &envelope); err != nil {
				t.Fatalf("unparseable: %v", err)
			}
			if len(envelope.Degraded) == 0 || len(envelope.Degraded) != len(res.Degraded) {
				t.Fatalf("model sees degraded=%v, session log sees %v", envelope.Degraded, res.Degraded)
			}
		})
	}
}

// writeTruncatingCLI prints a document past the capture cap.
func writeTruncatingCLI(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "fake-truncating")
	script := "#!/bin/sh\nhead -c " + itoa(maxGitOutputBytes+4096) + " /dev/zero | tr '\\0' x\n"
	if err := execfiletest.WriteFile(path, []byte(script)); err != nil {
		t.Fatal(err)
	}
	return path
}
