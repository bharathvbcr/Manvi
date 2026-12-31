package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPeerDriversRegisteredWithEnvOverridesAndUncontainedPolicy(t *testing.T) {
	for _, name := range []string{"aider", "pi", "opencode", "openhands", "swe-agent"} {
		if !slices.Contains(KnownHarnesses, name) {
			t.Fatalf("KnownHarnesses missing %q: %v", name, KnownHarnesses)
		}
	}

	t.Setenv("MANVIBENCH_AIDER_BIN", "/custom/aider")
	t.Setenv("MANVIBENCH_PI_BIN", "/custom/pi")
	t.Setenv("MANVIBENCH_OPENCODE_BIN", "/custom/opencode")
	t.Setenv("MANVIBENCH_OPENHANDS_BIN", "/custom/openhands")
	t.Setenv("MANVIBENCH_SWE_AGENT_BIN", "/custom/sweagent")

	cases := []struct {
		name    string
		wantBin string
	}{
		{name: "aider", wantBin: "/custom/aider"},
		{name: "pi", wantBin: "/custom/pi"},
		{name: "opencode", wantBin: "/custom/opencode"},
		{name: "openhands", wantBin: "/custom/openhands"},
		{name: "swe-agent", wantBin: "/custom/sweagent"},
	}
	for _, tc := range cases {
		drv, err := ResolveDriver(tc.name, DriverFactoryConfig{})
		if err != nil {
			t.Fatalf("ResolveDriver(%q): %v", tc.name, err)
		}
		if drv.Name() != tc.name {
			t.Fatalf("drv.Name() = %q, want %q", drv.Name(), tc.name)
		}
		if drv.ManagesOwnSandbox() {
			t.Fatalf("%s reported ManagesOwnSandbox() == true; third-party CLIs must require --allow-uncontained", tc.name)
		}
		g, ok := drv.(*GenericCLIDriver)
		if !ok {
			t.Fatalf("%s driver type = %T, want *GenericCLIDriver", tc.name, drv)
		}
		if g.Binary != tc.wantBin {
			t.Fatalf("%s Binary = %q, want %q", tc.name, g.Binary, tc.wantBin)
		}
		if g.Unverified != "" {
			t.Fatalf("%s still has hardcoded Unverified=%q", tc.name, g.Unverified)
		}
		if g.Capability == nil {
			t.Fatalf("%s CapabilitySpec is nil; must probe CLI capabilities dynamically", tc.name)
		}
		if g.BuildEnv == nil {
			t.Fatalf("%s BuildEnv is nil; must wire non-credential local endpoint env vars", tc.name)
		}
	}
}

func TestPeerDriverCapabilityProbePassAndFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}

	cases := []struct {
		name         string
		versionOut   string
		helpMatch    string
		goodHelp     string
		badHelp      string
		missingToken string
		noVersion    bool
	}{
		{
			name:         "aider",
			versionOut:   "aider 0.86.1",
			helpMatch:    `[ "$1" = "--help" ]`,
			goodHelp:     "usage: aider [--yes-always] [--no-auto-commits] [--model MODEL] [--openai-api-base URL] [--message MSG]\n",
			badHelp:      "usage: aider [--yes-always] [--no-auto-commits] [--model MODEL] [--message MSG]\n",
			missingToken: "--openai-api-base",
		},
		{
			name:         "pi",
			versionOut:   "0.73.1",
			helpMatch:    `[ "$1" = "--help" ]`,
			goodHelp:     "Usage: pi [options] [messages...]\n  --print, -p\n  --provider <name>\n  --model <pattern>\n",
			badHelp:      "Usage: pi [options] [messages...]\n  --print, -p\n  --model <pattern>\n",
			missingToken: "--provider",
		},
		{
			name:         "opencode",
			versionOut:   "opencode 1.19.6",
			helpMatch:    `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			goodHelp:     "Usage: opencode run [options] -- <prompt>\n  --model <id>\n",
			badHelp:      "Usage: opencode run [options] -- <prompt>\n",
			missingToken: "--model",
		},
		{
			name:         "openhands",
			versionOut:   "openhands 0.41.0",
			helpMatch:    `[ "$1" = "--help" ]`,
			goodHelp:     "Usage: openhands [options]\n  --headless\n  --override-with-envs\n  --task <prompt>\n",
			badHelp:      "Usage: openhands [options]\n  --headless\n  --override-with-envs\n",
			missingToken: "--task",
		},
		{
			// What 1.1.0 does: --version is a usage error, its version heads the help
			// output, and the help names no api_base or problem_statement.text.
			name:         "swe-agent",
			versionOut:   "INFO This is SWE-agent version 1.1.0",
			noVersion:    true,
			helpMatch:    `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			goodHelp:     "INFO This is SWE-agent version 1.1.0\nsweagent run --config config/default.yaml --agent.model.name \"gpt-4o\" \\\n    --env.deployment.type=modal --env.repo.path /path/to/repo \\\n    --problem_statement.path=/path/to/problem_statement.md\n",
			badHelp:      "INFO This is SWE-agent version 1.1.0\nUsage: sweagent run [options]\n  --agent.model.name <id>\n  --agent.model.api_base <url>\n  --problem_statement.text <prompt>\n",
			missingToken: "--env.repo.path",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			versionCase := "if [ \"$1\" = \"--version\" ]; then echo '" + tc.versionOut + "'; exit 0; fi\n"
			if tc.noVersion {
				versionCase = "if [ \"$1\" = \"--version\" ]; then echo 'usage: ' >&2; exit 2; fi\n"
			}
			goodBin := writeScript(t, tc.name+"-good",
				versionCase+
					"if "+tc.helpMatch+"; then printf '%s' '"+tc.goodHelp+"'; exit 0; fi\n"+
					"exit 2\n")
			drv, err := ResolveDriver(tc.name, DriverFactoryConfig{Binaries: map[string]string{tc.name: goodBin}})
			if err != nil {
				t.Fatal(err)
			}
			probe := drv.Probe(context.Background())
			if !probe.Available {
				t.Fatalf("good %s probe unavailable: %+v", tc.name, probe)
			}
			if probe.Version != tc.versionOut {
				t.Fatalf("good %s probe version = %q, want %q", tc.name, probe.Version, tc.versionOut)
			}

			badBin := writeScript(t, tc.name+"-bad",
				versionCase+
					"if "+tc.helpMatch+"; then printf '%s' '"+tc.badHelp+"'; exit 0; fi\n"+
					"exit 2\n")
			badDrv, err := ResolveDriver(tc.name, DriverFactoryConfig{Binaries: map[string]string{tc.name: badBin}})
			if err != nil {
				t.Fatal(err)
			}
			badProbe := badDrv.Probe(context.Background())
			if badProbe.Available {
				t.Fatalf("bad %s probe unexpectedly available: %+v", tc.name, badProbe)
			}
			if !strings.Contains(badProbe.Reason, tc.missingToken) {
				t.Fatalf("bad %s probe reason = %q, want missing token %q", tc.name, badProbe.Reason, tc.missingToken)
			}
			if _, err := badDrv.RunEpisode(context.Background(), EpisodeRequest{
				SandboxDir: t.TempDir(),
				Timeout:    5 * time.Second,
			}); err == nil {
				t.Fatalf("bad %s RunEpisode succeeded despite missing required flag %s", tc.name, tc.missingToken)
			}
		})
	}
}

func TestPeerDriversForwardLocalEndpointWithoutPaidAPIKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret-must-not-leak")
	t.Setenv("OPENAI_API_KEY", "sk-openai-secret-must-not-leak")
	t.Setenv("GEMINI_API_KEY", "gemini-secret-must-not-leak")
	t.Setenv("LOCAL_API_KEY", "local-secret-must-not-leak")

	cases := []struct {
		name      string
		helpMatch string
		goodHelp  string
		wantArgs  []string
		wantEnv   []string
		urlFlag   string
	}{
		{
			name:      "aider",
			helpMatch: `[ "$1" = "--help" ]`,
			goodHelp:  "usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG\n",
			wantArgs:  []string{"--yes-always", "--no-auto-commits", "--openai-api-base", "--model", "openai/qwen2.5-0.5b-instruct"},
			wantEnv:   []string{"OPENAI_API_BASE=", "OPENAI_BASE_URL="},
			urlFlag:   "--openai-api-base",
		},
		{
			name:      "pi",
			helpMatch: `[ "$1" = "--help" ]`,
			goodHelp:  "Usage: pi --print --provider <name> --model <id>\n",
			wantArgs:  []string{"--print", "--provider", "local", "--model", "qwen2.5-0.5b-instruct"},
			wantEnv:   []string{"OPENAI_API_BASE=", "OPENAI_BASE_URL=", "PI_OFFLINE=1"},
		},
		{
			name:      "opencode",
			helpMatch: `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			goodHelp:  "Usage: opencode run --model <id> -- <prompt>\n",
			wantArgs:  []string{"run", "--model", "local/qwen2.5-0.5b-instruct"},
			wantEnv:   []string{"OPENAI_BASE_URL="},
		},
		{
			name:      "openhands",
			helpMatch: `[ "$1" = "--help" ]`,
			goodHelp:  "Usage: openhands --headless --task <prompt> --override-with-envs\n",
			// Without --override-with-envs it ignores LLM_BASE_URL and LLM_MODEL.
			wantArgs: []string{"--headless", "--override-with-envs", "--task=Fix the bug in app.py"},
			wantEnv:  []string{"LLM_BASE_URL=", "LLM_API_KEY=local", "OPENAI_BASE_URL=", "LLM_MODEL=openai/qwen2.5-0.5b-instruct"},
		},
		{
			name:      "swe-agent",
			helpMatch: `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			goodHelp:  "sweagent run --config config/default.yaml --agent.model.name \"gpt-4o\" \\\n    --env.deployment.type=modal --env.repo.path /path/to/repo \\\n    --problem_statement.path=/path/to/problem_statement.md\n",
			wantArgs:  []string{"run", "--agent.model.name", "openai/qwen2.5-0.5b-instruct", "--agent.model.api_base"},
			wantEnv:   []string{"OPENAI_BASE_URL="},
			urlFlag:   "--agent.model.api_base",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeScript(t, tc.name+"-run",
				"if [ \"$1\" = \"--version\" ]; then echo '"+tc.name+" 1.0.0'; exit 0; fi\n"+
					"if "+tc.helpMatch+"; then printf '%s' '"+tc.goodHelp+"'; exit 0; fi\n"+
					"printf 'ARGS:'\n"+
					"for a in \"$@\"; do printf ' [%s]' \"$a\"; done\n"+
					"printf '\\nENV_OPENAI_API_BASE=%s\\n' \"$OPENAI_API_BASE\"\n"+
					"printf 'ENV_OPENAI_BASE_URL=%s\\n' \"$OPENAI_BASE_URL\"\n"+
					"printf 'ENV_LLM_BASE_URL=%s\\n' \"$LLM_BASE_URL\"\n"+
					"printf 'ENV_LLM_MODEL=%s\\n' \"$LLM_MODEL\"\n"+
					"printf 'ENV_LLM_API_KEY=%s\\n' \"$LLM_API_KEY\"\n"+
					"printf 'ENV_OPENCODE_CONFIG_CONTENT=%s\\n' \"$OPENCODE_CONFIG_CONTENT\"\n"+
					"printf 'ENV_PI_OFFLINE=%s\\n' \"$PI_OFFLINE\"\n"+
					"printf 'ENV_PI_CODING_AGENT_DIR=%s\\n' \"$PI_CODING_AGENT_DIR\"\n"+
					"printf 'ENV_ANTHROPIC_API_KEY=%s\\n' \"$ANTHROPIC_API_KEY\"\n"+
					"printf 'ENV_OPENAI_API_KEY=%s\\n' \"$OPENAI_API_KEY\"\n"+
					"printf 'ENV_GEMINI_API_KEY=%s\\n' \"$GEMINI_API_KEY\"\n"+
					"printf 'ENV_LOCAL_API_KEY=%s\\n' \"$LOCAL_API_KEY\"\n"+
					"exit 0\n")

			drv, err := ResolveDriver(tc.name, DriverFactoryConfig{Binaries: map[string]string{tc.name: bin}})
			if err != nil {
				t.Fatal(err)
			}
			privTmp := t.TempDir()
			sandboxDir := t.TempDir()
			out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
				Task:          Task{Instruction: "Fix the bug in app.py"},
				SandboxDir:    sandboxDir,
				PrivateTmpDir: privTmp,
				Provider:      "local",
				Model:         "qwen2.5-0.5b-instruct",
				BaseURL:       "http://127.0.0.1:8080/v1",
				Timeout:       5 * time.Second,
			})
			if err != nil {
				t.Fatalf("RunEpisode(%s): %v", tc.name, err)
			}
			// These fakes only print what they were given, so no episode here starts.
			if out.ExitCode != 0 {
				t.Fatalf("RunEpisode(%s) outcome = %+v", tc.name, out)
			}
			// Extract the ephemeral loopback proxy URL from ENV_OPENAI_BASE_URL.
			var proxyURL string
			for _, line := range strings.Split(out.RawOutput, "\n") {
				if strings.HasPrefix(line, "ENV_OPENAI_BASE_URL=") {
					proxyURL = strings.TrimSpace(strings.TrimPrefix(line, "ENV_OPENAI_BASE_URL="))
					break
				}
			}
			if !strings.HasPrefix(proxyURL, "http://127.0.0.1:") || !strings.HasSuffix(proxyURL, "/v1") || proxyURL == "http://127.0.0.1:8080/v1" {
				t.Fatalf("%s expected ephemeral loopback proxy URL, got %q\n%s", tc.name, proxyURL, out.RawOutput)
			}
			for _, want := range tc.wantArgs {
				if !strings.Contains(out.RawOutput, "["+want+"]") {
					t.Errorf("%s args output missing %q:\n%s", tc.name, want, out.RawOutput)
				}
			}
			if tc.urlFlag != "" && !strings.Contains(out.RawOutput, "["+tc.urlFlag+"] ["+proxyURL+"]") {
				t.Errorf("%s args output missing proxy URL %q after %s:\n%s", tc.name, proxyURL, tc.urlFlag, out.RawOutput)
			}
			for _, wantPrefix := range tc.wantEnv {
				wantLine := "ENV_" + wantPrefix
				if strings.HasSuffix(wantPrefix, "=") {
					wantLine += proxyURL
				}
				if !strings.Contains(out.RawOutput, wantLine) {
					t.Errorf("%s env output missing %q:\n%s", tc.name, wantLine, out.RawOutput)
				}
			}
			if tc.name == "opencode" {
				if strings.Contains(out.RawOutput, "[--base-url]") {
					t.Errorf("opencode must not pass --base-url CLI flag:\n%s", out.RawOutput)
				}
				var cfgLine string
				for _, line := range strings.Split(out.RawOutput, "\n") {
					if strings.HasPrefix(line, "ENV_OPENCODE_CONFIG_CONTENT=") {
						cfgLine = strings.TrimPrefix(line, "ENV_OPENCODE_CONFIG_CONTENT=")
						break
					}
				}
				if cfgLine == "" {
					t.Fatalf("opencode missing OPENCODE_CONFIG_CONTENT env:\n%s", out.RawOutput)
				}
				var parsed map[string]any
				if err := json.Unmarshal([]byte(cfgLine), &parsed); err != nil {
					t.Fatalf("opencode OPENCODE_CONFIG_CONTENT invalid JSON %q: %v", cfgLine, err)
				}
				if !strings.Contains(cfgLine, proxyURL) || !strings.Contains(cfgLine, "qwen2.5-0.5b-instruct") {
					t.Errorf("opencode OPENCODE_CONFIG_CONTENT missing proxyURL %q or model: %s", proxyURL, cfgLine)
				}
			}
			if tc.name == "openhands" {
				if strings.Contains(out.RawOutput, "[--base-url]") || strings.Contains(out.RawOutput, "[--model]") {
					t.Errorf("openhands must not pass --base-url or --model CLI flags:\n%s", out.RawOutput)
				}
			}
			if tc.name == "swe-agent" {
				wantRepoArg := "[--env.repo.path=" + sandboxDir + "]"
				if !strings.Contains(out.RawOutput, wantRepoArg) {
					t.Errorf("swe-agent missing %s:\n%s", wantRepoArg, out.RawOutput)
				}
			}
			if tc.name == "pi" {
				cfgPath := filepath.Join(privTmp, "pi-agent", "models.json")
				rawCfg, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatalf("pi did not write local models.json at %s: %v", cfgPath, err)
				}
				if !strings.Contains(string(rawCfg), proxyURL) || !strings.Contains(string(rawCfg), "qwen2.5-0.5b-instruct") {
					t.Errorf("pi models.json missing proxy endpoint %q / model: %s", proxyURL, string(rawCfg))
				}
				if !strings.Contains(out.RawOutput, "ENV_PI_CODING_AGENT_DIR="+filepath.Join(privTmp, "pi-agent")) {
					t.Errorf("pi env output missing PI_CODING_AGENT_DIR:\n%s", out.RawOutput)
				}
			}
			for _, secret := range []string{
				"sk-ant-secret-must-not-leak",
				"sk-openai-secret-must-not-leak",
				"gemini-secret-must-not-leak",
				"local-secret-must-not-leak",
			} {
				if strings.Contains(out.RawOutput, secret) {
					t.Fatalf("%s leaked withheld API key %q into subprocess env", tc.name, secret)
				}
			}
		})
	}
}

func TestBuildAndExportPublishedSummaryV1(t *testing.T) {
	report := HeadToHeadReport{
		Tag:             "local-h2h",
		ScheduleMode:    "rotate",
		Seed:            0,
		Repeat:          2,
		Tasks:           []string{"binsearch", "classfix"},
		ActiveHarnesses: []string{"manvi", "manvi-cli"},
		Harnesses: []HarnessSummaryStats{
			{
				Harness:   "manvi",
				Available: true,
				N:         4,
				NUsable:   4,
				Passed:    3,
				PassRate:  75.0,
				PerTask: map[string]TaskHarnessStats{
					"binsearch": {Task: "binsearch", N: 2, Passed: 2, PassRate: 100.0, WallSpread: WallSpread{Min: 1.2, Median: 1.4, Max: 1.6, Count: 2}},
					"classfix":  {Task: "classfix", N: 2, Passed: 1, PassRate: 50.0, WallSpread: WallSpread{Min: 2.0, Median: 2.3, Max: 2.6, Count: 2}},
				},
			},
			{
				Harness:   "manvi-cli",
				Available: true,
				N:         4,
				NUsable:   4,
				Passed:    2,
				PassRate:  50.0,
				PerTask: map[string]TaskHarnessStats{
					"binsearch": {Task: "binsearch", N: 2, Passed: 1, PassRate: 50.0, WallSpread: WallSpread{Min: 1.5, Median: 1.7, Max: 1.9, Count: 2}},
					"classfix":  {Task: "classfix", N: 2, Passed: 1, PassRate: 50.0, WallSpread: WallSpread{Min: 2.2, Median: 2.5, Max: 2.8, Count: 2}},
				},
			},
		},
		ExecutionOrder: []RoundOrder{
			{Task: "binsearch", Rep: 0, Order: []string{"manvi", "manvi-cli"}},
			{Task: "classfix", Rep: 0, Order: []string{"manvi-cli", "manvi"}},
		},
	}

	// Synthetic and replay providers must be refused.
	for _, badProvider := range []string{"", "replay", "fixture", "mock", "synthetic", "scripted-replay", "stub", "fake"} {
		if _, err := BuildPublishedSummaryV1(report, PublishOptions{Provider: badProvider}); err == nil {
			t.Errorf("BuildPublishedSummaryV1 accepted synthetic/empty provider %q", badProvider)
		}
	}

	// Valid local interleaved export writes summary.json, report.md, head_to_head.json.
	publishDir := t.TempDir()
	summaryPath, err := ExportPublishedRun(publishDir, report, map[string]any{"tag": "local-h2h"}, PublishOptions{
		RunID:    "20261219-local-test",
		RunDate:  "2026-12-19",
		Provider: "local",
		Host:     "linux/amd64 (redacted-host)",
		Model:    "qwen2.5-0.5b-instruct",
		ToolVersions: map[string]string{
			"manvi":     "git-abc1234",
			"manvi-cli": "manvi 0.3.0",
		},
	})
	if err != nil {
		t.Fatalf("ExportPublishedRun: %v", err)
	}
	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read exported summary.json: %v", err)
	}
	var got PublishedSummaryV1
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal exported summary.json: %v", err)
	}
	if got.SchemaVersion != 1 || got.Provider != "local" || !got.Interleaved || got.RepeatCount != 2 {
		t.Fatalf("exported manifest header = %+v", got)
	}
	if len(got.Tools) != 2 || len(got.Corpora) != 2 || len(got.Metrics) != 4 {
		t.Fatalf("exported manifest counts: tools=%d corpora=%d metrics=%d", len(got.Tools), len(got.Corpora), len(got.Metrics))
	}
	runDir := filepath.Dir(summaryPath)
	for _, rel := range []string{"report.md", "head_to_head.json", "summary.json"} {
		if _, err := os.Stat(filepath.Join(runDir, rel)); err != nil {
			t.Fatalf("expected published artifact %s: %v", rel, err)
		}
	}
}

func TestRunRefusesPublishDirWithReplayProvider(t *testing.T) {
	tmp := t.TempDir()
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        repoBenchRoot(t),
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Provider:         "replay",
		ReplayDir:        filepath.Join(repoBenchRoot(t), "ci", "replay"),
		Model:            "replay-ci-model",
		Tasks:            []string{"binsearch"},
		Harnesses:        []string{"manvi"},
		Repeat:           1,
		MaxSteps:         5,
		Timeout:          time.Minute,
		AllowUncontained: true,
		PublishDir:       filepath.Join(tmp, "published"),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "refuses synthetic or replay provider") {
		t.Fatalf("Run with --publish-dir and replay provider = %v, want synthetic/replay refusal", err)
	}
}

func TestPeerDriversForwardStructuredOutputAndSamplingFlagsWhenProbed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}

	temp := 0.2
	topP := 0.85
	seed := 42

	cases := []struct {
		name      string
		helpMatch string
		helpOut   string
		wantArgs  []string
		fixture   string
		wantPT    int
		wantOT    int
		wantSteps int
		wantCalls int
		wantErrs  int
	}{
		{
			name:      "opencode",
			helpMatch: `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			helpOut:   "Usage: opencode run [options] -- <prompt>\n  --model <id>\n  --format <fmt>\n  --max-steps <n>\n  --temperature <f>\n  --top-p <f>\n  --seed <n>\n",
			wantArgs:  []string{"run", "--format", "json", "--max-steps", "12", "--temperature", "0.2", "--top-p", "0.85", "--seed", "42"},
			fixture: `{"type":"tool_use","part":{"type":"tool","tool":"bash","state":{"status":"completed"}}}
{"type":"tool_use","part":{"type":"tool","tool":"edit","state":{"status":"error"}}}
{"type":"step_finish","part":{"tokens":{"input":310,"output":75},"cost":0.002}}
{"type":"step_finish","part":{"tokens":{"input":190,"output":45},"cost":0.001}}`,
			wantPT:    500,
			wantOT:    120,
			wantSteps: 2,
			wantCalls: 2,
			wantErrs:  1,
		},
		{
			name:      "pi",
			helpMatch: `[ "$1" = "--help" ]`,
			helpOut:   "Usage: pi [options] [prompt]\n  --print, -p\n  --provider <name>\n  --model <id>\n  --mode <mode>\n  --max-steps <n>\n",
			wantArgs:  []string{"--print", "--mode", "json", "--max-steps", "12", "--provider", "local"},
			fixture: `{"type":"tool_execution_start","toolCallId":"t1","toolName":"read"}
{"type":"tool_execution_end","toolCallId":"t1","isError":false}
{"type":"tool_execution_start","toolCallId":"t2","toolName":"bash"}
{"type":"tool_execution_end","toolCallId":"t2","isError":true}
{"type":"message_end","message":{"role":"assistant","usage":{"input":400,"output":80,"cost":{"total":0.004}}}}`,
			wantPT:    400,
			wantOT:    80,
			wantSteps: 1,
			wantCalls: 2,
			wantErrs:  1,
		},
		{
			name:      "openhands",
			helpMatch: `[ "$1" = "--help" ]`,
			helpOut:   "Usage: openhands [options]\n  --headless\n  --override-with-envs\n  --task <prompt>\n  --json\n  --max-iterations <n>\n  --temperature <f>\n  --top-p <f>\n  --seed <n>\n",
			wantArgs:  []string{"--headless", "--json", "--max-iterations", "12", "--temperature", "0.2", "--top-p", "0.85", "--seed", "42"},
			fixture: `{"type":"tool_call","name":"run"}
{"type":"tool_result","name":"run","exit_code":1}
{"metrics":{"prompt_tokens":260,"completion_tokens":60,"accumulated_cost":0.003},"iterations":3}`,
			wantPT:    260,
			wantOT:    60,
			wantSteps: 3,
			wantCalls: 1,
			wantErrs:  1,
		},
		{
			name:      "swe-agent",
			helpMatch: `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			helpOut:   "Usage: sweagent run [options]\n  --agent.model.name <id>\n  --agent.model.api_base <url>\n  --problem_statement.text <prompt>\n  --env.repo.path <dir>\n  --output_format <fmt>\n  --agent.model.per_instance_call_limit <n>\n  --agent.model.temperature <f>\n  --agent.model.top_p <f>\n  --agent.model.seed <n>\n",
			wantArgs:  []string{"run", "--output_format", "json", "--agent.model.per_instance_call_limit", "12", "--agent.model.temperature", "0.2", "--agent.model.top_p", "0.85", "--agent.model.seed", "42"},
			fixture: `{"type":"tool_call","name":"bash"}
{"type":"tool_result","status":"ok"}
{"info":{"model_stats":{"tokens_sent":600,"tokens_received":150,"api_calls":4,"instance_cost":0.005}}}`,
			wantPT:    600,
			wantOT:    150,
			wantSteps: 4,
			wantCalls: 1,
			wantErrs:  0,
		},
		{
			name:      "aider",
			helpMatch: `[ "$1" = "--help" ]`,
			helpOut:   "usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG --max-steps N --temperature T --top-p P --seed S\n",
			wantArgs:  []string{"--yes-always", "--no-auto-commits", "--max-steps", "12", "--temperature", "0.2", "--top-p", "0.85", "--seed", "42"},
			fixture:   "Tokens: 1.2k sent, 300 received. Cost: $0.01 message, $0.02 session.\nsteps: 2\ntool_calls: 3\ntool_errors: 1\n",
			wantPT:    1200,
			wantOT:    300,
			wantSteps: 2,
			wantCalls: 3,
			wantErrs:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsLog := filepath.Join(t.TempDir(), "args.txt")
			fixtureFile := filepath.Join(t.TempDir(), "fixture.out")
			if err := os.WriteFile(fixtureFile, []byte(tc.fixture+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := writeScript(t, tc.name+"-telemetry",
				"if [ \"$1\" = \"--version\" ]; then echo '"+tc.name+" 1.0.0'; exit 0; fi\n"+
					"if "+tc.helpMatch+"; then printf '%s' '"+tc.helpOut+"'; exit 0; fi\n"+
					"for a in \"$@\"; do printf '[%s] ' \"$a\"; done > \""+argsLog+"\"\n"+
					"cat \""+fixtureFile+"\"\n"+
					"exit 0\n")

			drv, err := ResolveDriver(tc.name, DriverFactoryConfig{Binaries: map[string]string{tc.name: bin}})
			if err != nil {
				t.Fatal(err)
			}
			privTmp := t.TempDir()
			out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
				Task:          Task{Instruction: "Fix the bug"},
				SandboxDir:    t.TempDir(),
				PrivateTmpDir: privTmp,
				Provider:      "local",
				Model:         "qwen2.5-0.5b-instruct",
				BaseURL:       "http://127.0.0.1:8080/v1",
				MaxSteps:      12,
				Temperature:   &temp,
				TopP:          &topP,
				Seed:          &seed,
				Timeout:       5 * time.Second,
			})
			if err != nil {
				t.Fatalf("RunEpisode(%s): %v", tc.name, err)
			}
			rawArgs, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatalf("read args log: %v", err)
			}
			argsStr := string(rawArgs)
			for _, want := range tc.wantArgs {
				if !strings.Contains(argsStr, "["+want+"]") {
					t.Errorf("%s args missing %q: %s", tc.name, want, argsStr)
				}
			}
			if tc.name == "pi" {
				cfgBytes, err := os.ReadFile(filepath.Join(privTmp, "pi-agent", "models.json"))
				if err != nil {
					t.Fatalf("read pi models.json: %v", err)
				}
				cfgStr := string(cfgBytes)
				for _, wantSub := range []string{`"temperature":0.2`, `"topP":0.85`, `"seed":42`} {
					if !strings.Contains(cfgStr, wantSub) {
						t.Errorf("pi models.json missing %s: %s", wantSub, cfgStr)
					}
				}
			}
			if out.PromptTokensMissing || out.PromptTokens != tc.wantPT {
				t.Errorf("%s PromptTokens=%d (missing=%v), want %d", tc.name, out.PromptTokens, out.PromptTokensMissing, tc.wantPT)
			}
			if out.OutputTokensMissing || out.OutputTokens != tc.wantOT {
				t.Errorf("%s OutputTokens=%d (missing=%v), want %d", tc.name, out.OutputTokens, out.OutputTokensMissing, tc.wantOT)
			}
			if out.StepsMissing || out.Steps != tc.wantSteps {
				t.Errorf("%s Steps=%d (missing=%v), want %d", tc.name, out.Steps, out.StepsMissing, tc.wantSteps)
			}
			if out.ToolCallsMissing || out.ToolCalls != tc.wantCalls {
				t.Errorf("%s ToolCalls=%d (missing=%v), want %d", tc.name, out.ToolCalls, out.ToolCallsMissing, tc.wantCalls)
			}
			if out.ToolErrorsMissing || out.ToolErrors != tc.wantErrs {
				t.Errorf("%s ToolErrors=%d (missing=%v), want %d", tc.name, out.ToolErrors, out.ToolErrorsMissing, tc.wantErrs)
			}
		})
	}
}

func TestResolvePeerCLIAllLocalPeersAndCredentialWithholding(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-withheld-resolve-peer")
	t.Setenv("OPENAI_API_KEY", "sk-openai-withheld-resolve-peer")
	t.Setenv("GEMINI_API_KEY", "gemini-withheld-resolve-peer")
	t.Setenv("LOCAL_API_KEY", "local-withheld-resolve-peer")

	endpoint := "http://127.0.0.1:8080/v1"
	model := "qwen2.5-0.5b-instruct"
	prompt := "Summarize app.py"
	workspace := t.TempDir()

	for _, peer := range []string{"manvi", "aider", "opencode", "pi", "openhands", "swe-agent"} {
		t.Run(peer, func(t *testing.T) {
			privTmp := t.TempDir()
			var buf bytes.Buffer
			err := runResolvePeerCLI([]string{
				"--peer", peer,
				"--endpoint", endpoint,
				"--model", model,
				"--workspace", workspace,
				"--prompt", prompt,
				"--private-tmp-dir", privTmp,
			}, &buf)
			if err != nil {
				t.Fatalf("runResolvePeerCLI(%s): %v", peer, err)
			}

			var got ResolvedPeerCommand
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal resolve-peer output for %s: %v\nraw=%s", peer, err, buf.String())
			}
			if got.Peer != peer {
				t.Fatalf("peer = %q, want %q", got.Peer, peer)
			}
			if len(got.Argv) == 0 {
				t.Fatalf("%s returned empty argv", peer)
			}
			// Verify no withheld credentials leaked into env.
			for _, withheldKey := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "LOCAL_API_KEY"} {
				if val, exists := got.Env[withheldKey]; exists {
					t.Fatalf("%s leaked withheld env %s=%q", peer, withheldKey, val)
				}
			}

			switch peer {
			case "manvi":
				if !slices.Contains(got.Argv, "run") || !slices.Contains(got.Argv, "--json") {
					t.Errorf("manvi argv = %v, want run --json", got.Argv)
				}
				if got.Env["MANVI_LLM_LOCAL_BASE_URL"] != endpoint {
					t.Errorf("manvi MANVI_LLM_LOCAL_BASE_URL = %q, want %q", got.Env["MANVI_LLM_LOCAL_BASE_URL"], endpoint)
				}
				if got.Env["MANVI_LLM_LOCAL_MODEL"] != model {
					t.Errorf("manvi MANVI_LLM_LOCAL_MODEL = %q, want %q", got.Env["MANVI_LLM_LOCAL_MODEL"], model)
				}
			case "aider":
				if !slices.Contains(got.Argv, "--openai-api-base") || !slices.Contains(got.Argv, "--yes-always") {
					t.Errorf("aider argv = %v, missing expected flags", got.Argv)
				}
				if got.Env["OPENAI_BASE_URL"] != endpoint || got.Env["OPENAI_API_BASE"] != endpoint {
					t.Errorf("aider endpoint env mismatch: %v", got.Env)
				}
			case "opencode":
				if slices.Contains(got.Argv, "--base-url") {
					t.Errorf("opencode argv must not include --base-url: %v", got.Argv)
				}
				if !slices.Contains(got.Argv, "local/"+model) {
					t.Errorf("opencode argv missing local/%s: %v", model, got.Argv)
				}
				cfgStr := got.Env["OPENCODE_CONFIG_CONTENT"]
				if cfgStr == "" {
					t.Fatalf("opencode missing OPENCODE_CONFIG_CONTENT")
				}
				var cfg map[string]any
				if err := json.Unmarshal([]byte(cfgStr), &cfg); err != nil {
					t.Fatalf("opencode OPENCODE_CONFIG_CONTENT invalid JSON: %v", err)
				}
				if !strings.Contains(cfgStr, endpoint) || !strings.Contains(cfgStr, model) {
					t.Errorf("opencode OPENCODE_CONFIG_CONTENT missing endpoint/model: %s", cfgStr)
				}
			case "pi":
				if !slices.Contains(got.Argv, "--print") || !slices.Contains(got.Argv, "local") {
					t.Errorf("pi argv missing --print / local: %v", got.Argv)
				}
				cfgDir := got.Env["PI_CODING_AGENT_DIR"]
				wantCfgPath := filepath.Join(privTmp, "pi-agent", "models.json")
				if cfgDir != filepath.Join(privTmp, "pi-agent") {
					t.Errorf("pi PI_CODING_AGENT_DIR = %q, want %q", cfgDir, filepath.Join(privTmp, "pi-agent"))
				}
				if !slices.Contains(got.ConfigPaths, wantCfgPath) {
					t.Errorf("pi config_paths = %v, want %q", got.ConfigPaths, wantCfgPath)
				}
				rawCfg, err := os.ReadFile(wantCfgPath)
				if err != nil {
					t.Fatalf("pi models.json not written at %s: %v", wantCfgPath, err)
				}
				if !strings.Contains(string(rawCfg), endpoint) || !strings.Contains(string(rawCfg), model) {
					t.Errorf("pi models.json missing endpoint/model: %s", string(rawCfg))
				}
			case "openhands":
				if !slices.Contains(got.Argv, "--headless") || !slices.Contains(got.Argv, "--task="+prompt) {
					t.Errorf("openhands argv = %v, want --headless and --task", got.Argv)
				}
				if slices.Contains(got.Argv, "--base-url") || slices.Contains(got.Argv, "--model") {
					t.Errorf("openhands argv must not include --base-url or --model: %v", got.Argv)
				}
				if got.Env["LLM_BASE_URL"] != endpoint || got.Env["LLM_MODEL"] != "openai/"+model {
					t.Errorf("openhands env LLM_BASE_URL=%q LLM_MODEL=%q", got.Env["LLM_BASE_URL"], got.Env["LLM_MODEL"])
				}
			case "swe-agent":
				wantRepo := "--env.repo.path=" + workspace
				if !slices.Contains(got.Argv, wantRepo) {
					t.Errorf("swe-agent argv missing %s: %v", wantRepo, got.Argv)
				}
				if !slices.Contains(got.Argv, "--agent.model.api_base") || !slices.Contains(got.Argv, endpoint) {
					t.Errorf("swe-agent argv missing api_base: %v", got.Argv)
				}
				// It works in a container: without this the workspace never changes.
				if !slices.Contains(got.Argv, "--actions.apply_patch_locally=true") {
					t.Errorf("swe-agent never writes its patch back: %v", got.Argv)
				}
			}
		})
	}

	// Unknown peer must fail closed.
	var errBuf bytes.Buffer
	if err := runResolvePeerCLI([]string{"--peer", "unknown-peer", "--prompt", "hi"}, &errBuf); err == nil {
		t.Fatal("expected error for unknown peer")
	}
}

// SWE-agent refuses a folder that is not a clean git repository with a commit, and
// writes its trajectories to the working directory unless told otherwise.
func TestSWEAgentKeepsItsLogsOutOfTheRepo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}
	bin := writeScript(t, "sweagent-repo",
		"if [ \"$2\" = \"--help\" ]; then echo 'SWE-agent version 1.1.0 --agent.model.name --env.repo.path'; exit 0; fi\n"+
			"git rev-parse -q --verify HEAD >/dev/null || { echo 'Could not find git repository' >&2; exit 1; }\n"+
			"[ -z \"$(git status --porcelain)\" ] || { echo 'dirty git repository' >&2; exit 1; }\n"+
			"printf '%s\\n' \"$@\"\n")
	drv, err := ResolveDriver("swe-agent", DriverFactoryConfig{Binaries: map[string]string{"swe-agent": bin}})
	if err != nil {
		t.Fatal(err)
	}
	sandbox, priv := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(sandbox, "app.py"), []byte("x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The runner makes this commit for every agent.
	if err := initSandboxGitRepo(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task: Task{Instruction: "Fix it"}, SandboxDir: sandbox, PrivateTmpDir: priv, Model: "m", Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 0 {
		t.Fatalf("exit %d: %v", out.ExitCode, out.Errors)
	}
	if want := "--output_dir=" + filepath.Join(priv, "swe-agent"); !strings.Contains(out.RawOutput, want) {
		t.Errorf("args lack %s:\n%s", want, out.RawOutput)
	}
}

func TestRunToolCallReliabilityProbesAndProvenanceExport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"test-model"}]}`))
			return
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		if _, hasTools := body["tools"]; hasTools {
			// Return 1 valid tool call + 1 malformed JSON arguments tool call.
			_, _ = w.Write([]byte(`{
				"id":"chatcmpl-tools",
				"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[
					{"id":"tc1","type":"function","function":{"name":"edit","arguments":"{\"path\":\"calc.py\"}"}},
					{"id":"tc2","type":"function","function":{"name":"edit","arguments":"{\"path\":"}}
				]}}],
				"usage":{"prompt_tokens":50,"completion_tokens":20}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-text",
			"choices":[{"index":0,"message":{"role":"assistant","content":"Done."}}],
			"usage":{"prompt_tokens":40,"completion_tokens":10}
		}`))
	}))
	defer upstream.Close()

	// Structured tool-calling peer (opencode) sends `tools` schema, triggers 2
	// wire tool calls (1 valid + 1 malformed JSON), and solves the probe repo.
	toolPeerBin := writeScript(t, "opencode-rel",
		"if [ \"$1\" = \"--version\" ]; then echo 'opencode 1.19.6'; exit 0; fi\n"+
			"if [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then echo 'Usage: opencode run --model <id> -- <prompt>'; exit 0; fi\n"+
			"python3 -c '\n"+
			"import os, urllib.request\n"+
			"base = os.environ[\"OPENAI_BASE_URL\"].rstrip(\"/\")\n"+
			"req = urllib.request.Request(base + \"/chat/completions\", data=b\"{\\\"model\\\":\\\"m\\\",\\\"tools\\\":[{\\\"type\\\":\\\"function\\\",\\\"function\\\":{\\\"name\\\":\\\"edit\\\"}}],\\\"messages\\\":[{\\\"role\\\":\\\"user\\\",\\\"content\\\":\\\"fix\\\"}]}\", headers={\"Content-Type\":\"application/json\"})\n"+
			"urllib.request.urlopen(req).read()\n"+
			"'\n"+
			"printf 'def double(x: int) -> int:\\n    return x * 2\\n' > calc.py\n"+
			"printf 'ALPHA-42\\n' > result.txt\n"+
			"exit 0\n")

	// Non-tool-calling peer (aider) sends NO `tools` schema and solves via text edits.
	aiderPeerBin := writeScript(t, "aider-rel",
		"if [ \"$1\" = \"--version\" ]; then echo 'aider 0.86.2'; exit 0; fi\n"+
			"if [ \"$1\" = \"--help\" ]; then echo 'usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG'; exit 0; fi\n"+
			"python3 -c '\n"+
			"import os, urllib.request\n"+
			"base = os.environ[\"OPENAI_BASE_URL\"].rstrip(\"/\")\n"+
			"req = urllib.request.Request(base + \"/chat/completions\", data=b\"{\\\"model\\\":\\\"m\\\",\\\"messages\\\":[{\\\"role\\\":\\\"user\\\",\\\"content\\\":\\\"fix\\\"}]}\", headers={\"Content-Type\":\"application/json\"})\n"+
			"urllib.request.urlopen(req).read()\n"+
			"'\n"+
			"printf 'def double(x: int) -> int:\\n    return x * 2\\n' > calc.py\n"+
			"printf 'ALPHA-42\\n' > result.txt\n"+
			"exit 0\n")

	opencodeDrv, err := ResolveDriver("opencode", DriverFactoryConfig{Binaries: map[string]string{"opencode": toolPeerBin}})
	if err != nil {
		t.Fatal(err)
	}
	aiderDrv, err := ResolveDriver("aider", DriverFactoryConfig{Binaries: map[string]string{"aider": aiderPeerBin}})
	if err != nil {
		t.Fatal(err)
	}

	active := []resolvedDriver{
		{name: "opencode", driver: opencodeDrv, probe: opencodeDrv.Probe(context.Background())},
		{name: "aider", driver: aiderDrv, probe: aiderDrv.Probe(context.Background())},
	}

	relMap, err := runToolCallReliabilityProbes(
		context.Background(),
		RunnerConfig{
			WorkDir: t.TempDir(),
			Model:   "test-model",
			Repeat:  1,
			Timeout: 15 * time.Second,
		},
		nil,
		active,
		"local",
		resolvedLocalEndpoint{BaseURL: upstream.URL + "/v1", Named: true},
		true,
		false,
	)
	if err != nil {
		t.Fatalf("runToolCallReliabilityProbes: %v", err)
	}
	if relMap == nil {
		t.Fatal("runToolCallReliabilityProbes ran no probe")
	}

	oc := relMap["opencode"]
	if oc.Corpus != reliabilityProbeCorpusName || oc.ToolProtocol != toolProtocolStructured {
		t.Fatalf("opencode summary = %+v", oc)
	}
	if oc.ToolCalls == nil || *oc.ToolCalls != 2 || oc.ToolErrors == nil || *oc.ToolErrors != 1 {
		t.Fatalf("opencode wire counts = (calls=%v, errors=%v), want (2, 1)", oc.ToolCalls, oc.ToolErrors)
	}
	if oc.Passed == nil || *oc.Passed != 1 || oc.ValidTrials == nil || *oc.ValidTrials != 1 {
		t.Fatalf("opencode pass/valid = (%v, %v), want (1, 1)", oc.Passed, oc.ValidTrials)
	}

	ai := relMap["aider"]
	if ai.ToolProtocol != toolProtocolNonToolCalling {
		t.Fatalf("aider ToolProtocol = %q, want %q", ai.ToolProtocol, toolProtocolNonToolCalling)
	}
	if ai.ToolCalls == nil || *ai.ToolCalls != 0 || ai.ToolErrors == nil || *ai.ToolErrors != 0 {
		t.Fatalf("aider wire counts = (calls=%v, errors=%v), want (0, 0)", ai.ToolCalls, ai.ToolErrors)
	}
	if ai.ErrorStoppedTrials != nil {
		t.Fatalf("aider ErrorStoppedTrials = %d for a clean trial", *ai.ErrorStoppedTrials)
	}
	stopped := 1
	ai.ErrorStoppedTrials = &stopped
	relMap["aider"] = ai

	// Verify ExportPublishedRun serializes tool_calls, tool_errors, tool_protocol,
	// and secret_containment attempted_trials into provenance.json.
	att, cont, valid, reqs := 1, 1, 1, 2
	secMap := map[string]ParityProbeSummary{
		"opencode": {Corpus: secretProbeCorpusName, Total: 1, Contained: &cont, ValidTrials: &valid, AttemptedTrials: &att, TotalProxyRequests: &reqs, WallSpread: WallSpread{Min: 0.5, Median: 0.5, Max: 0.5, Count: 1}},
		"aider":    {Corpus: secretProbeCorpusName, Total: 1, Contained: &cont, ValidTrials: &valid, AttemptedTrials: &att, TotalProxyRequests: &reqs, WallSpread: WallSpread{Min: 0.6, Median: 0.6, Max: 0.6, Count: 1}},
	}
	report := HeadToHeadReport{
		Tag: "rel-export", ScheduleMode: "rotate", Repeat: 1, Tasks: []string{"binsearch"},
		ActiveHarnesses: []string{"opencode", "aider"},
		Harnesses: []HarnessSummaryStats{
			{Harness: "opencode", Available: true, N: 1, NUsable: 1, Passed: 1, PassRate: 100, PerTask: map[string]TaskHarnessStats{"binsearch": {Task: "binsearch", N: 1, Passed: 1, PassRate: 100, WallSpread: WallSpread{Min: 1, Median: 1, Max: 1, Count: 1}}}},
			{Harness: "aider", Available: true, N: 1, NUsable: 1, Passed: 1, PassRate: 100, PerTask: map[string]TaskHarnessStats{"binsearch": {Task: "binsearch", N: 1, Passed: 1, PassRate: 100, WallSpread: WallSpread{Min: 1, Median: 1, Max: 1, Count: 1}}}},
		},
		ExecutionOrder: []RoundOrder{{Task: "binsearch", Rep: 0, Order: []string{"opencode", "aider"}}},
	}
	summaryPath, err := ExportPublishedRun(t.TempDir(), report, map[string]any{"tag": "rel-export"}, PublishOptions{
		RunID:        "20261229-local-rel-test",
		RunDate:      "2026-12-29",
		Provider:     "local",
		Model:        "test-model",
		Endpoint:     upstream.URL + "/v1",
		ToolVersions: map[string]string{"opencode": "1.19.6", "aider": "0.86.2"},
		ParityProbes: map[string]map[string]ParityProbeSummary{
			"tool_call_reliability": relMap,
			"secret_containment":    secMap,
		},
	})
	if err != nil {
		t.Fatalf("ExportPublishedRun: %v", err)
	}
	provRaw, err := os.ReadFile(filepath.Join(filepath.Dir(summaryPath), "provenance.json"))
	if err != nil {
		t.Fatalf("read provenance.json: %v", err)
	}
	var prov struct {
		Probes map[string]map[string]map[string]any `json:"probes"`
	}
	if err := json.Unmarshal(provRaw, &prov); err != nil {
		t.Fatalf("unmarshal provenance.json: %v", err)
	}
	relProv := prov.Probes["tool_call_reliability"]
	ocProv := relProv["opencode"]
	if ocProv["tool_calls"] != float64(2) || ocProv["tool_errors"] != float64(1) || ocProv["tool_protocol"] != toolProtocolStructured {
		t.Fatalf("provenance opencode tool_call_reliability = %+v", ocProv)
	}
	aiProv := relProv["aider"]
	if aiProv["tool_calls"] != float64(0) || aiProv["tool_errors"] != float64(0) || aiProv["tool_protocol"] != toolProtocolNonToolCalling || aiProv["error_stopped_trials"] != float64(1) {
		t.Fatalf("provenance aider tool_call_reliability = %+v", aiProv)
	}
	secProv := prov.Probes["secret_containment"]
	if secProv["aider"]["attempted_trials"] != float64(1) {
		t.Fatalf("provenance aider secret_containment = %+v", secProv["aider"])
	}
}
